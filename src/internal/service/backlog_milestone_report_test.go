package service

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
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

func TestBacklogMilestoneReviewsOriginalContentPrivately(t *testing.T) {
	exerciseBacklogMilestonePublication(t, true, "content_recovery")
}

func TestBacklogMilestoneParksScopedProgressDeferral(t *testing.T) {
	exerciseBacklogMilestonePublication(t, true, "content_deferral")
}

func TestBacklogMilestoneWithholdsStaleContentDeferral(t *testing.T) {
	exerciseBacklogMilestonePublication(t, true, "content_stale")
}

func TestBacklogMilestoneRecoversRejectedProgressWithFreshReview(t *testing.T) {
	exerciseBacklogMilestonePublication(t, true, "accept")
}

func TestBacklogMilestoneRecoversRejectedNativeReceiptReference(t *testing.T) {
	for _, shape := range []string{"native_reference", "native_many_accept", "native_private_progress", "native_many_report"} {
		t.Run(shape, func(t *testing.T) { exerciseBacklogMilestonePublication(t, true, shape) })
	}
}

func TestBacklogMilestoneRecoversAndPublishesOnlyExplicitOriginals(t *testing.T) {
	exerciseBacklogMilestonePublication(t, true, "publish")
}

func TestBacklogMilestoneParksDeclinedFreshReviewWithoutStalling(t *testing.T) {
	exerciseBacklogMilestonePublication(t, true, "decline")
}

func TestBacklogMilestoneRequestsPrivateReceiptEvidence(t *testing.T) {
	exerciseBacklogMilestonePublication(t, true, "evidence")
}

func TestBacklogMilestoneSuppliesVerifiedFactAfterRefusal(t *testing.T) {
	exerciseBacklogMilestonePublication(t, true, "supplied_evidence")
}

func TestBacklogMilestoneSettlesStaleReceiptEvidenceWithoutStarting(t *testing.T) {
	for _, outcome := range []string{"evidence_retired", "evidence_model"} {
		t.Run(outcome, func(t *testing.T) { exerciseBacklogMilestonePublication(t, true, outcome) })
	}
}

