package service

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"agentchat/src/internal/runtimeapi"
)

func TestBacklogMilestonePublicationIsExactAndOptional(t *testing.T) {
	exerciseBacklogMilestonePublication(t, false, "")
}

func TestBacklogMilestonesReviewAndReplanWithPOAndWorkerFences(t *testing.T) {
	exerciseBacklogMilestonePublication(t, true, "")
}

func TestBacklogMilestoneRecoversRejectedProgressWithFreshReview(t *testing.T) {
	exerciseBacklogMilestonePublication(t, true, "accept")
}

func TestBacklogMilestoneRecoversAndPublishesOnlyExplicitOriginals(t *testing.T) {
	exerciseBacklogMilestonePublication(t, true, "publish")
}

func TestBacklogMilestoneParksDeclinedFreshReviewWithoutStalling(t *testing.T) {
	exerciseBacklogMilestonePublication(t, true, "decline")
}

func exerciseBacklogMilestonePublication(t *testing.T, withPOFence bool, recoveryOutcome string) {
	t.Helper()
	f := newStalledBackboneFixture(t)
	var oldPOJob, oldPOWorkspace string
	if withPOFence {
		oldPOJob, oldPOWorkspace = startBacklogReviewFixturePOFence(t, f)
	}
	recoverOld := recoveryOutcome != ""
	var planStarts, seeded atomic.Int32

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
			plans := planStarts.Add(1)
			if plans == 2 && recoveryOutcome == "accept" {
				return runtimeapi.Result{Actions: []runtimeapi.Action{
					{Type: runtimeapi.BacklogPlanPreparationAction, Project: "alpha", BacklogIssueID: stalledSecondIssue, BacklogIssueRevision: "r1", BacklogDisposition: "ready", Recipient: f.second, Title: "Independent rule implementation", Body: "Implement the next independent rule covered by the saved issue."},
				}}, nil
			}
			if plans > 1 {
				return runtimeapi.Result{Text: "The two accepted preparations cover the independently verifiable static inputs in the remaining saved plan."}, nil
			}
			return runtimeapi.Result{Actions: []runtimeapi.Action{
				{Type: runtimeapi.BacklogPlanPreparationAction, Project: "alpha", BacklogIssueID: stalledFirstIssue, BacklogIssueRevision: "r1", BacklogDisposition: "ready", Recipient: f.first, Title: "Static fixture milestone", Body: "Return only the static reviewed fixture milestone."},
				{Type: runtimeapi.BacklogPlanPreparationAction, Project: "alpha", BacklogIssueID: stalledSecondIssue, BacklogIssueRevision: "r1", BacklogDisposition: "ready", Recipient: f.second, Title: "Private review checklist", Body: "Create a private static checklist for the independent review."},
			}}, nil
		case req.Kind == "work":
			name := private
			if recoveryOutcome == "accept" && planStarts.Load() > 1 {
				name = "independent-rule.txt"
			}
			if req.AgentID == f.first {
				name = shared
			}
			path := filepath.Join(req.Workspace, name)
			if err := os.WriteFile(path, []byte(submittedBytes), 0600); err != nil {
				return runtimeapi.Result{}, err
			}
			return runtimeapi.Result{Text: "A new bounded artifact is ready for PO review.", Attachments: []runtimeapi.Attachment{{Path: path, Name: name, MediaType: "text/plain"}}}, nil
		case req.Kind == "review":
			if withPOFence && (!req.IndependentReviewIsolation || req.Workspace == oldPOWorkspace || len(req.Context) != 2) {
				return runtimeapi.Result{}, fmt.Errorf("PO review opened old workspace or received unrelated context")
			}
			var worker, source string
			if err := f.s.db.QueryRow("SELECT agent_id FROM jobs WHERE task_id=? AND kind='work' AND status='completed'", req.TaskID).Scan(&worker); err != nil {
				return runtimeapi.Result{}, err
			}
			if err := f.s.db.QueryRow("SELECT source_id FROM jobs WHERE id=?", req.ID).Scan(&source); err != nil {
				return runtimeapi.Result{}, err
			}
			if recoveryOutcome == "accept" && planStarts.Load() > 1 {
				return runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "accept_result", Project: "alpha", Recipient: worker}}}, nil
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
				if !withPOFence {
					if _, err := f.s.db.Exec(`INSERT INTO attachment_shares(message_id,attachment_id)
					SELECT ?,id FROM attachments WHERE name='verified-static-source.txt' LIMIT 1`, source); err != nil {
						return runtimeapi.Result{}, err
					}
				}
				recipient = root
			}
			if withPOFence && worker == f.second {
				progress := runtimeapi.Result{Actions: []runtimeapi.Action{
					{Type: "accept_result", Project: "alpha", Recipient: worker},
					{Type: "report_progress", Project: "alpha", Recipient: root, Body: "Accepted the private preparation checklist. The saved plan remains open."},
				}}
				if recoverOld && seeded.Add(1) == 1 {
					payload, err := json.Marshal(progress)
					if err != nil {
						return runtimeapi.Result{}, err
					}
					// Seed the exact .51 durable rejection after the real worker
					// receipt, independent review claim and authorized start.
					err = f.s.write(func(tx *sql.Tx) error {
						if _, err := tx.Exec("UPDATE job_attempt_timing SET returned_at=invoked_at+1 WHERE job_id=?", req.ID); err != nil {
							return err
						}
						if _, err := tx.Exec("UPDATE jobs SET status='completed',result=?,diagnostic=? WHERE id=?", payload, rejectedBacklogFollowup, req.ID); err != nil {
							return err
						}
						if _, err := tx.Exec("UPDATE tasks SET status='blocked' WHERE id=? AND status='review'", req.TaskID); err != nil {
							return err
						}
						if err := workflowNotice(tx, "alpha", "blocked:"+req.ID, rejectedBacklogFollowup); err != nil {
							return err
						}
						return f.s.reconcileProjectWakes(tx, "alpha")
					})
					return progress, err
				}
				if recoverOld {
					err := f.s.write(func(tx *sql.Tx) error {
						fresh, err := scanJob(tx.QueryRow("SELECT "+jobColumns+" FROM jobs WHERE id=?", req.ID))
						if err != nil {
							return err
						}
						if err = fresh.decodeRequest(); err != nil {
							return err
						}
						invalid := runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "request_approval", Title: "Unrelated operation", Body: "Do unrelated work."}}}
						if err := f.s.applyResult(tx, fresh.job, invalid, nil); !errors.Is(err, errWorkflow) || !strings.Contains(err.Error(), "recovered backlog review") {
							return fmt.Errorf("unoffered fresh recovery action was not scoped: %v", err)
						}
						return nil
					})
					if err != nil {
						return runtimeapi.Result{}, err
					}
				}
				if recoveryOutcome == "decline" {
					return runtimeapi.Result{Text: "The checklist lacks the representative input needed for acceptance."}, nil
				}
				if recoveryOutcome == "publish" {
					progress.Actions[1] = runtimeapi.Action{Type: "report", Project: "alpha", Recipient: root, Body: "The recovered checklist is ready to share."}
				}
				return progress, nil
			}
			return runtimeapi.Result{Actions: []runtimeapi.Action{
				{Type: "accept_result", Project: "alpha", Recipient: worker},
				{Type: "report", Project: "alpha", Recipient: recipient, Body: "Accepted this bounded preparation result."},
			}}, nil
		case req.Kind == "project_report":
			exactNames := strings.Contains(req.Instructions, shared) && !strings.Contains(req.Instructions, private)
			if recoveryOutcome == "publish" {
				exactNames = strings.Contains(req.Instructions, shared) != strings.Contains(req.Instructions, private)
			}
			if !req.BacklogMilestonePublication || req.ProjectReportDecisionRecorded || len(req.Context) != 0 ||
				!exactNames || strings.Contains(req.Instructions, "verified-static-source.txt") {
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
	if recoveryOutcome == "decline" {
		waitProjectPlanCount(t, f.s, 1, `SELECT count(*) FROM backlog_stalled_review_recoveries recovery
			JOIN jobs old ON old.id=recovery.failed_job_id AND old.diagnostic=? AND old.status='completed'
			JOIN jobs fresh ON fresh.id=recovery.review_job_id AND fresh.status='completed'
			 AND instr(fresh.diagnostic,'did not accept the recovered backlog receipt')>0
			 AND instr(CAST(fresh.result AS TEXT),'lacks the representative input')>0
			JOIN tasks child ON child.id=fresh.task_id AND child.status='blocked'
			JOIN workflow_notices notice ON notice.event_key='blocked:'||fresh.id
			WHERE NOT EXISTS(SELECT 1 FROM accepted_task_reports accepted WHERE accepted.task_id=child.id)`, rejectedBacklogFollowup)
		waitProjectPlanCount(t, f.s, 2, `SELECT count(*) FROM backlog_stall_preparation_turns t
			JOIN jobs j ON j.id=t.job_id AND j.status='completed' WHERE t.snapshot_id=?`, f.snapshot)
		for range 2 {
			if err := f.s.write(func(tx *sql.Tx) error { return f.s.reconcileStalledSliceReviewRecoveries(tx, "alpha") }); err != nil {
				t.Fatal(err)
			}
		}
		assertStalledReviewAndNewWorkOnce(t, f, 0)
		if seeded.Load() != 2 {
			t.Fatalf("the declined recovery was retried: %d review invocations", seeded.Load())
		}
		return
	}
	waitProjectPlanCount(t, f.s, 2, `SELECT count(*) FROM accepted_task_reports a
		JOIN backlog_stall_preparation_rows r ON r.child_id=a.task_id WHERE r.snapshot_id=?`, f.snapshot)
	if recoverOld {
		for range 2 {
			if err := f.s.write(func(tx *sql.Tx) error { return f.s.reconcileStalledSliceReviewRecoveries(tx, "alpha") }); err != nil {
				t.Fatal(err)
			}
		}
		waitProjectPlanCount(t, f.s, 1, `SELECT count(*) FROM backlog_stalled_review_recoveries recovery
			JOIN jobs old ON old.id=recovery.failed_job_id AND old.diagnostic=? AND old.status='completed'
			JOIN jobs fresh ON fresh.id=recovery.review_job_id AND fresh.source_id<>old.source_id AND fresh.status='completed'
			JOIN job_attempt_timing attempt ON attempt.job_id=fresh.id AND attempt.invoked_at IS NOT NULL
			JOIN accepted_task_reports accepted ON accepted.job_id=fresh.id
			WHERE old.task_id=fresh.task_id`, rejectedBacklogFollowup)
		if recoveryOutcome == "accept" {
			waitProjectPlanCount(t, f.s, 1, `SELECT count(*) FROM backlog_stall_preparation_rows slice
				JOIN tasks child ON child.id=slice.child_id AND child.title LIKE '%Independent rule implementation'
				JOIN jobs work ON work.task_id=child.id AND work.kind='work'
				JOIN job_attempt_timing started ON started.job_id=work.id AND started.invoked_at IS NOT NULL
				WHERE slice.snapshot_id=?`, f.snapshot)
		}
		if seeded.Load() != 2 {
			t.Fatalf("expected one historic and one fresh private review invocation, got %d", seeded.Load())
		}
	}
	publicationCount := 1
	if recoveryOutcome == "publish" {
		publicationCount++
		waitProjectPlanCount(t, f.s, 1, `SELECT count(*) FROM backlog_stalled_review_recoveries recovery
			JOIN backlog_milestone_publications m ON m.review_job_id=recovery.review_job_id
			JOIN jobs relay ON relay.source_id=m.message_id AND relay.kind='project_report' AND relay.status='completed'
			JOIN project_report_deliveries delivered ON delivered.relay_job_id=relay.id
			JOIN message_attachments linked ON linked.message_id=delivered.message_id
			JOIN attachments a ON a.id=linked.attachment_id AND a.message_id=m.worker_receipt_id
			WHERE a.name=? AND CAST(a.content AS TEXT)=?`, private, submittedBytes)
	}
	waitProjectPlanCount(t, f.s, publicationCount, "SELECT count(*) FROM backlog_milestone_publications WHERE parent_id=?", f.parent)
	waitProjectPlanCount(t, f.s, 0, `SELECT count(*) FROM po_parent_outcome_events outcome
		JOIN backlog_stall_preparation_rows slice ON slice.child_id=outcome.child_task_id WHERE slice.snapshot_id=?`, f.snapshot)
	waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM tasks WHERE id=? AND status='assigned'", f.parent)
	waitProjectPlanCount(t, f.s, 0, "SELECT count(*) FROM approvals WHERE project_id='alpha'")
	if withPOFence {
		waitProjectPlanCount(t, f.s, 1, `SELECT count(*) FROM accepted_task_reports accepted
			JOIN messages report ON report.id=accepted.message_id AND report.recipient=report.sender
			JOIN message_attachments linked ON linked.message_id=report.id
			JOIN attachments a ON a.id=linked.attachment_id
			JOIN backlog_stall_preparation_rows r ON r.child_id=accepted.task_id
			WHERE r.snapshot_id=? AND a.name=? AND CAST(a.content AS TEXT)=?`, f.snapshot, private, submittedBytes)
		if recoveryOutcome != "publish" {
			waitProjectPlanCount(t, f.s, 1, `SELECT count(*) FROM po_explicit_progress progress
			JOIN messages m ON m.id=progress.message_id AND m.recipient='root'
			JOIN backlog_stall_preparation_rows r ON r.child_id=m.task_id
			WHERE r.snapshot_id=? AND m.text LIKE 'Accepted the private preparation checklist.%'`, f.snapshot)
		}
		expectedReviews := 2
		if recoveryOutcome == "accept" {
			expectedReviews++
		}
		waitProjectPlanCount(t, f.s, expectedReviews, `SELECT count(*) FROM independent_review_workspaces custody
			JOIN backlog_stall_preparation_rows r ON r.child_id=custody.child_task_id
			JOIN jobs review ON review.id=custody.job_id AND review.status='completed' AND COALESCE(review.diagnostic,'')=''
			JOIN job_attempt_timing attempt ON attempt.job_id=review.id AND attempt.invoked_at IS NOT NULL
			JOIN clean_workspace_jobs clean ON clean.job_id=review.id AND clean.path<>?
			WHERE r.snapshot_id=? AND custody.uncertain_job_id=? AND custody.blocked=0`, oldPOWorkspace, f.snapshot, oldPOJob)
		waitProjectPlanCount(t, f.s, 1, `SELECT count(*) FROM backlog_stall_preparation_turns t
			JOIN jobs j ON j.id=t.job_id AND j.status='completed' AND COALESCE(j.diagnostic,'')=''
			WHERE t.snapshot_id=? AND instr(CAST(j.result AS TEXT),'accepted preparations cover')>0`, f.snapshot)
		if recoveryOutcome == "accept" {
			assertStalledReviewAndNewWorkOnce(t, f, 1)
		}
		waitProjectPlanCount(t, f.s, 2, `SELECT count(*) FROM jobs
			WHERE id IN (?,?) AND status='uncertain' AND result IS NULL`, oldPOJob, f.fencedWorkerJob)
		for _, path := range []struct{ workspace, name, value string }{
			{oldPOWorkspace, "old-po.txt", "unsettled previous project-owner workspace"},
			{f.fencedWorkspace, "unresolved-state.txt", "uncertain original workspace"},
		} {
			bytes, err := os.ReadFile(filepath.Join(path.workspace, path.name))
			if err != nil || string(bytes) != path.value {
				t.Fatalf("historical work was touched: %q, %v", bytes, err)
			}
		}
	}

	if err := f.s.write(func(tx *sql.Tx) error {
		persisted, err := scanJob(tx.QueryRow("SELECT "+jobColumns+" FROM jobs WHERE source_id=(SELECT message_id FROM backlog_milestone_publications WHERE parent_id=? ORDER BY rowid LIMIT 1)", f.parent))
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

// Restore the already-recorded historical fence. Current work, reviews,
// publication, and next-plan admission all run through normal service gates.
func startBacklogReviewFixturePOFence(t *testing.T, f stalledBackboneFixture) (string, string) {
	t.Helper()
	id, source := newID(), newID()
	var workspace string
	var stalePlanning bool
	if err := f.s.write(func(tx *sql.Tx) error {
		pending, err := f.s.stalledBacklogOffer(tx, f.snapshot)
		if err != nil {
			return err
		}
		t.Logf("before historical PO fence: %d eligible snapshot rows", len(pending.issues))
		po, err := getAgent(tx, f.po)
		if err != nil {
			return err
		}
		workspace, err = f.s.provisionPersistentAgent(tx, "alpha", po.ID)
		if err != nil {
			return err
		}
		if err = addMessage(tx, source, "service", f.po, "system", "Earlier unrelated PO follow-up.", "alpha", f.task); err != nil {
			return err
		}
		req := runtimeapi.Request{ID: id, AgentID: f.po, Role: "po", Kind: "po_followup", ProjectID: "alpha", TaskID: f.task, Workspace: workspace, Model: po.Model, Effort: po.Effort}
		if err = insertQueuedJob(tx, req, source); err != nil {
			return err
		}
		if _, _, err = f.s.bindPersistentWorkspace(tx, po, "alpha", id); err != nil {
			return err
		}
		if _, err = tx.Exec("UPDATE jobs SET status='uncertain',diagnostic='Recorded rejection before app apply' WHERE id=?", id); err != nil {
			return err
		}
		if _, err = tx.Exec("UPDATE tasks SET status='blocked' WHERE id=?", f.task); err != nil {
			return err
		}
		if _, err = tx.Exec(`INSERT INTO job_attempt_timing(job_id,ordinal,claimed_at,invoked_at,returned_at,settled_at,outcome)
			VALUES(?,1,1,2,3,4,'uncertain')`, id); err != nil {
			return err
		}
		// Record a legitimate roster change after the earlier fixture's
		// pre-start obsolete offer. The two chosen workers are unchanged.
		if _, err = tx.Exec("INSERT INTO agents VALUES(?,'Reserve reviewer','worker','alpha','model','medium')", newID()); err != nil {
			return err
		}
		pending, err = f.s.stalledBacklogOffer(tx, f.snapshot)
		if err != nil {
			return err
		}
		t.Logf("with historical PO fence: %d eligible snapshot rows", len(pending.issues))
		if err = f.s.reconcileProjectWakes(tx, "alpha"); err != nil {
			return err
		}
		if err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM backlog_stall_preparation_turns t JOIN jobs j ON j.id=t.job_id
		 WHERE t.snapshot_id=? AND j.status='pending' AND t.state_key<>?)`, f.snapshot, pending.key).Scan(&stalePlanning); err != nil {
			return err
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if stalePlanning {
		// The fixture first saved an offer while the original report was
		// settling. Let the existing first-claim gate settle that obsolete
		// request before emitting the normal next durable-state wake.
		if j, err := f.s.claim(map[string]bool{root: true, f.worker: true, f.first: true, f.second: true}); err != nil || j != nil {
			t.Fatalf("obsolete preparation request unexpectedly claimed: %v", err)
		}
	}
	if err := f.s.write(func(tx *sql.Tx) error { return f.s.reconcileProjectWakes(tx, "alpha") }); err != nil {
		t.Fatal(err)
	}

	if workspace == "" || workspace == f.fencedWorkspace {
		t.Fatal("old PO request lacks its own persistent workspace")
	}
	if err := os.MkdirAll(workspace, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workspace, "old-po.txt"), []byte("unsettled previous project-owner workspace"), 0600); err != nil {
		t.Fatal(err)
	}
	return id, workspace
}

func assertStalledReviewAndNewWorkOnce(t *testing.T, f stalledBackboneFixture, expectedNewWork int) {
	t.Helper()
	for range 3 {
		if err := f.s.write(func(tx *sql.Tx) error { return f.s.reconcileProjectWakes(tx, "alpha") }); err != nil {
			t.Fatal(err)
		}
	}
	waitProjectPlanCount(t, f.s, 1, `SELECT count(*) FROM backlog_stalled_review_recoveries recovery
		JOIN jobs fresh ON fresh.id=recovery.review_job_id
		JOIN backlog_stall_preparation_rows slice ON slice.child_id=fresh.task_id
		WHERE slice.snapshot_id=?`, f.snapshot)
	waitProjectPlanCount(t, f.s, 2, `SELECT count(*) FROM jobs review
		JOIN backlog_stall_preparation_rows slice ON slice.child_id=review.task_id
		JOIN tasks child ON child.id=slice.child_id
		JOIN job_attempt_timing started ON started.job_id=review.id AND started.invoked_at IS NOT NULL
		WHERE slice.snapshot_id=? AND review.kind='review' AND child.title LIKE '%Private review checklist'`, f.snapshot)
	waitProjectPlanCount(t, f.s, expectedNewWork, `SELECT count(*) FROM jobs work
		JOIN backlog_stall_preparation_rows slice ON slice.child_id=work.task_id
		JOIN tasks child ON child.id=slice.child_id
		WHERE slice.snapshot_id=? AND work.kind='work' AND child.title LIKE '%Independent rule implementation'`, f.snapshot)
}
