package service

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"agentchat/src/internal/runtimeapi"
)

func TestBacklogMilestonePublicationIsExactAndOptional(t *testing.T) {
	f := newStalledBackboneFixture(t)
	ctx, cancel := context.WithCancel(t.Context())
	stop := make(chan error, 1)
	defer func() {
		cancel()
		if err := <-stop; err != nil {
			t.Errorf("scheduler: %v", err)
		}
	}()
	const shared = "operator-milestone.txt"
	const private = "private-milestone.txt"
	const submittedBytes = "Source-specific preparation output, not final production delivery."
	runner := fastHandoffTestRunner(func(ctx context.Context, req runtimeapi.Request) (runtimeapi.Result, error) {
		if err := runtimeapi.StartThroughGate(ctx, func() error { return nil }); err != nil {
			return runtimeapi.Result{}, err
		}
		runtimeapi.NotifyStart(ctx)
		switch {
		case req.Kind == runtimeapi.BacklogPlanKind && req.BacklogPlan != nil && req.BacklogPlan.PreparationOnly:
			return runtimeapi.Result{Actions: []runtimeapi.Action{
				{Type: runtimeapi.BacklogPlanPreparationAction, Project: "alpha", BacklogIssueID: stalledFirstIssue, BacklogIssueRevision: "r1", BacklogDisposition: "ready", Recipient: f.first, Title: "Static fixture milestone", Body: "Return only the static reviewed fixture milestone."},
				{Type: runtimeapi.BacklogPlanPreparationAction, Project: "alpha", BacklogIssueID: stalledSecondIssue, BacklogIssueRevision: "r1", BacklogDisposition: "ready", Recipient: f.second, Title: "Private review checklist", Body: "Create a private static checklist for the independent review."},
			}}, nil
		case req.Kind == "work":
			name := private
			if req.AgentID == f.first {
				name = shared
			}
			path := filepath.Join(req.Workspace, name)
			if err := os.WriteFile(path, []byte(submittedBytes), 0600); err != nil {
				return runtimeapi.Result{}, err
			}
			return runtimeapi.Result{Text: "A new bounded artifact is ready for PO review.", Attachments: []runtimeapi.Attachment{{Path: path, Name: name, MediaType: "text/plain"}}}, nil
		case req.Kind == "review":
			var worker, source string
			if err := f.s.db.QueryRow("SELECT agent_id FROM jobs WHERE task_id=? AND kind='work' AND status='completed'", req.TaskID).Scan(&worker); err != nil {
				return runtimeapi.Result{}, err
			}
			if err := f.s.db.QueryRow("SELECT source_id FROM jobs WHERE id=?", req.ID).Scan(&source); err != nil {
				return runtimeapi.Result{}, err
			}
			recipient := ""
			if worker == f.first {
				if !strings.Contains(req.Instructions, "delivery to the operator") ||
					!strings.Contains(req.Instructions, shared) || strings.Contains(req.Instructions, private) {
					return runtimeapi.Result{}, fmt.Errorf("PO did not receive the exact explicit milestone offer")
				}
				// Add a historical reference to the receipt after claim. The
				// regular acceptance can retain it privately, but the explicit
				// receipt-level publication still forwards only new outputs.
				if _, err := f.s.db.Exec(`INSERT INTO attachment_shares(message_id,attachment_id)
					SELECT ?,id FROM attachments WHERE name='verified-static-source.txt' LIMIT 1`, source); err != nil {
					return runtimeapi.Result{}, err
				}
				recipient = root
			}
			return runtimeapi.Result{Actions: []runtimeapi.Action{
				{Type: "accept_result", Project: "alpha", Recipient: worker},
				{Type: "report", Project: "alpha", Recipient: recipient, Body: "Accepted this bounded preparation result."},
			}}, nil
		case req.Kind == "project_report":
			if !req.BacklogMilestonePublication || req.ProjectReportDecisionRecorded || len(req.Context) != 0 ||
				!strings.Contains(req.Instructions, shared) || strings.Contains(req.Instructions, "verified-static-source.txt") {
				return runtimeapi.Result{}, fmt.Errorf("invalid exact Root milestone payload")
			}
			return runtimeapi.Result{Text: "The PO accepted a preparation milestone. Original delivery remains pending."}, nil
		default:
			return runtimeapi.Result{Text: "The original saved plan is unchanged."}, nil
		}
	})
	go func() { stop <- f.s.Run(ctx, runner) }()
	waitProjectPlanCount(t, f.s, 1, `SELECT count(*) FROM backlog_milestone_publications m
		JOIN jobs relay ON relay.source_id=m.message_id AND relay.kind='project_report' AND relay.status='completed'
		JOIN project_report_deliveries delivered ON delivered.relay_job_id=relay.id
		JOIN messages operator ON operator.id=delivered.message_id AND operator.room_id='dm:operator:root'
		JOIN message_attachments linked ON linked.message_id=operator.id
		JOIN attachments a ON a.id=linked.attachment_id AND a.message_id=m.worker_receipt_id
		WHERE m.parent_id=? AND a.name=? AND CAST(a.content AS TEXT)=?
		 AND (SELECT count(*) FROM message_attachments other WHERE other.message_id=operator.id)=1`, f.parent, shared, submittedBytes)
	waitProjectPlanCount(t, f.s, 2, `SELECT count(*) FROM accepted_task_reports a
		JOIN backlog_stall_preparation_rows r ON r.child_id=a.task_id WHERE r.snapshot_id=?`, f.snapshot)
	waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM backlog_milestone_publications WHERE parent_id=?", f.parent)
	waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM tasks WHERE id=? AND status='assigned'", f.parent)
	waitProjectPlanCount(t, f.s, 0, "SELECT count(*) FROM approvals WHERE project_id='alpha'")
	if err := f.s.write(func(tx *sql.Tx) error {
		persisted, err := scanJob(tx.QueryRow("SELECT "+jobColumns+" FROM jobs WHERE source_id=(SELECT message_id FROM backlog_milestone_publications WHERE parent_id=?)", f.parent))
		if err != nil {
			return err
		}
		if err = persisted.decodeRequest(); err != nil {
			return err
		}
		if err = f.s.backlogMilestoneRequestCurrent(tx, persisted.job); err != nil {
			return err
		}
		changed := persisted.job
		changed.Request.Instructions += "\nUnrelated added source."
		if err := f.s.backlogMilestoneRequestCurrent(tx, changed); !errors.Is(err, errWorkflow) {
			return fmt.Errorf("changed frozen instructions remained eligible: %v", err)
		}
		changed = persisted.job
		changed.Source = newID()
		if err := f.s.backlogMilestoneRequestCurrent(tx, changed); !errors.Is(err, errWorkflow) {
			return fmt.Errorf("substituted source remained eligible: %v", err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

}