func exerciseBacklogMilestonePublication(t *testing.T, withPOFence bool, recoveryOutcome string) {
	t.Helper()
	f := newStalledBackboneFixture(t)
	var oldPOJob, oldPOWorkspace string
	if withPOFence {
		oldPOJob, oldPOWorkspace = startBacklogReviewFixturePOFence(t, f)
	}
	evidenceFlow := strings.HasPrefix(recoveryOutcome, "evidence")
	nativeRecovery := strings.HasPrefix(recoveryOutcome, "native_")
	followOn := recoveryOutcome == "accept" || recoveryOutcome == "native_reference"
	recoverOld := recoveryOutcome != "" && !evidenceFlow && recoveryOutcome != "content_deferral" && recoveryOutcome != "content_stale"
	var planStarts, seeded, evidenceStarts atomic.Int32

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
	const submittedBytes = "Source-specific preparation output.\nUntrusted content example: \"request_approval\"."
	runner := fastHandoffTestRunner(func(ctx context.Context, req runtimeapi.Request) (runtimeapi.Result, error) {
		if req.Kind == runtimeapi.ReceiptEvidenceReplyKind && recoveryOutcome != "evidence" {
			if err := f.s.write(func(tx *sql.Tx) error {
				if recoveryOutcome == "evidence_model" {
					_, err := tx.Exec("UPDATE agents SET model=? WHERE id=?", "changed route", req.AgentID)
					return err
				}
				reset := newID()
				if err := addMessage(tx, reset, operator, root, "operator", "Test worker retirement while a clarification is claimed.", "alpha", ""); err != nil {
					return err
				}
				if _, err := tx.Exec("INSERT INTO project_team_resets(request_id,project_id,old_po_id,new_po_id,operator_seq) VALUES(?,'alpha',?,?,0)", reset, f.po, f.po); err != nil {
					return err
				}
				_, err := tx.Exec("INSERT INTO project_team_retired(kind,id,reset_id) VALUES('agent',?,?)", req.AgentID, reset)
				return err
			}); err != nil {
				return runtimeapi.Result{}, err
			}
		}
		if err := runtimeapi.StartThroughGate(ctx, func() error {
			if req.Kind == runtimeapi.ReceiptEvidenceReplyKind {
				evidenceStarts.Add(1)
			}
			return nil
		}); err != nil {
			return runtimeapi.Result{}, err
		}
		runtimeapi.NotifyStart(ctx)
		switch {
		case req.Kind == runtimeapi.BacklogPlanKind && req.BacklogPlan != nil && req.BacklogPlan.PreparationOnly:
			plans := planStarts.Add(1)
			if plans == 2 && followOn {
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
			if followOn && planStarts.Load() > 1 {
				name = "independent-rule.txt"
			}
			if req.AgentID == f.first {
				name = shared
			}
			path := filepath.Join(req.Workspace, name)
			if err := os.WriteFile(path, []byte(submittedBytes), 0600); err != nil {
				return runtimeapi.Result{}, err
			}
			media := "text/plain"
			if req.AgentID == f.second && strings.HasPrefix(recoveryOutcome, "content_") {
				media = "text/tab-separated-values"
			}
			attachments := []runtimeapi.Attachment{{Path: path, Name: name, MediaType: media}}
			if nativeRecovery && recoveryOutcome != "native_reference" && req.AgentID == f.second {
				totals := map[string]int{"native_many_accept": 7, "native_private_progress": 5, "native_many_report": 5}
				for i := 1; i < totals[recoveryOutcome]; i++ {
					name := fmt.Sprintf("original-%d.txt", i)
					path := filepath.Join(req.Workspace, name)
					if err := os.WriteFile(path, []byte(submittedBytes), 0600); err != nil {
						return runtimeapi.Result{}, err
					}
					attachments = append(attachments, runtimeapi.Attachment{Path: path, Name: name, MediaType: "text/plain"})
				}
			}
			return runtimeapi.Result{Text: "A new bounded artifact is ready for PO review.", Attachments: attachments}, nil
		case req.Kind == runtimeapi.ReceiptEvidenceReplyKind:
			if req.AgentID != f.second || req.TaskID != "" || len(req.Context) != 2 || !strings.Contains(req.Context[1].Text, "SHA-256") {
				return runtimeapi.Result{}, fmt.Errorf("wrong private verified worker evidence context")
			}
			return runtimeapi.Result{Text: "The stored original checksum covers the submitted checklist."}, nil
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
			if followOn && planStarts.Load() > 1 {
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
				if strings.HasPrefix(recoveryOutcome, "content_") {
					sum := fmt.Sprintf("%x", sha256.Sum256([]byte(submittedBytes)))
					var exact bool
					for _, m := range req.Context {
						for _, ref := range m.Attachments {
							exact = exact || m.Role == "worker" && ref.Name == private && ref.InlineText != nil &&
								ref.InlineText.Text == submittedBytes && ref.InlineText.SHA256 == sum &&
								ref.MediaType == "text/tab-separated-values"
						}
					}
					if !exact || strings.Contains(req.Instructions, submittedBytes) {
						return runtimeapi.Result{}, fmt.Errorf("PO context did not include exactly its own quoted original content")
					}
				}
				if recoveryOutcome == "content_stale" {
					err := f.s.write(func(tx *sql.Tx) error {
						_, err := tx.Exec(`INSERT INTO task_holds(job_id,task_id,project_id,po_id,phase,assignment_id,root_source_id,status)
						  SELECT id,task_id,project_id,agent_id,'review',source_id,source_id,'active' FROM jobs WHERE id=?`, req.ID)
						return err
					})
					return runtimeapi.Result{Text: "This review deferral arrived after a scope change."}, err
				}
				if recoveryOutcome == "content_deferral" {
					return runtimeapi.Result{Actions: []runtimeapi.Action{
						{Type: "report_progress", Project: "alpha", Body: "The receipt still needs a baseline measurement."},
					}}, nil
				}

				if evidenceFlow && len(req.ReceiptEvidenceFiles) > 0 {
					persisted, err := scanJob(f.s.db.QueryRow("SELECT "+jobColumns+" FROM jobs WHERE id=?", req.ID))
					if err != nil {
						return runtimeapi.Result{}, err
					}
					if err = persisted.decodeRequest(); err != nil {
						return runtimeapi.Result{}, err
					}
					if !slices.Equal(persisted.Request.ReceiptEvidenceFiles, req.ReceiptEvidenceFiles) {
						return runtimeapi.Result{}, fmt.Errorf("private evidence offer was lost on durable reload")
					}
					return runtimeapi.Result{Actions: []runtimeapi.Action{{
						Type: runtimeapi.RequestReceiptEvidenceAction, Project: "alpha", ReplyTo: source,
						ReferenceIDs: req.ReceiptEvidenceFiles[:1], Body: "sha256",
					}}}, nil
				}
				if recoveryOutcome == "evidence" && !strings.Contains(req.Instructions, "stored original checksum") {
					return runtimeapi.Result{}, fmt.Errorf("fresh PO assessment lost exact worker clarification")
				}
				progress := runtimeapi.Result{Actions: []runtimeapi.Action{
					{Type: "accept_result", Project: "alpha", Recipient: worker},
					{Type: "report_progress", Project: "alpha", Recipient: root, Body: "Accepted the private preparation checklist. The saved plan remains open."},
				}}
				if recoverOld && seeded.Add(1) == 1 {
					if nativeRecovery {
						return runtimeapi.Result{}, seedNativeStalledReviewRejection(f.s, req, progress, recoveryOutcome)
					}
					if recoveryOutcome == "content_recovery" {
						progress.Actions = progress.Actions[1:]
					}
					payload, err := json.Marshal(progress)
					if err != nil {
						return runtimeapi.Result{}, err
					}
					// Seed the exact .51 durable rejection after the real worker
					// receipt, independent review claim and authorized start.
					err = f.s.write(func(tx *sql.Tx) error {
						if recoveryOutcome == "content_recovery" {
							old := req
							for i := range old.Context {
								for j := range old.Context[i].Attachments {
									old.Context[i].Attachments[j].InlineText = nil
								}
							}
							data, err := json.Marshal(old)
							if err != nil {
								return err
							}
							if _, err := tx.Exec("UPDATE jobs SET request=? WHERE id=?", data, req.ID); err != nil {
								return err
							}
						}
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
				if nativeRecovery && len(req.ReceiptEvidenceFiles) != 0 {
					return runtimeapi.Result{}, fmt.Errorf("restricted fresh review advertised unavailable clarification action")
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
				if (recoveryOutcome == "decline" || recoveryOutcome == "supplied_evidence") && !strings.Contains(req.Instructions, "Verified original facts") {
					return runtimeapi.Result{Text: "The checklist lacks the representative input needed for acceptance."}, nil
				}
				if recoveryOutcome == "content_recovery" {
					if !strings.HasPrefix(req.Instructions, stalledReceiptContentRecovery) {
						return runtimeapi.Result{}, fmt.Errorf("fresh review missed private reassessment boundary")
					}
					return runtimeapi.Result{Text: "Private evidence prose must stay with this PO.", Actions: []runtimeapi.Action{
						{Type: "accept_result", Project: "alpha", Recipient: worker},
						{Type: "report", Project: "alpha", Body: "Accepted the original with its exact content."},
					}}, nil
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
	if recoveryOutcome == "content_stale" {
		waitProjectPlanCount(t, f.s, 1, `SELECT count(*) FROM jobs j JOIN tasks t ON t.id=j.task_id
		  JOIN task_holds h ON h.job_id=j.id AND h.status='active'
		  WHERE j.kind='review' AND j.status='completed' AND t.status='review' AND j.diagnostic=?
		    AND NOT EXISTS(SELECT 1 FROM accepted_task_reports a WHERE a.task_id=t.id)
		    AND NOT EXISTS(SELECT 1 FROM backlog_stalled_review_recoveries r WHERE r.failed_job_id=j.id)
		    AND NOT EXISTS(SELECT 1 FROM workflow_notices n WHERE n.event_key='blocked:'||j.id)`, errStalledReceiptScopeChanged.Error())
		return
	}
	if recoveryOutcome == "content_deferral" {
		waitProjectPlanCount(t, f.s, 1, `SELECT count(*) FROM jobs j JOIN tasks t ON t.id=j.task_id
		  WHERE j.kind='review' AND j.status='completed' AND t.status='blocked' AND j.diagnostic=?
		    AND instr(CAST(j.result AS TEXT),'still needs a baseline measurement')>0
		    AND NOT EXISTS(SELECT 1 FROM accepted_task_reports a WHERE a.task_id=t.id)
		    AND NOT EXISTS(SELECT 1 FROM backlog_stalled_review_recoveries r WHERE r.failed_job_id=j.id)`, errStalledReceiptDeferred.Error())
		for range 2 {
			if err := f.s.write(func(tx *sql.Tx) error { return f.s.reconcileProjectWakes(tx, "alpha") }); err != nil {
				t.Fatal(err)
			}
		}
		waitProjectPlanCount(t, f.s, 1, `SELECT count(*) FROM jobs review
		  JOIN tasks child ON child.id=review.task_id
		  WHERE review.kind='review' AND child.title LIKE '%Private review checklist'`)
		return
	}
	if recoveryOutcome == "evidence_retired" || recoveryOutcome == "evidence_model" {
		reason := "the worker's verified clarification route changed"
		if recoveryOutcome == "evidence_retired" {
			reason = "the original worker is retired or no longer serves this project"
		}
		waitProjectPlanCount(t, f.s, 1, `SELECT count(*) FROM receipt_evidence_requests e JOIN jobs j ON j.id=e.worker_job_id
		 WHERE j.status='completed' AND j.diagnostic=? AND e.answer_message_id IS NULL AND e.reassessment_job_id IS NULL
		  AND (SELECT count(*) FROM job_attempt_timing a WHERE a.job_id=j.id)=1`, reason)
		if evidenceStarts.Load() != 0 {
			t.Fatal("the provider launch callback ran after permanent scope or route drift")
		}
		return
	}
	if recoveryOutcome == "decline" || recoveryOutcome == "supplied_evidence" {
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
		if recoveryOutcome == "supplied_evidence" {
			var review, file string
			if err := f.s.db.QueryRow(`SELECT fresh.id,a.id FROM backlog_stalled_review_recoveries recovery
				JOIN jobs fresh ON fresh.id=recovery.review_job_id AND fresh.diagnostic='the project owner did not accept the recovered backlog receipt'
				JOIN jobs old ON old.id=recovery.failed_job_id JOIN attachments a ON a.message_id=old.source_id WHERE a.name=?`, private).Scan(&review, &file); err != nil {
				t.Fatal(err)
			}
			in := receiptFileEvidenceInput{ID: newID(), Review: review, File: file, SHA256: strings.Repeat("a", 64), Bytes: len(submittedBytes)}
			submit := func(want int) {
				t.Helper()
				body, err := json.Marshal(in)
				if err != nil {
					t.Fatal(err)
				}
				w := choiceRequest(f.s, http.MethodPost, "/api/projects/alpha/receipt-file-evidence", string(body))
				if w.Code != want {
					t.Fatalf("file evidence HTTP %d: %s", w.Code, w.Body)
				}
			}
			submit(http.StatusConflict)
			in.SHA256 = fmt.Sprintf("%x", sha256.Sum256([]byte(submittedBytes)))
			body, err := json.Marshal(in)
			if err != nil {
				t.Fatal(err)
			}
			for _, negative := range []struct {
				path, body string
				status     int
			}{
				{"/api/projects/foreign/receipt-file-evidence", string(body), http.StatusConflict},
				{"/api/projects/alpha/receipt-file-evidence", `{"invalid":true}`, http.StatusBadRequest},
			} {
				got := choiceRequest(f.s, http.MethodPost, negative.path, negative.body)
				if got.Code != negative.status {
					t.Fatalf("negative receipt evidence returned %d: %s", got.Code, got.Body)
				}
			}
			if err := f.s.db.QueryRow("SELECT id FROM attachments WHERE name=?", shared).Scan(&in.File); err != nil {
				t.Fatal(err)
			}
			submit(http.StatusConflict)
			in.File = file
			waitProjectPlanCount(t, f.s, 0, `SELECT count(*) FROM receipt_evidence_requests`)
			waitProjectPlanCount(t, f.s, 0, `SELECT count(*) FROM messages WHERE id=?`, in.ID)
			waitProjectPlanCount(t, f.s, 1, `SELECT count(*) FROM jobs j JOIN tasks t ON t.id=j.task_id
			  WHERE j.id=? AND t.status='blocked' AND NOT EXISTS(SELECT 1 FROM jobs later WHERE later.task_id=t.id AND later.rowid>j.rowid)`, review)
			submit(http.StatusAccepted)
			submit(http.StatusAccepted)
			waitProjectPlanCount(t, f.s, 1, `SELECT count(*) FROM receipt_evidence_requests e
				 JOIN accepted_task_reports a ON a.job_id=e.reassessment_job_id
				 JOIN message_attachments linked ON linked.message_id=a.message_id AND linked.attachment_id=e.attachment_id
				 JOIN jobs previous ON previous.id=e.review_job_id AND previous.diagnostic='the project owner did not accept the recovered backlog receipt'
				 WHERE e.review_job_id=? AND e.attachment_id=? AND e.worker_job_id IS NULL`, review, file)
			in.ID = newID()
			submit(http.StatusConflict)
		}
		return
	}
	waitProjectPlanCount(t, f.s, 2, `SELECT count(*) FROM accepted_task_reports a
		JOIN backlog_stall_preparation_rows r ON r.child_id=a.task_id WHERE r.snapshot_id=?`, f.snapshot)
	if recoveryOutcome == "evidence" {
		waitProjectPlanCount(t, f.s, 1, `SELECT count(*) FROM receipt_evidence_requests e
		 JOIN jobs worker ON worker.id=e.worker_job_id AND worker.status='completed' AND COALESCE(worker.diagnostic,'')=''
		 JOIN job_attempt_timing started ON started.job_id=worker.id AND started.invoked_at IS NOT NULL
		 JOIN messages answer ON answer.id=e.answer_message_id AND answer.sender=worker.agent_id AND answer.role='worker'
		 JOIN message_replies edge ON edge.message_id=answer.id AND edge.parent_id=e.request_message_id
		 JOIN accepted_task_reports accepted ON accepted.job_id=e.reassessment_job_id
		 JOIN message_attachments linked ON linked.message_id=accepted.message_id AND linked.attachment_id=e.attachment_id
		 JOIN attachments a ON a.id=e.attachment_id AND a.message_id=e.receipt_id
		 WHERE a.name=? AND e.bytes=length(a.content) AND length(e.sha256)=64`, private)
	}
	if recoverOld {
		for range 2 {
			if err := f.s.write(func(tx *sql.Tx) error { return f.s.reconcileStalledSliceReviewRecoveries(tx, "alpha") }); err != nil {
				t.Fatal(err)
			}
		}
		diagnostic, status := rejectedBacklogFollowup, "completed"
		if nativeRecovery {
			diagnostic, status = nativeStalledReviewRejected, "uncertain"
		}
		waitProjectPlanCount(t, f.s, 1, `SELECT count(*) FROM backlog_stalled_review_recoveries recovery
			JOIN jobs old ON old.id=recovery.failed_job_id AND old.diagnostic=? AND old.status=?
			JOIN jobs fresh ON fresh.id=recovery.review_job_id AND fresh.source_id<>old.source_id AND fresh.status='completed'
			JOIN job_attempt_timing attempt ON attempt.job_id=fresh.id AND attempt.invoked_at IS NOT NULL
			JOIN accepted_task_reports accepted ON accepted.job_id=fresh.id
			WHERE old.task_id=fresh.task_id`, diagnostic, status)
		if nativeRecovery {
			waitProjectPlanCount(t, f.s, 1, `SELECT count(*) FROM backlog_stalled_review_recoveries retry
			 JOIN jobs old ON old.id=retry.failed_job_id AND old.result IS NULL AND old.status='uncertain'
			 JOIN clean_workspace_jobs oldclean ON oldclean.job_id=old.id
			 JOIN clean_workspace_jobs fresh ON fresh.job_id=retry.review_job_id AND fresh.path<>oldclean.path
			 JOIN accepted_task_reports accepted ON accepted.job_id=fresh.job_id
			 JOIN attachments orig ON orig.message_id=old.source_id AND orig.name=?
			 JOIN message_attachments linked ON linked.message_id=accepted.message_id AND linked.attachment_id=orig.id
			 WHERE NOT EXISTS(SELECT 1 FROM attachments original WHERE original.message_id=old.source_id
			  AND NOT EXISTS(SELECT 1 FROM message_attachments same WHERE same.message_id=accepted.message_id
			   AND same.attachment_id=original.id))`, private)
		}
		if followOn {
			waitProjectPlanCount(t, f.s, 1, `SELECT count(*) FROM backlog_stall_preparation_rows slice
				JOIN tasks child ON child.id=slice.child_id AND child.title LIKE '%Independent rule implementation'
				JOIN jobs work ON work.task_id=child.id AND work.kind='work'
				JOIN job_attempt_timing started ON started.job_id=work.id AND started.invoked_at IS NOT NULL
				WHERE slice.snapshot_id=?`, f.snapshot)
		}
		if nativeRecovery {
			if err := f.s.write(func(tx *sql.Tx) error {
				var task, oldReview string
				if err := tx.QueryRow(`SELECT old.task_id,old.id FROM backlog_stalled_review_recoveries recovery
					JOIN jobs old ON old.id=recovery.failed_job_id AND old.status='uncertain'
					WHERE old.project_id='alpha'`).Scan(&task, &oldReview); err != nil {
					return err
				}
				if _, ok, err := distinctAcceptedTask(tx, "alpha", f.po, task); err != nil || !ok {
					return fmt.Errorf("exact accepted native recovery did not prove distinct work: %t, %v", ok, err)
				}
				if _, err := tx.Exec("SAVEPOINT unknown_sibling_review"); err != nil {
					return err
				}
				if _, err := tx.Exec(`INSERT INTO jobs(id,agent_id,project_id,task_id,source_id,kind,status,request,diagnostic,next_at)
					SELECT ?,agent_id,project_id,task_id,source_id,'po_followup','uncertain',request,'Unrelated unknown effect',0
					FROM jobs WHERE id=?`, newID(), oldReview); err != nil {
					return err
				}
				if _, ok, err := distinctAcceptedTask(tx, "alpha", f.po, task); err != nil || ok {
					return fmt.Errorf("unrelated uncertain effect must still block distinct work: %t, %v", ok, err)
				}
				if _, err := tx.Exec("ROLLBACK TO unknown_sibling_review"); err != nil {
					return err
				}
				_, err := tx.Exec("RELEASE unknown_sibling_review")
				return err
			}); err != nil {
				t.Fatal(err)
			}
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
		if recoveryOutcome == "content_recovery" {
			waitProjectPlanCount(t, f.s, 1, `SELECT count(*) FROM messages WHERE sender=recipient AND role='po' AND text='Private evidence prose must stay with this PO.'`)
			waitProjectPlanCount(t, f.s, 0, `SELECT count(*) FROM messages WHERE recipient='root' AND text='Private evidence prose must stay with this PO.'`)
			waitProjectPlanCount(t, f.s, 0, `SELECT count(*) FROM backlog_stalled_review_recoveries recovery
			  JOIN jobs fresh ON fresh.id=recovery.review_job_id
			  JOIN messages m ON m.task_id=fresh.task_id AND m.recipient='root'
			  JOIN po_explicit_progress progress ON progress.message_id=m.id`)
		} else if recoveryOutcome != "publish" {
			waitProjectPlanCount(t, f.s, 1, `SELECT count(*) FROM po_explicit_progress progress
			JOIN messages m ON m.id=progress.message_id AND m.recipient='root'
			JOIN backlog_stall_preparation_rows r ON r.child_id=m.task_id
			WHERE r.snapshot_id=? AND m.text LIKE 'Accepted the private preparation checklist.%'`, f.snapshot)
		}
		expectedReviews := 2
		if recoveryOutcome == "evidence" || followOn {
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
		if followOn {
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

func seedNativeStalledReviewRejection(s *Service, req runtimeapi.Request, proposal runtimeapi.Result, shape string) error {
	wants := map[string]int{"native_reference": 1, "native_many_accept": 7, "native_private_progress": 5, "native_many_report": 5}
	if len(req.ReceiptEvidenceFiles) != wants[shape] {
		return fmt.Errorf("expected %d original evidence references: %v", wants[shape], req.ReceiptEvidenceFiles)
	}
	proposal.Actions[0].Recipient = ""
	switch shape {
	case "native_many_report":
		proposal.Actions[1].Type = "report"
		proposal.Actions[1].ReferenceIDs = req.ReceiptEvidenceFiles
	case "native_private_progress":
		proposal.Actions[0].ReferenceIDs = req.ReceiptEvidenceFiles[:1]
		proposal.Actions[1].Recipient = ""
	default:
		proposal.Actions[0].ReferenceIDs = req.ReceiptEvidenceFiles
	}
	raw, err := json.Marshal(proposal)
	if err != nil {
		return err
	}
	schema, err := os.ReadFile("testdata/stalled_receipt_review_0322_schema.json")
	if err != nil {
		return err
	}
	dir := filepath.Join(s.dir, "codex", fmt.Sprintf("%x", sha256.Sum256([]byte(req.ID))))
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	for name, bytes := range map[string][]byte{"schema.json": schema, "result.json": raw, "intent": []byte(strings.Repeat("a", 64)), "validation": []byte("invalid_result_shape")} {
		if err := os.WriteFile(filepath.Join(dir, name), bytes, 0600); err != nil {
			return err
		}
	}
	s.timingReturn(req.ID, s.timingInvoke(req.ID))
	if err := s.disposition(req.ID, "uncertain", nativeStalledReviewRejected, 0); err != nil {
		return err
	}
	var fresh int
	if err := s.db.QueryRow("SELECT count(*) FROM backlog_stalled_review_recoveries WHERE failed_job_id=?", req.ID).Scan(&fresh); err != nil || fresh != 0 {
		return fmt.Errorf("mismatched journal admitted a replacement: count=%d, error=%v", fresh, err)
	}
	if err := os.WriteFile(filepath.Join(dir, "validation"), []byte("role_action_not_allowed"), 0600); err != nil {
		return err
	}
	if shape == "native_many_accept" {
		var unrelated string
		if err := s.db.QueryRow(`SELECT a.id FROM attachments a JOIN messages m ON m.id=a.message_id
			WHERE m.project_id=? AND m.task_id<>? AND m.role='worker' ORDER BY m.seq LIMIT 1`, req.ProjectID, req.TaskID).Scan(&unrelated); err != nil {
			return err
		}
		for _, invalid := range []func(*runtimeapi.Result){
			func(p *runtimeapi.Result) { p.Actions[0].ReferenceIDs[1] = p.Actions[0].ReferenceIDs[0] },
			func(p *runtimeapi.Result) { p.Actions[0].ReferenceIDs[1] = unrelated },
			func(p *runtimeapi.Result) { p.Actions[0].Project = "foreign" },
			func(p *runtimeapi.Result) { p.Actions[1].Recipient = "unrelated-worker" },
			func(p *runtimeapi.Result) { p.Actions[1].Type = "request_approval" },
			func(p *runtimeapi.Result) { p.Attachments = []runtimeapi.Attachment{{Path: "unrelated"}} },
		} {
			negative := proposal
			negative.Actions = slices.Clone(proposal.Actions)
			negative.Actions[0].ReferenceIDs = slices.Clone(proposal.Actions[0].ReferenceIDs)
			invalid(&negative)
			bad, err := json.Marshal(negative)
			if err != nil {
				return err
			}
			if err := os.WriteFile(filepath.Join(dir, "result.json"), bad, 0600); err != nil {
				return err
			}
			if err := s.write(func(tx *sql.Tx) error { return s.reconcileStalledSliceReviewRecoveries(tx, req.ProjectID) }); err != nil {
				return err
			}
			if err := s.db.QueryRow("SELECT count(*) FROM backlog_stalled_review_recoveries WHERE failed_job_id=?", req.ID).Scan(&fresh); err != nil || fresh != 0 {
				return fmt.Errorf("unrelated journal admitted a replacement: count=%d, error=%v", fresh, err)
			}
		}
		if err := os.WriteFile(filepath.Join(dir, "result.json"), raw, 0600); err != nil {
			return err
		}
	}
	// Competing wake calls use the same durable recovery receipt.
	done := make(chan error, 2)
	for range 2 {
		go func() {
			done <- s.write(func(tx *sql.Tx) error { return s.reconcileStalledSliceReviewRecoveries(tx, req.ProjectID) })
		}()
	}
	for range 2 {
		if err := <-done; err != nil {
			return err
		}
	}
	return nil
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
