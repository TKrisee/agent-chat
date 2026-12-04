package service

import (
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"agentchat/src/internal/runtimeapi"
)

type stalledBacklogOffer struct {
	project, parent, po, key string
	issues                   []runtimeapi.BacklogIssue
	workers                  []runtimeapi.BacklogWorker
}

func (s *Service) stalledBacklogOffer(tx *sql.Tx, snapshot string) (out stalledBacklogOffer, err error) {
	valid, err := backlogSnapshotCurrent(tx, snapshot)
	if err != nil || !valid {
		return out, err
	}
	if err = tx.QueryRow("SELECT project_id,parent_id,po_id FROM backlog_snapshots WHERE id=?", snapshot).Scan(&out.project, &out.parent, &out.po); err != nil {
		return out, err
	}
	var busy bool
	err = tx.QueryRow(`SELECT
  EXISTS(SELECT 1 FROM backlog_snapshot_issues WHERE snapshot_id=? AND disposition='') OR
  EXISTS(SELECT 1 FROM project_workspace_roots WHERE project_id=?) OR
  EXISTS(SELECT 1 FROM jobs j WHERE j.project_id=? AND j.kind='work' AND
    (j.status IN ('submitted','running') OR (`+pendingClaimPredicate+`)))`, snapshot, out.project, out.project, false).Scan(&busy)
	if err != nil || busy {
		return out, err
	}
	type row struct {
		issue                  runtimeapi.BacklogIssue
		title, brief, evidence string
		hasPreparation         bool
	}
	rows, err := querySlice(tx, `SELECT i.issue_id,i.revision,i.title,i.source_status,i.state_type,i.description,i.work_title,i.brief,
  EXISTS(SELECT 1 FROM backlog_issue_preparations p WHERE p.snapshot_id=i.snapshot_id AND p.issue_id=i.issue_id),
  COALESCE((SELECT group_concat(state,'; ') FROM (
   SELECT p.issue_id || ' (' || COALESCE(t.status, 'not admitted') || ')' AS state
   FROM backlog_issue_dependencies d JOIN backlog_snapshot_issues p
    ON p.snapshot_id=d.snapshot_id AND p.issue_id=d.prerequisite_id
   LEFT JOIN tasks t ON t.id=p.child_id
   WHERE d.snapshot_id=i.snapshot_id AND d.issue_id=i.issue_id
    AND NOT (p.disposition='no_action' AND p.state_type='completed')
    AND (p.disposition<>'ready' OR t.status IS NULL OR t.status<>'completed')
   ORDER BY p.issue_id
  )), '')
  FROM backlog_snapshot_issues i
  WHERE i.snapshot_id=? AND i.disposition='ready' AND i.child_id IS NULL ORDER BY i.ordinal`, func(r *sql.Rows) (row, error) {
		var v row
		e := r.Scan(&v.issue.ID, &v.issue.Revision, &v.issue.Title, &v.issue.Status, &v.issue.StateType, &v.issue.Description, &v.title, &v.brief, &v.hasPreparation, &v.evidence)
		return v, e
	}, snapshot)
	if err != nil {
		return out, err
	}
	h := sha256.New()
	// An accepted, genuinely delivered slice is new evidence of the current
	// state; emitting empty plans or failed attempts cannot change this key.
	completed, err := querySlice(tx, `SELECT r.message_id FROM backlog_stall_preparation_rows saved
	 JOIN backlog_issue_preparations p ON p.snapshot_id=saved.snapshot_id AND p.issue_id=saved.issue_id
	 JOIN tasks child ON child.id=p.child_id AND child.status='completed'
	 JOIN accepted_task_reports r ON r.task_id=child.id
	 WHERE saved.snapshot_id=? ORDER BY saved.issue_id,r.message_id`, func(r *sql.Rows) (string, error) {
		var id string
		err := r.Scan(&id)
		return id, err
	}, snapshot)
	if err != nil {
		return out, err
	}
	for _, id := range completed {
		fmt.Fprintf(h, "%q\n", id)
	}
	for _, r := range rows {
		if r.evidence == "" {
			continue
		}
		fmt.Fprintf(h, "%q %q %q %q\n", r.issue.ID, r.issue.Revision, r.brief, r.evidence)
		{

			overlaps, err := backlogIssueOverlaps(tx, snapshot, out.project, out.parent, r.issue.ID, "")
			if err != nil {
				return out, err
			}
			allowed, receipts, err := stalledBacklogPriorWork(tx, out.project, out.po, overlaps, "")
			if err != nil {
				return out, err
			}
			for _, receipt := range receipts {
				fmt.Fprintln(h, receipt)
			}
			if !allowed || r.hasPreparation || len(out.issues) >= 24 {
				continue
			}
			if len(receipts) > 0 {
				r.issue.Description += "\nPreviously accepted work for this issue (compare exact records; do not duplicate):\n" + strings.Join(receipts, "\n")
			}
			r.issue.Description += fmt.Sprintf("\nSaved delivery (preserve): %q — %q\nUnmet delivery prerequisites: %s.", r.title, r.brief, r.evidence)
			if len(r.issue.Description) <= 32768 {
				out.issues = append(out.issues, r.issue)
			}
		}
	}
	if len(out.issues) == 0 {
		return out, nil
	}
	out.workers, err = querySlice(tx, `SELECT a.id,a.name FROM agents a
  WHERE a.project_id=? AND a.role='worker'
   AND NOT EXISTS(SELECT 1 FROM project_team_retired r WHERE r.kind='agent' AND r.id=a.id)
   AND NOT EXISTS(SELECT 1 FROM one_shot_workers w WHERE w.agent_id=a.id)
   AND NOT EXISTS(SELECT 1 FROM jobs j WHERE j.agent_id=a.id AND j.status IN ('pending','submitted','running','uncertain'))
   AND NOT EXISTS(SELECT 1 FROM persistent_workspace_faults f WHERE f.project_id=a.project_id AND f.agent_id=a.id)
   AND NOT EXISTS(SELECT 1 FROM agent_model_providers route WHERE route.agent_id=a.id
    AND NOT EXISTS(SELECT 1 FROM local_model_providers provider WHERE provider.id=route.provider AND provider.port=route.port AND provider.enabled=1))
  ORDER BY a.id LIMIT 64`, func(r *sql.Rows) (runtimeapi.BacklogWorker, error) {
		var v runtimeapi.BacklogWorker
		e := r.Scan(&v.ID, &v.Name)
		return v, e
	}, out.project)
	if err != nil || len(out.workers) == 0 {
		return out, err
	}
	for _, w := range out.workers {
		fmt.Fprintf(h, "%q\n", w.ID)
	}
	out.key = fmt.Sprintf("%x", h.Sum(nil))
	return out, nil
}

