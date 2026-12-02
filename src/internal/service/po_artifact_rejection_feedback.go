package service

import (
	"database/sql"
	"fmt"
	"strings"

	"agentchat/src/internal/runtimeapi"
)

const artifactFeedbackStart = "\n[Artifact rejection feedback]\n"
const artifactFeedbackEnd = "\n[/Artifact rejection feedback]"

func stripArtifactFeedback(text string) string {
	start := strings.Index(text, artifactFeedbackStart)
	if start < 0 {
		return text
	}
	end := strings.Index(text[start:], artifactFeedbackEnd)
	if end < 0 {
		return text[:start]
	}
	return text[:start] + text[start+end+len(artifactFeedbackEnd):]
}

func artifactRejectionNotes(tx *sql.Tx, task, project, po string) (string, error) {
	type item struct {
		payload []byte
		index   int
		reason  string
	}
	rows, err := querySlice(tx, `SELECT j.result,c.source_index,c.reason FROM po_assignment_plan_communications c JOIN po_assignment_plans p ON p.job_id=c.plan_job_id JOIN jobs j ON j.id=p.job_id WHERE p.parent_task_id=? AND p.project_id=? AND j.agent_id=? AND j.status='completed' AND COALESCE(j.diagnostic,'')='' AND c.action_type='request_artifact' AND c.status='rejected' AND NOT EXISTS(SELECT 1 FROM jobs later WHERE later.rowid>j.rowid AND ((later.task_id=j.task_id AND later.agent_id=j.agent_id AND later.kind IN ('assignment','po_continue','po_followup')) OR (later.kind='work' AND EXISTS(SELECT 1 FROM po_work_items i WHERE i.parent_task_id=j.task_id AND i.child_task_id=later.task_id)))) ORDER BY j.rowid DESC,c.source_index LIMIT 4`, func(r *sql.Rows) (item, error) { var v item; e := r.Scan(&v.payload, &v.index, &v.reason); return v, e }, task, project, po)
	if err != nil {
		return "", err
	}
	var notes []string
	for _, v := range rows {
		result, e := decodePersistedResult(v.payload)
		if e != nil || v.index < 0 || v.index >= len(result.Actions) || result.Actions[v.index].Type != "request_artifact" {
			continue
		}
		notes = append(notes, fmt.Sprintf("plan key %q: %s", boundedPlanReason(result.Actions[v.index].PlanKey), boundedPlanReason(v.reason)))
	}
	if len(notes) == 0 {
		return "", nil
	}
	var activeGoal bool
	if err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM project_goals g JOIN project_goal_revisions rev ON rev.project_id=g.project_id WHERE g.project_id=? AND g.status='active')`, project).Scan(&activeGoal); err != nil {
		return "", err
	}
	if !activeGoal {
		notes = append(notes, "No active project goal is recorded; request_artifact cannot be admitted until that prerequisite exists. Prefer already authorized exact references and do not invent a goal")
	}
	return strings.Join(notes, "; "), nil
}

// reconcileArtifactRejection wakes an idle current parent once, without
// replaying any result or relaxing artifact custody checks.
func (s *Service) reconcileArtifactRejection(tx *sql.Tx, project string) error {
	items, err := querySlice(tx, `SELECT j.id,j.agent_id,COALESCE(j.project_id,''),COALESCE(j.task_id,''),j.source_id,j.kind,j.status,j.request FROM jobs j JOIN po_assignment_plans plan ON plan.job_id=j.id JOIN tasks t ON t.id=j.task_id AND t.status='assigned' AND t.owner_id=j.agent_id JOIN projects p ON p.id=j.project_id AND p.po_id=j.agent_id AND p.stopped=0
	 WHERE (?='' OR p.id=?) AND j.status='completed' AND COALESCE(j.diagnostic,'')='' AND EXISTS(SELECT 1 FROM po_assignment_plan_communications c WHERE c.plan_job_id=j.id AND c.action_type='request_artifact' AND c.status='rejected')
	 AND NOT EXISTS(SELECT 1 FROM po_artifact_rejection_corrections x WHERE x.plan_job_id=j.id OR x.source_id=j.source_id)
	 AND NOT EXISTS(SELECT 1 FROM jobs later WHERE later.rowid>j.rowid AND ((later.task_id=j.task_id AND later.agent_id=j.agent_id AND later.kind IN ('assignment','po_continue','po_followup')) OR (later.kind='work' AND EXISTS(SELECT 1 FROM po_work_items i WHERE i.parent_task_id=j.task_id AND i.child_task_id=later.task_id))))
	 AND NOT EXISTS(SELECT 1 FROM jobs other WHERE other.task_id=t.id AND other.id<>j.id AND other.status IN ('pending','submitted','running','uncertain'))
	 AND NOT EXISTS(SELECT 1 FROM task_holds h WHERE h.task_id=t.id AND h.status='active') AND NOT EXISTS(SELECT 1 FROM approvals a WHERE a.task_id=t.id AND a.status='pending')
	 AND NOT EXISTS(SELECT 1 FROM po_parent_outcome_events e WHERE e.parent_task_id=t.id AND e.delivered_source_id IS NULL)
	 AND NOT EXISTS(SELECT 1 FROM po_work_items i JOIN tasks c ON c.id=i.child_task_id WHERE i.parent_task_id=t.id AND c.status IN ('queued','review','accepted'))
	 ORDER BY j.rowid DESC`, func(r *sql.Rows) (rawJob, error) { return scanJob(r) }, project, project)
	if err != nil {
		return err
	}
	for _, raw := range items {
		if err = raw.decodeRequest(); err != nil {
			return err
		}
		j := raw.job
		if j.Kind != "assignment" && j.Kind != "po_continue" && j.Kind != "po_followup" {
			continue
		}
		current, e := projectPlanCurrent(tx, j)
		if e != nil {
			return e
		}
		if !current {
			continue
		}
		trigger, ordinal := j.ID, 1
		if j.Kind == "po_followup" {
			f, e := readPOFollowup(tx, j.Source)
			if e != nil {
				return e
			}
			if f.ordinal >= 2 {
				continue
			}
			trigger, ordinal = f.trigger, f.ordinal+1
			var planning bool
			if e = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM po_planning_wakes WHERE source_id=?)`, j.Source).Scan(&planning); e != nil {
				return e
			}
			if planning {
				trigger, ordinal = j.ID, 1
			}
		}
		var duplicate bool
		if e = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM po_followups WHERE trigger_id=? AND phase='assigned' AND ordinal=?)`, trigger, ordinal).Scan(&duplicate); e != nil {
			return e
		}
		if duplicate {
			continue
		}
		var payload []byte
		if e = tx.QueryRow(`SELECT result FROM jobs WHERE id=?`, j.ID).Scan(&payload); e != nil {
			return e
		}
		result, e := decodePersistedResult(payload)
		if e != nil {
			continue
		}
		type refusal struct {
			index  int
			reason string
		}
		refusals, e := querySlice(tx, `SELECT source_index,reason FROM po_assignment_plan_communications WHERE plan_job_id=? AND action_type='request_artifact' AND status='rejected' ORDER BY source_index LIMIT 4`, func(r *sql.Rows) (refusal, error) { var v refusal; e := r.Scan(&v.index, &v.reason); return v, e }, j.ID)
		if e != nil {
			return e
		}
		var notes []string
		for _, v := range refusals {
			if v.index >= 0 && v.index < len(result.Actions) && result.Actions[v.index].Type == "request_artifact" {
				notes = append(notes, fmt.Sprintf("plan key %q: %s", result.Actions[v.index].PlanKey, boundedPlanReason(v.reason)))
			}
		}
		if len(notes) == 0 {
			continue
		}
		po, e := getAgent(tx, j.Agent)
		if e != nil {
			return e
		}
		feedback := strings.Join(notes, "; ")
		var activeGoal bool
		if e = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM project_goals g JOIN project_goal_revisions rev ON rev.project_id=g.project_id WHERE g.project_id=? AND g.status='active')`, j.Project).Scan(&activeGoal); e != nil {
			return e
		}
		if !activeGoal {
			feedback += ". No active project goal is recorded; request_artifact cannot be admitted until that prerequisite exists. Prefer already authorized exact references and do not invent a goal"
		}
		if e = s.poFollowThroughFeedback(tx, j, po, runtimeapi.Result{}, feedback); e != nil {
			return e
		}
		var source string
		e = tx.QueryRow(`SELECT source_id FROM jobs WHERE task_id=? AND agent_id=? AND kind='po_followup' AND status='pending' ORDER BY rowid DESC LIMIT 1`, j.Task, j.Agent).Scan(&source)
		if e == sql.ErrNoRows {
			continue
		}
		if e != nil {
			return e
		}
		if _, e = tx.Exec(`INSERT INTO po_artifact_rejection_corrections(parent_task_id,plan_job_id,source_id) VALUES(?,?,?)`, j.Task, j.ID, source); e != nil {
			return e
		}
		return nil
	}
	return nil
}
