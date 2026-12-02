package service

import (
	"database/sql"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"

	"agentchat/src/internal/runtimeapi"
)

const rootCleanHandoffSchema = `
CREATE TABLE IF NOT EXISTS root_clean_handoffs (
 origin_id TEXT PRIMARY KEY REFERENCES messages(id),
 project_id TEXT NOT NULL REFERENCES projects(id),
 uncertain_job_id TEXT NOT NULL REFERENCES jobs(id),
 denial_id TEXT NOT NULL REFERENCES approvals(id),
 denial_source_id TEXT NOT NULL REFERENCES messages(id),
 deliver_preview INTEGER NOT NULL CHECK(deliver_preview IN (0,1))
);
CREATE TABLE IF NOT EXISTS root_clean_handoff_references (
 origin_id TEXT NOT NULL REFERENCES root_clean_handoffs(origin_id),
 attachment_id TEXT NOT NULL REFERENCES attachments(id),
 PRIMARY KEY(origin_id,attachment_id)
);`

type rootCleanHandoff struct {
	Project        string   `json:"project_id"`
	Uncertain      string   `json:"uncertain_job_id"`
	Denial         string   `json:"denial_approval_id"`
	DenialSource   string   `json:"denial_source_id"`
	References     []string `json:"reference_ids"`
	DeliverPreview bool     `json:"deliver_operator_preview"`
}

func (g *rootCleanHandoff) validate() bool {
	if !projectID.MatchString(g.Project) || !clientID.MatchString(g.Uncertain) || !clientID.MatchString(g.Denial) ||
		!clientID.MatchString(g.DenialSource) || len(g.References) > 16 {
		return false
	}
	slices.Sort(g.References)
	for i, id := range g.References {
		if !clientID.MatchString(id) || i > 0 && id == g.References[i-1] {
			return false
		}
	}
	return true
}

func readRootCleanHandoff(tx *sql.Tx, origin string) (rootCleanHandoff, bool, error) {
	var g rootCleanHandoff
	err := tx.QueryRow(`SELECT project_id,uncertain_job_id,denial_id,denial_source_id,deliver_preview
  FROM root_clean_handoffs WHERE origin_id=?`, origin).Scan(&g.Project, &g.Uncertain, &g.Denial, &g.DenialSource, &g.DeliverPreview)
	if errors.Is(err, sql.ErrNoRows) {
		return g, false, nil
	}
	if err != nil {
		return g, false, err
	}
	g.References, err = querySlice(tx, `SELECT attachment_id FROM root_clean_handoff_references WHERE origin_id=? ORDER BY attachment_id`,
		func(r *sql.Rows) (string, error) { var id string; err := r.Scan(&id); return id, err }, origin)
	return g, err == nil, err
}

func (g rootCleanHandoff) equal(old rootCleanHandoff) bool {
	return g.Project == old.Project && g.Uncertain == old.Uncertain && g.Denial == old.Denial &&
		g.DenialSource == old.DenialSource && g.DeliverPreview == old.DeliverPreview && slices.Equal(g.References, old.References)
}

func storeRootCleanHandoff(tx *sql.Tx, origin string, g *rootCleanHandoff) error {
	var eligible bool
	err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM jobs old JOIN projects p ON p.id=old.project_id AND p.po_id=old.agent_id AND p.stopped=0
 JOIN persistent_workspace_jobs work ON work.job_id=old.id
 JOIN approvals a ON a.id=? AND a.project_id=p.id AND a.task_id=old.task_id AND a.requested_by=p.po_id AND a.status='denied'
 JOIN messages denial ON denial.id=old.source_id AND denial.id=? AND denial.sender='operator' AND denial.recipient=p.po_id AND denial.role='operator' AND denial.task_id=old.task_id AND denial.project_id=p.id
 JOIN approval_decision_notes n ON n.approval_id=a.id AND length(trim(n.note))>0
 WHERE old.id=? AND old.project_id=? AND old.kind='approval_denied' AND old.status='uncertain'
 AND NOT EXISTS(SELECT 1 FROM project_team_retired x WHERE (x.kind='approval' AND x.id=a.id) OR (x.kind='job' AND x.id=old.id)))`,
		g.Denial, g.DenialSource, g.Uncertain, g.Project).Scan(&eligible)
	if err != nil {
		return err
	}
	if !eligible {
		return fmt.Errorf("%w: exact denied callback is not fenced", errConflict)
	}
	if _, err = tx.Exec(`INSERT INTO root_clean_handoffs VALUES(?,?,?,?,?,?)`, origin, g.Project, g.Uncertain, g.Denial, g.DenialSource, g.DeliverPreview); err != nil {
		return err
	}
	for _, id := range g.References {
		if err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM attachments a JOIN message_attachments link ON link.attachment_id=a.id JOIN messages m ON m.id=link.message_id
     WHERE a.id=? AND m.project_id=?)`, id, g.Project).Scan(&eligible); err != nil {
			return err
		}
		if !eligible {
			return fmt.Errorf("%w: reference not bound to this project", errConflict)
		}
		if _, err = tx.Exec(`INSERT INTO root_clean_handoff_references VALUES(?,?)`, origin, id); err != nil {
			return err
		}
	}
	return nil
}

func validateRootCleanResult(tx *sql.Tx, j job, result runtimeapi.Result, files []attachmentData) (bool, error) {
	if j.Agent != root || j.Kind != "operator_message" {
		return false, nil
	}
	grant, bound, err := readRootCleanHandoff(tx, j.Source)
	if err != nil || !bound {
		return bound, err
	}
	if len(result.Actions) == 0 && len(result.Attachments) == 0 && len(files) == 0 {
		return true, nil
	}
	if len(result.Actions) != 1 || len(result.Attachments) != 0 || len(files) != 0 {
		return true, fmt.Errorf("%w: clean handoff requires one bounded delegation", errWorkflow)
	}
	a := result.Actions[0]
	if strings.TrimSpace(a.Body) == "" || strings.TrimSpace(a.Title) == "" || len(a.DependsOn) != 0 || len(a.ReferenceIDs) != 0 ||
		!reflect.DeepEqual(a, runtimeapi.Action{Type: "delegate", Project: grant.Project, Title: a.Title, Body: a.Body, Recipient: a.Recipient,
			DependsOn: a.DependsOn, ReferenceIDs: a.ReferenceIDs}) {
		return true, fmt.Errorf("%w: clean handoff requires a scoped delegation to the authorized project", errWorkflow)
	}
	return true, nil
}

func (s *Service) bindRootCleanHandoff(tx *sql.Tx, origin, task, source string, g rootCleanHandoff) error {
	var id string
	if err := tx.QueryRow(`SELECT id FROM jobs WHERE task_id=? AND source_id=? AND kind='assignment' AND status='pending'`, task, source).Scan(&id); err != nil {
		return err
	}
	request := isolateIntakeRequest{ID: origin, Job: id, Origin: origin, Uncertain: g.Uncertain, Denial: g.Denial, DenialSource: g.DenialSource, DeliverPreview: g.DeliverPreview}
	err := s.rehomeOperatorIntake(tx, task, request)
	if errors.Is(err, errConflict) {
		return fmt.Errorf("%w: exact clean handoff custody is unavailable", errWorkflow)
	}
	return err
}
