package service

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"

	"agentchat/src/internal/runtimeapi"
)

func TestStalledReceiptRevisionReturnsOnlyExactOriginalToSameWorker(t *testing.T) {
	for _, test := range []struct {
		name                                                      string
		historical, withSource, stale, unavailable, legacyUpgrade bool
		upgradeControl, freshDisposition, malformed, repeated     string
	}{
		{name: "current"},
		{name: "identical-correction-unchanged-evidence", repeated: "unchanged"},
		{name: "distinct-correction-unchanged-evidence", repeated: "different"},
		{name: "equivalent-observed-and-required", malformed: "equal"},
		{name: "malformed-then-accept", malformed: "accept"},
		{name: "malformed-twice-settles", malformed: "again"},
		{name: "blank-then-defer", malformed: "defer"},
		{name: "historical", historical: true},
		{name: "historical-stale-hold", historical: true, stale: true},
		{name: "historical-worker-route-changed", historical: true, unavailable: true},
		{name: "standing-source-and-prior-reference", withSource: true},
		{name: "legacy-review-unsupported-hold-upgrades", historical: true, legacyUpgrade: true},
		{name: "upgraded-review-can-accept-original", historical: true, legacyUpgrade: true, freshDisposition: "accept"},
		{name: "upgraded-review-can-defer-privately", historical: true, legacyUpgrade: true, freshDisposition: "defer"},
		{name: "legacy-review-with-revision-offer-not-reopened", historical: true, legacyUpgrade: true, upgradeControl: "offered"},
		{name: "legacy-review-genuine-deferral-not-reopened", historical: true, legacyUpgrade: true, upgradeControl: "defer"},
	} {
		t.Run(test.name, func(t *testing.T) {
			if test.withSource && runtime.GOOS != "darwin" {
				t.Skip("standing source is enabled only on the verified Darwin sandbox")
			}
			historical := test.historical
			f := newStalledBackboneFixture(t)
			poFence, fencedWorkspace := startBacklogReviewFixturePOFence(t, f)
			var sourceRevision, originalReference string
			const priorInput = "Existing authorized fixture reference, preserved unchanged."
			if test.withSource {
				registerReferenceFixtureStandingSource(t, f)
				if err := f.s.db.QueryRow("SELECT revision FROM standing_backlog_sources WHERE snapshot_id=? AND active=1", f.snapshot).Scan(&sourceRevision); err != nil {
					t.Fatal(err)
				}
				prior := claimStandingDirectionFixtureStep(t, f.s, runtimeapi.BacklogPlanKind)
				completeBacklogStep(t, f.s, prior, runtimeapi.Result{Text: "Wait for the exact authorized fixture input."})

				originalReference = postStalledRevisionTestReference(t, f, priorInput)
			}
			ctx, cancel := context.WithCancel(t.Context())
			done := make(chan error, 1)
			defer func() {
				cancel()
				if err := <-done; err != nil {
					t.Errorf("scheduler: %v", err)
				}
			}()
			const original = "fixture = original with a documented error\n"
			const corrected = "fixture = corrected\n"
			const change = "Correct only the documented fixture serialization."
			revisionAction := runtimeapi.Action{Type: runtimeapi.RequestReceiptRevisionAction, Project: "alpha", Body: change,
				ReceiptRevisionExpectedResult: "Return the corrected fixture text.", ReceiptRevisionObserved: "Fixture serializes the invalid token.",
				ReceiptRevisionRequired: "Fixture serializes the valid token."}
			var plans, workStarts, reviews atomic.Int32
			busyStarted, releaseBusy := make(chan struct{}), make(chan struct{})

			var independentStillOffered atomic.Bool

			go func() {
				done <- f.s.Run(ctx, fastHandoffTestRunner(func(ctx context.Context, req runtimeapi.Request) (runtimeapi.Result, error) {
					if err := runtimeapi.StartThroughGate(ctx, func() error { return nil }); err != nil {
						return runtimeapi.Result{}, err
					}
					runtimeapi.NotifyStart(ctx)
					switch req.Kind {
					case "operator_message":
						if req.AgentID == f.first {
							close(busyStarted)
							select {
							case <-releaseBusy:
							case <-ctx.Done():
								return runtimeapi.Result{}, ctx.Err()
							}
						}
						return runtimeapi.Result{Text: "Separate queue activity completed."}, nil
					case runtimeapi.BacklogPlanKind:
						if plans.Add(1) != 1 {
							if test.unavailable || test.upgradeControl != "" {
								for _, issue := range req.BacklogPlan.Issues {
									if issue.ID == stalledSecondIssue {
										independentStillOffered.Store(true)
									}
								}
							}
							return runtimeapi.Result{Text: "No further distinct work is selected."}, nil
						}
						var originalRefs []string
						if originalReference != "" {
							originalRefs = []string{originalReference}
						}
						return runtimeapi.Result{Actions: []runtimeapi.Action{{
							Type: runtimeapi.BacklogPlanPreparationAction, Project: "alpha", BacklogIssueID: stalledFirstIssue,
							BacklogIssueRevision: "r1", BacklogDisposition: "ready", Recipient: f.first,
							Title: "Prepare one revision fixture", Body: "Return the synthetic fixture for review.", ReferenceIDs: originalRefs,
						}}}, nil
					case "work":
						if req.AgentID != f.first || req.Workspace == fencedWorkspace || req.Workspace == f.fencedWorkspace {
							return runtimeapi.Result{}, fmt.Errorf("rerouted worker or touched an old fence")
						}
						if test.withSource {
							if req.StandingSource == nil || req.StandingSource.Revision != sourceRevision || req.Scratch != "" {
								return runtimeapi.Result{}, fmt.Errorf("standing source revision or isolation changed")
							}
							found := 0
							for _, m := range req.Context {
								for _, ref := range m.Attachments {
									if ref.ID != originalReference {
										continue
									}
									b, err := os.ReadFile(ref.Path)
									if err != nil || string(b) != priorInput {
										return runtimeapi.Result{}, fmt.Errorf("previously authorized input changed: %v", err)
									}
									found++
								}
							}
							if found != 1 {
								return runtimeapi.Result{}, fmt.Errorf("expected exactly one prior reference")
							}
						}
						n := workStarts.Add(1)
						file, contents := "original-fixture.txt", original
						if n == 2 {
							file, contents = "corrected-fixture.txt", corrected
							found := 0
							for _, m := range req.Context {
								for _, ref := range m.Attachments {
									if ref.Name != "original-fixture.txt" {
										continue
									}
									b, err := os.ReadFile(ref.Path)
									if err != nil || string(b) != original || strings.HasPrefix(ref.Path, fencedWorkspace+"/") {
										return runtimeapi.Result{}, fmt.Errorf("revision original not privately staged: %v", err)
									}
									found++
								}
							}
							if found != 1 || !strings.Contains(req.Instructions, change) {
								return runtimeapi.Result{}, fmt.Errorf("revision lacks its exact input or correction")
							}
						}
						if n > 2 && test.repeated != "different" || n > 3 {
							return runtimeapi.Result{}, fmt.Errorf("extra work after receipt revision")
						}
						if test.repeated != "" {
							file, contents = "original-fixture.txt", original
						}
						path := filepath.Join(req.Workspace, file)
						if err := os.WriteFile(path, []byte(contents), 0600); err != nil {
							return runtimeapi.Result{}, err
						}
						return runtimeapi.Result{Text: "Fixture submitted.", Attachments: []runtimeapi.Attachment{{Path: path, Name: file, MediaType: "text/plain"}}}, nil
					case "review":
						if !req.IndependentReviewIsolation || req.Workspace == fencedWorkspace || req.AgentID != f.po {
							return runtimeapi.Result{}, fmt.Errorf("review lost clean PO custody")
						}
						var latest bool
						if err := f.s.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM jobs review
							JOIN stalled_receipt_revisions r ON r.result_receipt_id=review.source_id WHERE review.id=?)`, req.ID).Scan(&latest); err != nil {
							return runtimeapi.Result{}, err
						}
						n := reviews.Add(1)
						if latest {
							if test.repeated != "" {
								if !strings.Contains(req.StalledReceiptHistory, "Original authorized brief") || !strings.Contains(req.StalledReceiptHistory, change) ||
									!strings.Contains(req.StalledReceiptHistory, "digest") || len(req.Context) != 2 {
									return runtimeapi.Result{}, fmt.Errorf("scoped history lost prior correction, proof, or isolated context")
								}
								if test.repeated == "different" {
									if n == 3 {
										return runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "accept_result", Project: "alpha", Recipient: f.first}}}, nil
									}
									action := revisionAction
									action.Body = "Correct the separately documented fixture identifier."
									action.ReceiptRevisionObserved = "north-tray"
									action.ReceiptRevisionRequired = "south-tray"
									action.ReceiptRevisionExpectedResult = "Return the new fixture identifier."
									return runtimeapi.Result{Actions: []runtimeapi.Action{action}}, nil
								}
								return runtimeapi.Result{Actions: []runtimeapi.Action{revisionAction}}, nil
							}
							return runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "accept_result", Project: "alpha", Recipient: f.first}}}, nil
						}
						if req.ReceiptRevision == nil || req.ReceiptRevision.WorkerID != f.first ||
							req.ReceiptRevision.IssueID != stalledFirstIssue || req.ReceiptRevision.ReceiptID == "" {
							return runtimeapi.Result{}, fmt.Errorf("missing original-writer correction offer")
						}
						if test.malformed != "" {
							if !req.StalledReceiptDecision {
								return runtimeapi.Result{}, fmt.Errorf("missing bounded decision marker")
							}
							if n == 1 {
								if test.malformed == "equal" {
									action := revisionAction
									action.ReceiptRevisionRequired = "FIXTURE serializes the invalid token!"
									return runtimeapi.Result{Actions: []runtimeapi.Action{action}}, nil
								}
								if test.malformed == "defer" {
									return runtimeapi.Result{}, nil
								}
								return runtimeapi.Result{Text: "The submitted evidence meets the requested criterion.",
									Actions: []runtimeapi.Action{{Type: runtimeapi.RequestReceiptRevisionAction, Project: "alpha", Body: "???"}}}, nil
							}
							if n != 2 || !strings.Contains(req.StalledReceiptHistory, "previous review returned no actionable change") {
								return runtimeapi.Result{}, fmt.Errorf("expected one scoped same-receipt decision retry")
							}
							switch test.malformed {
							case "accept":
								return runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "accept_result", Project: "alpha", Recipient: f.first}}}, nil
							case "defer":
								return runtimeapi.Result{Text: "The required evidence remains unavailable."}, nil
							default:
								return runtimeapi.Result{Text: "The submitted evidence meets the requested criterion.",
									Actions: []runtimeapi.Action{{Type: runtimeapi.RequestReceiptRevisionAction, Project: "alpha", Body: "For " + stalledFirstIssue}}}, nil
							}
						}
						if historical && n == 1 {
							result := runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "report_progress", Project: "alpha", Recipient: root, Body: "The fixture cannot be accepted because its serialization is invalid."}}}
							payload, err := json.Marshal(result)
							if err != nil {
								return runtimeapi.Result{}, err
							}
							err = f.s.write(func(tx *sql.Tx) error {
								old := req
								old.ReceiptRevision = nil
								request, err := json.Marshal(old)
								if err != nil {
									return err
								}
								if _, err := tx.Exec("UPDATE jobs SET request=?,status='completed',result=?,diagnostic=? WHERE id=?", request, payload, rejectedBacklogFollowup, req.ID); err != nil {
									return err
								}
								if _, err := tx.Exec("UPDATE job_attempt_timing SET returned_at=invoked_at+1,settled_at=invoked_at+2 WHERE job_id=?", req.ID); err != nil {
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
							return result, err
						}
						if test.legacyUpgrade && n == 2 {
							legacy := req
							legacy.StalledReceiptRecovery = ""
							if test.upgradeControl != "offered" {
								legacy.ReceiptRevision = nil
							}
							request, err := json.Marshal(legacy)
							if err != nil {
								return runtimeapi.Result{}, err
							}
							result := runtimeapi.Result{Text: "The fallback identifier changes across reload."}
							if test.upgradeControl != "defer" {
								result.Actions = []runtimeapi.Action{{Type: "hold_task", Project: "alpha", Title: "Defer the fixture child receipt", Body: "Defer pending stable fallback identifier evidence."}}
							}
							payload, err := json.Marshal(result)
							if err != nil {
								return runtimeapi.Result{}, err
							}
							diagnostic := recoveredStalledReviewUnsupportedAction
							if test.upgradeControl == "defer" {
								diagnostic = "the project owner did not accept the recovered backlog receipt"
							}
							err = f.s.write(func(tx *sql.Tx) error {
								if _, err := tx.Exec("UPDATE jobs SET request=?,status='completed',result=?,diagnostic=? WHERE id=?", request, payload, diagnostic, req.ID); err != nil {
									return err
								}
								if _, err := tx.Exec("UPDATE job_attempt_timing SET returned_at=invoked_at+1,settled_at=invoked_at+2 WHERE job_id=?", req.ID); err != nil {
									return err
								}
								if _, err := tx.Exec("UPDATE tasks SET status='blocked' WHERE id=? AND status='review'", req.TaskID); err != nil {
									return err
								}
								if err := workflowNotice(tx, "alpha", "blocked:"+req.ID, diagnostic); err != nil {
									return err
								}
								return f.s.reconcileProjectWakes(tx, "alpha")
							})
							return result, err
						}
						if test.freshDisposition == "accept" {
							return runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "accept_result", Project: "alpha", Recipient: f.first}}}, nil
						}
						if test.freshDisposition == "defer" {
							return runtimeapi.Result{Text: "A verified baseline measurement is still needed."}, nil
						}
						if historical && !strings.HasPrefix(req.Instructions, stalledReceiptRevisionRecovery) {
							return runtimeapi.Result{}, fmt.Errorf("historical retry did not ask for a fresh private decision")
						}
						if !historical {
							source := newID()
							err := f.s.write(func(tx *sql.Tx) error {
								actor, err := getAgent(tx, f.first)
								if err != nil {
									return err
								}
								if err := addMessage(tx, source, operator, actor.ID, "operator", "A separate read-only status check.", "alpha", ""); err != nil {
									return err
								}
								return f.s.enqueue(tx, actor, "alpha", "", source, "operator_message", "Answer the unrelated status check.")
							})
							if err != nil {
								return runtimeapi.Result{}, err
							}
							f.s.signal()
							select {
							case <-busyStarted:
							case <-ctx.Done():
								return runtimeapi.Result{}, ctx.Err()
							}
						}
						revision := revisionAction
						err := f.s.write(func(tx *sql.Tx) error {
							current, err := referenceAuthorizingJob(tx, req.ID)
							if err != nil {
								return err
							}
							for _, attack := range []runtimeapi.Result{
								{Actions: []runtimeapi.Action{revision, {Type: "report"}}},
								{Actions: []runtimeapi.Action{{Type: runtimeapi.RequestReceiptRevisionAction, Project: "other", Body: change}}},
								{Actions: []runtimeapi.Action{{Type: runtimeapi.RequestReceiptRevisionAction, Project: "alpha", Body: change, Recipient: f.second}}},
							} {
								if err := f.s.applyResult(tx, current, attack, nil); !errors.Is(err, errWorkflow) {
									return fmt.Errorf("invalid correction escaped the scope: %v", err)
								}
							}
							return nil
						})
						if err == nil && test.stale {
							err = f.s.write(func(tx *sql.Tx) error {
								_, err := tx.Exec(`INSERT INTO task_holds(job_id,task_id,project_id,po_id,phase,assignment_id,root_source_id,status) SELECT id,task_id,project_id,agent_id,'review',source_id,source_id,'active' FROM jobs WHERE id=?`, req.ID)
								return err
							})
						}
						if err == nil && test.unavailable {
							err = f.s.write(func(tx *sql.Tx) error {
								_, err := tx.Exec("INSERT INTO agent_model_providers(agent_id,provider,port) VALUES(?,'local:changed',4040)", f.first)
								return err
							})
						}
						return runtimeapi.Result{Actions: []runtimeapi.Action{revision}}, err
					default:
						return runtimeapi.Result{Text: "Other recorded work remains untouched."}, nil
					}
				}))
			}()
			if !historical && test.malformed == "" {
				waitProjectPlanCount(t, f.s, 1, `SELECT count(*) FROM stalled_receipt_revisions r
                    JOIN jobs queued ON queued.id=r.work_job_id AND queued.status='pending'
                    JOIN jobs busy ON busy.agent_id=queued.agent_id AND busy.kind='operator_message' AND busy.status IN ('running','submitted')
                    WHERE NOT EXISTS(SELECT 1 FROM job_attempt_timing attempt WHERE attempt.job_id=queued.id)`)
				close(releaseBusy)
			}
			if test.repeated == "different" {
				waitProjectPlanCount(t, f.s, 1, `SELECT count(*) FROM accepted_task_reports a
	  JOIN jobs review ON review.id=a.job_id JOIN stalled_receipt_revisions r ON r.result_receipt_id=review.source_id`)
				waitProjectPlanCount(t, f.s, 2, "SELECT count(*) FROM stalled_receipt_revisions")
				if workStarts.Load() != 3 || reviews.Load() != 3 {
					t.Fatalf("new verified defect did not use normal handoff: worker %d review %d", workStarts.Load(), reviews.Load())
				}
				return
			}
			if test.repeated != "" {
				waitProjectPlanCount(t, f.s, 1, `SELECT count(*) FROM jobs j JOIN tasks t ON t.id=j.task_id
	  WHERE j.kind='review' AND j.status='completed' AND j.diagnostic=? AND t.status='blocked'`, errStalledReceiptCorrectionRepeated.Error())
				waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM stalled_receipt_revisions")
				waitProjectPlanCount(t, f.s, 0, "SELECT count(*) FROM stalled_receipt_disposition_retries")
				if workStarts.Load() != 2 || reviews.Load() != 2 {
					t.Fatalf("repeat started a new turn: worker %d review %d", workStarts.Load(), reviews.Load())
				}
				return
			}
			if test.malformed != "" {
				status := "blocked"
				if test.malformed == "accept" {
					status = "completed"
				}
				waitProjectPlanCount(t, f.s, 1, `SELECT count(*) FROM stalled_receipt_disposition_retries retry
	 JOIN jobs first ON first.id=retry.rejected_review_id AND first.status='completed' AND first.diagnostic=?
	 JOIN jobs fresh ON fresh.id=retry.review_job_id AND fresh.status='completed'
	 JOIN tasks child ON child.id=fresh.task_id AND child.status=?
	 WHERE EXISTS(SELECT 1 FROM accepted_task_reports accepted WHERE accepted.job_id=fresh.id)=(?='accept')`,
					errStalledReceiptCorrectionMissing.Error(), status, test.malformed)
				for range 2 {
					if err := f.s.write(func(tx *sql.Tx) error { return f.s.reconcileProjectWakes(tx, "alpha") }); err != nil {
						t.Fatal(err)
					}
				}
				waitProjectPlanCount(t, f.s, 0, "SELECT count(*) FROM stalled_receipt_revisions")
				if workStarts.Load() != 1 || reviews.Load() != 2 {
					t.Fatalf("work or review repeated: worker %d review %d", workStarts.Load(), reviews.Load())
				}
				return
			}
			if test.freshDisposition != "" {
				waitProjectPlanCount(t, f.s, 1, `SELECT count(*) FROM stalled_receipt_revision_upgrades u
                    JOIN jobs fresh ON fresh.id=u.review_job_id AND fresh.status='completed'
                    JOIN tasks child ON child.id=fresh.task_id
                    WHERE (child.status='completed' AND coalesce(fresh.diagnostic,'')='' AND EXISTS(
                     SELECT 1 FROM accepted_task_reports a JOIN message_attachments linked ON linked.message_id=a.message_id
                     JOIN attachments original ON original.id=linked.attachment_id AND original.message_id=u.original_receipt_id
                     WHERE a.job_id=fresh.id) AND ?='accept')
                    OR (child.status='blocked' AND fresh.diagnostic='the project owner did not accept the recovered backlog receipt'
                     AND NOT EXISTS(SELECT 1 FROM accepted_task_reports a WHERE a.task_id=child.id) AND ?='defer')`,
					test.freshDisposition, test.freshDisposition)
				for range 2 {
					if err := f.s.write(func(tx *sql.Tx) error { return f.s.reconcileProjectWakes(tx, "alpha") }); err != nil {
						t.Fatal(err)
					}
				}
				waitProjectPlanCount(t, f.s, 0, "SELECT count(*) FROM stalled_receipt_revisions")
				if workStarts.Load() != 1 || reviews.Load() != 3 {
					t.Fatal("fresh disposition reran work or continued clarification")
				}
				return
			}
			if test.upgradeControl != "" {
				diagnostic := recoveredStalledReviewUnsupportedAction
				if test.upgradeControl == "defer" {
					diagnostic = "the project owner did not accept the recovered backlog receipt"
				}
				waitProjectPlanCount(t, f.s, 1, `SELECT count(*) FROM backlog_stalled_review_recoveries recovery
                    JOIN jobs j ON j.id=recovery.review_job_id AND j.status='completed' AND j.diagnostic=?
                    JOIN tasks child ON child.id=j.task_id AND child.status='blocked'`, diagnostic)
				// New roster evidence gives the saved planner an ordinary
				// opportunity to reconsider independent work, not the receipt.
				if err := f.s.write(func(tx *sql.Tx) error {
					if _, err := tx.Exec("INSERT INTO agents VALUES(?,'Available independent reviewer','worker','alpha','model','medium')", newID()); err != nil {
						return err
					}
					return f.s.reconcileProjectWakes(tx, "alpha")
				}); err != nil {
					t.Fatal(err)
				}
				f.s.signal()
				waitProjectPlanCount(t, f.s, 2, `SELECT count(*) FROM backlog_stall_preparation_turns t
                    JOIN jobs j ON j.id=t.job_id AND j.status='completed' AND COALESCE(j.diagnostic,'')=''
                    JOIN job_attempt_timing a ON a.job_id=j.id AND a.invoked_at>0 WHERE t.snapshot_id=?`, f.snapshot)
				waitProjectPlanCount(t, f.s, 0, "SELECT count(*) FROM stalled_receipt_revision_upgrades")
				waitProjectPlanCount(t, f.s, 0, "SELECT count(*) FROM stalled_receipt_revisions")
				if workStarts.Load() != 1 || reviews.Load() != 2 || !independentStillOffered.Load() {
					t.Fatal("already offered or genuinely deferred legacy review retried or stalled unrelated work")
				}
				return
			}
			if test.unavailable {
				waitProjectPlanCount(t, f.s, 1, `SELECT count(*) FROM jobs j
                    JOIN backlog_stalled_review_recoveries recovery ON recovery.review_job_id=j.id
                    JOIN tasks child ON child.id=j.task_id AND child.status='blocked'
                    WHERE j.status='completed' AND j.diagnostic=?
                      AND NOT EXISTS(SELECT 1 FROM stalled_receipt_revisions r WHERE r.review_job_id=j.id)
                      AND (SELECT count(*) FROM messages m WHERE m.task_id=j.task_id AND m.sender='service' AND m.recipient=j.agent_id
                        AND m.text LIKE 'The requested correction could not be assigned%')=1`, errStalledRevisionUnavailable.Error())
				waitProjectPlanCount(t, f.s, 2, `SELECT count(*) FROM backlog_stall_preparation_turns t
                    JOIN jobs j ON j.id=t.job_id AND j.status='completed' AND COALESCE(j.diagnostic,'')=''
                    JOIN job_attempt_timing a ON a.job_id=j.id AND a.invoked_at>0 WHERE t.snapshot_id=?`, f.snapshot)
				if workStarts.Load() != 1 || !independentStillOffered.Load() {
					t.Fatal("unavailable original worker started a revision or withheld the independent sibling issue")
				}
				return
			}
			if test.stale {
				waitProjectPlanCount(t, f.s, 1, `SELECT count(*) FROM jobs j
                    JOIN backlog_stalled_review_recoveries recovery ON recovery.review_job_id=j.id
                    JOIN tasks child ON child.id=j.task_id AND child.status='review'
                    JOIN task_holds hold ON hold.job_id=j.id AND hold.status='active'
                    WHERE j.status='completed' AND j.diagnostic=?
                      AND NOT EXISTS(SELECT 1 FROM stalled_receipt_revisions r WHERE r.review_job_id=j.id)`, errStalledReceiptScopeChanged.Error())
				if workStarts.Load() != 1 {
					t.Fatal("stale historical correction started worker")
				}
				return
			}
			waitProjectPlanCount(t, f.s, 1, `SELECT count(*) FROM stalled_receipt_revisions r
				JOIN jobs old ON old.id=r.prior_work_job_id AND old.status='completed'
				JOIN jobs fresh ON fresh.id=r.work_job_id AND fresh.task_id=old.task_id AND fresh.agent_id=old.agent_id AND fresh.status='completed'
				JOIN clean_workspace_jobs old_space ON old_space.job_id=old.id
				JOIN clean_workspace_jobs fresh_space ON fresh_space.job_id=fresh.id AND fresh_space.path<>old_space.path
				JOIN attachments before ON before.message_id=r.prior_receipt_id AND before.name='original-fixture.txt' AND CAST(before.content AS TEXT)=?
				JOIN attachments after ON after.message_id=r.result_receipt_id AND after.name='corrected-fixture.txt' AND CAST(after.content AS TEXT)=?
				JOIN accepted_task_reports accepted ON accepted.task_id=fresh.task_id
				JOIN message_attachments linked ON linked.message_id=accepted.message_id AND linked.attachment_id=after.id`, original, corrected)
			waitProjectPlanCount(t, f.s, 2, `SELECT count(*) FROM backlog_stall_preparation_turns t
                JOIN jobs j ON j.id=t.job_id AND j.status='completed' AND COALESCE(j.diagnostic,'')=''
                JOIN job_attempt_timing a ON a.job_id=j.id AND a.invoked_at>0 WHERE t.snapshot_id=?`, f.snapshot)
			if test.legacyUpgrade {
				waitProjectPlanCount(t, f.s, 1, `SELECT count(*) FROM stalled_receipt_revision_upgrades upgrade
                  JOIN backlog_stalled_review_recoveries recovery ON recovery.review_job_id=upgrade.legacy_review_job_id
                  JOIN stalled_receipt_revisions revision ON revision.review_job_id=upgrade.review_job_id
                    AND revision.prior_receipt_id=upgrade.original_receipt_id
                  JOIN jobs legacy ON legacy.id=upgrade.legacy_review_job_id AND legacy.diagnostic=?
                  JOIN jobs original ON original.id=recovery.failed_job_id AND original.source_id=upgrade.original_receipt_id
                  WHERE NOT EXISTS(SELECT 1 FROM task_holds h WHERE h.task_id=legacy.task_id)`, recoveredStalledReviewUnsupportedAction)
				if reviews.Load() != 4 {
					t.Fatalf("expected original, legacy, upgraded, and corrected receipt reviews, got %d", reviews.Load())
				}
			}
			if workStarts.Load() != 2 {
				t.Fatalf("want exactly two real worker starts, got %d", workStarts.Load())
			}
			waitProjectPlanCount(t, f.s, 2, "SELECT count(*) FROM jobs WHERE id IN (?,?) AND status='uncertain'", poFence, f.fencedWorkerJob)
		})
	}
}

func postStalledRevisionTestReference(t *testing.T, f stalledBackboneFixture, contents string) string {
	t.Helper()
	origin := newID()
	var body bytes.Buffer
	upload := multipart.NewWriter(&body)
	for k, v := range map[string]string{"id": origin, "recipient": f.first, "text": "Supply the fixture’s exact prior reference."} {
		if err := upload.WriteField(k, v); err != nil {
			t.Fatal(err)
		}
	}
	part, err := upload.CreateFormFile("files", "authorized-input.txt")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = part.Write([]byte(contents)); err != nil {
		t.Fatal(err)
	}
	if err = upload.Close(); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/messages/upload", &body)
	req.Header.Set("Content-Type", upload.FormDataContentType())
	w := httptest.NewRecorder()
	f.s.Handler(nil).ServeHTTP(w, req)
	if w.Code != http.StatusCreated {
		t.Fatalf("prior input upload: %d %s", w.Code, w.Body.String())
	}
	dm := claimBacklogStep(t, f.s, "operator_message")
	completeBacklogStep(t, f.s, dm, runtimeapi.Result{Text: "Reference received."})
	var id string
	if err := f.s.db.QueryRow("SELECT id FROM attachments WHERE message_id=?", origin).Scan(&id); err != nil {
		t.Fatal(err)
	}
	form := url.Values{"id": {newID()}, "attachment": {id}}
	req = httptest.NewRequest(http.MethodPost, "/api/tasks/"+f.parent+"/share-operator-reference", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w = httptest.NewRecorder()
	f.s.Handler(nil).ServeHTTP(w, req)
	if w.Code != http.StatusAccepted {
		t.Fatalf("prior input grant: %d %s", w.Code, w.Body.String())
	}
	return id
}