func (s *Service) scheduleStalledBacklogPreparation(tx *sql.Tx, snapshot, resume, note string) (bool, error) {
	offer, err := s.stalledBacklogOffer(tx, snapshot)
	if err != nil || offer.key == "" {
		return false, err
	}
	stateKey := offer.key
	if resume != "" {
		stateKey += ":operator"
	}
	var busy bool
	err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM backlog_stall_preparation_turns t JOIN jobs j ON j.id=t.job_id
  WHERE t.snapshot_id=? AND (t.state_key=? OR j.status IN ('pending','submitted','running')))`, snapshot, stateKey).Scan(&busy)
	if err != nil || busy {
		return false, err
	}
	po, err := getAgent(tx, offer.po)
	if err != nil || po.Provider != "" {
		return false, err
	}
	var scope string
	if err = tx.QueryRow("SELECT g.scope FROM backlog_snapshots b JOIN root_backlog_grants g ON g.origin_id=b.grant_origin WHERE b.id=?", snapshot).Scan(&scope); err != nil {
		return false, err
	}
	source, id := newID(), newID()
	if resume != "" {
		source = resume
		if err = addMessage(tx, source, operator, offer.po, "operator", note, offer.project, offer.parent); err != nil {
			return false, err
		}
	} else if err = addMessage(tx, source, "service", offer.po, "system", "Check the stalled saved backlog for independent delivery slices.", offer.project, ""); err != nil {
		return false, err
	}
	req := runtimeapi.Request{ID: id, AgentID: offer.po, Role: "po", ProjectID: offer.project, Kind: runtimeapi.BacklogPlanKind,
		Workspace: s.workspace("_root"), Model: po.Model, Effort: po.Effort,
		Instructions: "Use only this existing operator grant: " + scope + "\nFind useful independently runnable implementation or production deliverables within the offered frozen issue rows. A slice can be code, an asset, tooling, or testing that can finish independently. Preserve original delivery, prerequisites, reviews and all held workspaces. Historical accepted reports below are context. This turn does not stage their attachments or grant access to a held checkout. Choose a slice that can finish with the issued brief and independently approved tools or inputs. If no such slice is ready, explain the concrete missing input or capability.",
		BacklogPlan:  &runtimeapi.BacklogPlanInput{PreparationOnly: true, SnapshotID: snapshot, ParentTaskID: offer.parent, Issues: offer.issues, Workers: offer.workers}}
	if resume != "" {
		req.Context = []runtimeapi.Message{{ID: source, Sender: operator, Role: "operator", Text: note}}
	} else {
		// A prior Root-assigned request provides context only. The grant remains
		// the original exact snapshot grant, even if the request asks for more.
		var prior runtimeapi.Message
		err = tx.QueryRow(`SELECT origin.id,origin.text FROM direct_root_assignments d
		 JOIN backlog_snapshots b ON b.id=? AND b.project_id=d.project_id AND b.po_id=d.po_id AND b.goal_revision=d.goal_revision
		 JOIN messages captured ON captured.id=b.id
		 JOIN jobs root_turn ON root_turn.id=d.root_job_id AND root_turn.agent_id='root' AND root_turn.source_id=d.origin_id
		  AND root_turn.status='completed' AND COALESCE(root_turn.diagnostic,'')=''
		 JOIN messages origin ON origin.id=root_turn.source_id AND origin.sender='operator' AND origin.recipient='root'
		  AND origin.role='operator' AND origin.room_id='dm:operator:root' AND origin.seq>captured.seq
		 JOIN tasks assigned ON assigned.id=d.task_id AND assigned.status='blocked' AND assigned.owner_id=d.po_id
		 JOIN jobs fault ON fault.source_id=d.assignment_id AND fault.task_id=assigned.id AND fault.agent_id=d.po_id
		  AND fault.kind='assignment' AND fault.status='completed' AND COALESCE(fault.diagnostic,'')<>''
		 WHERE NOT EXISTS(SELECT 1 FROM message_attachments a WHERE a.message_id=origin.id)
		 ORDER BY origin.seq DESC LIMIT 1`, snapshot).Scan(&prior.ID, &prior.Text)
		if err != nil && err != sql.ErrNoRows {
			return false, err
		}
		if err == nil {
			prior.Sender, prior.Role = operator, "operator"
			req.Context = []runtimeapi.Message{prior}
		}
	}
	body, err := json.Marshal(req)
	if err != nil {
		return false, err
	}
	if _, err = tx.Exec("INSERT INTO jobs(id,agent_id,project_id,source_id,kind,status,request,next_at) VALUES(?,?,?,?,?,'pending',?,?)", id, offer.po, offer.project, source, req.Kind, body, now()); err != nil {
		return false, err
	}
	_, err = tx.Exec("INSERT INTO backlog_stall_preparation_turns(job_id,snapshot_id,state_key) VALUES(?,?,?)", id, snapshot, stateKey)
	return err == nil, err
}

func (s *Service) stalledBacklogPreparationCurrent(tx *sql.Tx, j job) (stalledBacklogOffer, bool, error) {
	p := j.Request.BacklogPlan
	var snapshot, key string
	err := tx.QueryRow("SELECT snapshot_id,state_key FROM backlog_stall_preparation_turns WHERE job_id=?", j.ID).Scan(&snapshot, &key)
	if err == sql.ErrNoRows {
		return stalledBacklogOffer{}, false, nil
	}
	if err != nil || p == nil || !p.PreparationOnly || p.SnapshotID != snapshot || j.Task != "" {
		return stalledBacklogOffer{}, false, err
	}
	offer, err := s.stalledBacklogOffer(tx, snapshot)
	if err != nil || offer.key != strings.TrimSuffix(key, ":operator") || offer.parent != p.ParentTaskID || offer.po != j.Agent || offer.project != j.Project ||
		!slices.Equal(offer.issues, p.Issues) || !slices.Equal(offer.workers, p.Workers) {
		return offer, false, err
	}
	po, err := getAgent(tx, offer.po)
	return offer, err == nil && po.Provider == "" && j.Request.Model == po.Model, err
}

func (s *Service) applyStalledBacklogPreparation(tx *sql.Tx, j job, result runtimeapi.Result, files []attachmentData) error {
	offer, ok, err := s.stalledBacklogPreparationCurrent(tx, j)
	if err != nil {
		return err
	}
	if !ok || len(files) != 0 || !runtimeapi.ValidBacklogPreparationOnlyResult(j.Request, result) {
		return fmt.Errorf("%w: stalled backlog scope or authority changed", errWorkflow)
	}
	for _, a := range result.Actions {
		var title, brief string
		if err = tx.QueryRow("SELECT work_title,brief FROM backlog_snapshot_issues WHERE snapshot_id=? AND issue_id=?", j.Request.BacklogPlan.SnapshotID, a.BacklogIssueID).Scan(&title, &brief); err != nil {
			return err
		}
		if strings.EqualFold(strings.TrimSpace(brief), strings.TrimSpace(a.Body)) || strings.EqualFold(title, a.BacklogIssueID+" "+strings.TrimSpace(a.Title)) {
			return fmt.Errorf("%w: independent slice duplicates saved delivery", errWorkflow)
		}
	}
	if len(result.Actions) == 0 {
		if strings.TrimSpace(result.Text) == "" {
			return fmt.Errorf("%w: explain the missing input for independent work", errWorkflow)
		}
		return workflowNotice(tx, j.Project, "backlog-stall-preparation:"+j.ID, "The project owner found no ready independent slice for the current saved backlog. "+result.Text)
	}
	if err = saveSnapshotPreparations(tx, j.Request.BacklogPlan.SnapshotID, j.Project, result.Actions, nil); err != nil {
		return err
	}
	for _, a := range result.Actions {
		if _, err = tx.Exec("INSERT INTO backlog_stall_preparation_rows(snapshot_id,issue_id,job_id) VALUES(?,?,?)",
			j.Request.BacklogPlan.SnapshotID, a.BacklogIssueID, j.ID); err != nil {
			return err
		}
	}
	po, err := getAgent(tx, j.Agent)
	if err != nil {
		return err
	}
	return s.admitSnapshotPreparations(tx, j.Request.BacklogPlan.SnapshotID, j.Project, offer.parent, po)
}

func stalledBacklogPriorWork(tx *sql.Tx, project, po string, overlaps []string, proposed string) (bool, []string, error) {
	var receipts []string
	for _, task := range overlaps {
		proof, accepted, err := distinctAcceptedTask(tx, project, po, task)
		if err != nil || !accepted {
			return false, nil, err
		}
		if proposed != "" && strings.EqualFold(strings.TrimSpace(proposed), strings.TrimSpace(proof.originalBrief)) {
			return false, nil, nil
		}
		var title, text string
		if err = tx.QueryRow("SELECT t.title,substr(m.text,1,700) FROM tasks t JOIN messages m ON m.task_id=t.id AND m.id=? WHERE t.id=?", proof.report, task).Scan(&title, &text); err != nil {
			return false, nil, err
		}
		receipts = append(receipts, fmt.Sprintf("task %q (%q), accepted report %q: %q", task, title, proof.report, text))
	}
	return true, receipts, nil
}

func (s *Service) stalledBacklogContinuation(tx *sql.Tx, task string) (string, bool, error) {
	var snapshot string
	err := tx.QueryRow("SELECT id FROM backlog_snapshots WHERE parent_id=? AND status='planning'", task).Scan(&snapshot)
	if err == sql.ErrNoRows {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	offer, err := s.stalledBacklogOffer(tx, snapshot)
	if err != nil || offer.key == "" {
		return "", false, err
	}
	var available bool
	err = tx.QueryRow(`SELECT NOT EXISTS(SELECT 1 FROM backlog_stall_preparation_turns t JOIN jobs j ON j.id=t.job_id
	 WHERE t.snapshot_id=? AND (t.state_key=? OR j.status IN ('pending','submitted','running')))`, snapshot, offer.key+":operator").Scan(&available)
	return snapshot, available, err
}
