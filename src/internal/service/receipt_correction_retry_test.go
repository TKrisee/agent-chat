package service

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"testing"

	"agentchat/src/internal/runtimeapi"
)

func receiptRetryFixture(t *testing.T) (*Service, job, *job, string) {
	t.Helper()
	s, original, parent, worker, other := childReviewFixture(t)
	t.Cleanup(func() { _ = s.Close() })
	if err := s.write(func(tx *sql.Tx) error {
		rootJob, origin := newID(), newID()
		if err := addMessage(tx, origin, operator, root, "operator", "Delegate the scoped work", "", ""); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO jobs(id,agent_id,source_id,kind,status,request,next_at) VALUES(?,'root',?,'operator_message','completed','{}',0)`, rootJob, origin); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO task_origins(task_id,message_id) VALUES(?,?)`, parent, origin); err != nil {
			return err
		}
		var assignmentID, assignmentSource string
		if err := tx.QueryRow(`SELECT id,source_id FROM jobs WHERE task_id=? AND kind='assignment'`, parent).Scan(&assignmentID, &assignmentSource); err != nil {
			return err
		}
		request, err := json.Marshal(runtimeapi.Request{ID: assignmentID, ProjectID: original.Project, TaskID: parent, AgentID: original.Agent, Kind: "assignment", Role: "po"})
		if err != nil {
			return err
		}
		if _, err := tx.Exec(`UPDATE jobs SET request=? WHERE id=?`, request, assignmentID); err != nil {
			return err
		}
		return recordDirectRootAssignment(tx, job{ID: rootJob, Source: origin}, original.Project, parent, original.Agent, assignmentSource)
	}); err != nil {
		t.Fatal(err)
	}
	result := runtimeapi.Result{Actions: []runtimeapi.Action{
		{Type: "accept_result", Recipient: worker},
		{Type: "queue_work_item", Title: "Next", Body: "Work", Recipient: other},
	}}
	if err := s.complete(original, result, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	first, err := s.claim(nil)
	if err != nil || first == nil || !first.Request.ChildReceiptOnly {
		t.Fatalf("first receipt correction=%+v error=%v", first, err)
	}
	return s, original, first, worker
}

func TestIncompleteReceiptCorrectionUsesExactSecondAttempt(t *testing.T) {
	for _, outcome := range []string{"accepted-after-text", "two-incomplete", "stale-authority"} {
		t.Run(outcome, func(t *testing.T) {
			s, original, first, worker := receiptRetryFixture(t)
			firstOutput := runtimeapi.Result{Text: "Unstructured receipt discussion."}
			if outcome == "two-incomplete" {
				firstOutput.Actions = []runtimeapi.Action{{Type: "accept_result", Recipient: worker}}
			}
			if err := s.complete(*first, firstOutput, nil, nil, nil); err != nil {
				t.Fatal(err)
			}
			if err := s.complete(*first, firstOutput, nil, nil, nil); err != nil {
				t.Fatal(err)
			}
			var oldDiagnostic string
			if err := s.db.QueryRow(`SELECT diagnostic FROM jobs WHERE id=? AND status='completed'`, first.ID).Scan(&oldDiagnostic); err != nil || oldDiagnostic != incompleteReceiptDiagnostic {
				t.Fatalf("first diagnostic=%q error=%v", oldDiagnostic, err)
			}
			second, err := s.claim(nil)
			if err != nil || second == nil || !second.Request.ChildReceiptOnly || second.ID == first.ID {
				t.Fatalf("second receipt correction=%+v error=%v", second, err)
			}
			if err := s.write(func(tx *sql.Tx) error {
				f, err := readPOFollowup(tx, first.Source)
				if err != nil {
					return err
				}
				g, err := readPOFollowup(tx, second.Source)
				if err != nil {
					return err
				}
				f.ordinal++
				if g != f || g.ordinal != 2 || g.trigger != original.ID || g.review != original.Source {
					t.Fatalf("lost exact receipt lineage: first=%+v second=%+v", f, g)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			wantState, wantReport := "completed", 1
			secondOutput := runtimeapi.Result{Actions: []runtimeapi.Action{
				{Type: "accept_result", Recipient: worker},
				{Type: "report", Recipient: root, Body: "Verified the existing receipt."},
			}}
			if outcome == "two-incomplete" {
				secondOutput = runtimeapi.Result{Text: "Still discussion only."}
				wantState, wantReport = "blocked", 0
			}
			if outcome == "stale-authority" {
				if _, err := s.db.Exec(`UPDATE direct_root_assignments SET goal_revision=? WHERE project_id=?`, newID(), original.Project); err != nil {
					t.Fatal(err)
				}
				started := false
				err := s.startGate(context.Background(), *second, func() error { started = true; return nil })
				if !errors.Is(err, runtimeapi.ErrStartWithheld) || started {
					t.Fatalf("stale receipt launch started=%v error=%v", started, err)
				}
				wantState, wantReport = "review", 0
			}
			if err := s.complete(*second, secondOutput, nil, nil, nil); err != nil {
				t.Fatal(err)
			}
			var state string
			var work, followups, reports int
			if err := s.db.QueryRow(`SELECT t.status,
				(SELECT count(*) FROM jobs w WHERE w.task_id=t.id AND w.kind='work'),
				(SELECT count(*) FROM po_followups f WHERE f.trigger_id=?),
				(SELECT count(*) FROM messages m WHERE m.task_id=t.id AND m.sender=? AND m.recipient=m.sender AND m.text='Verified the existing receipt.')
				FROM tasks t WHERE t.id=?`, original.ID, original.Agent, original.Task).Scan(&state, &work, &followups, &reports); err != nil {
				t.Fatal(err)
			}
			if state != wantState || work != 1 || followups != 2 || reports != wantReport {
				t.Fatalf("state=%s work=%d followups=%d reports=%d", state, work, followups, reports)
			}
			var originalWork string
			if err := s.db.QueryRow(`SELECT id FROM jobs WHERE task_id=? AND kind='work'`, original.Task).Scan(&originalWork); err != nil {
				t.Fatal(err)
			}
			proven, err := workspaceSourceProven(s.db, originalWork)
			if err != nil || proven != (outcome == "accepted-after-text") {
				t.Fatalf("workspace reuse authorizes only a completed correction: proven=%v error=%v", proven, err)
			}
		})
	}
}

func TestHistoricalIncompleteReceiptSchedulesOneIsolatedRetry(t *testing.T) {
	for _, stale := range []bool{false, true} {
		name := "current"
		if stale {
			name = "stale-goal"
		}
		t.Run(name, func(t *testing.T) {
			s, original, first, worker := receiptRetryFixture(t)
			var parent, oldWriter string
			if err := s.write(func(tx *sql.Tx) error {
				if err := tx.QueryRow(`SELECT parent_task_id FROM po_work_items WHERE child_task_id=?`, original.Task).Scan(&parent); err != nil {
					return err
				}
				child, receipt := newID(), newID()
				if _, err := tx.Exec(`INSERT INTO tasks VALUES(?,?,'Uncertain sibling','review',?)`, child, original.Project, original.Agent); err != nil {
					return err
				}
				if _, err := tx.Exec(`INSERT INTO po_work_items VALUES(?,?)`, parent, child); err != nil {
					return err
				}
				if err := addMessage(tx, receipt, worker, original.Agent, "worker", "Uncertain review receipt", original.Project, child); err != nil {
					return err
				}
				po, err := getAgent(tx, original.Agent)
				if err != nil {
					return err
				}
				if err := safeEnqueueReview(s, tx, po, child, receipt); err != nil {
					return err
				}
				if err := tx.QueryRow(`UPDATE jobs SET status='uncertain' WHERE task_id=? RETURNING id`, child).Scan(&oldWriter); err != nil {
					return err
				}
				if _, err := tx.Exec(`UPDATE jobs SET status='pending' WHERE id=?`, first.ID); err != nil {
					return err
				}
				if _, err := tx.Exec(`DELETE FROM job_attempt_timing WHERE job_id=?`, first.ID); err != nil {
					return err
				}
				if err := s.rehomeIndependentReviews(tx, original.Project); err != nil {
					return err
				}
				payload, err := json.Marshal(runtimeapi.Result{Text: "An unstructured receipt discussion."})
				if err != nil {
					return err
				}
				if _, err := tx.Exec(`UPDATE jobs SET status='completed',result=?,diagnostic=? WHERE id=?`, payload, incompleteReceiptDiagnostic, first.ID); err != nil {
					return err
				}
				if _, err := tx.Exec(`UPDATE tasks SET status='blocked' WHERE id=?`, original.Task); err != nil {
					return err
				}
				if stale {
					_, err = tx.Exec(`UPDATE direct_root_assignments SET goal_revision=? WHERE task_id=?`, newID(), parent)
				}
				return err
			}); err != nil {
				t.Fatal(err)
			}
			for range 2 {
				if err := s.reconcileFencedParentOutcomes(); err != nil {
					t.Fatal(err)
				}
			}
			var retries, isolated, uncertain int
			var state, diagnostic string
			if err := s.db.QueryRow(`SELECT t.status,first.diagnostic,
				(SELECT count(*) FROM po_followups WHERE trigger_id=? AND ordinal=2),
				(SELECT count(*) FROM independent_review_workspaces WHERE child_task_id=t.id AND uncertain_job_id=?),
				(SELECT count(*) FROM jobs WHERE id=? AND status='uncertain')
				FROM tasks t JOIN jobs first ON first.id=? WHERE t.id=?`, original.ID, oldWriter, oldWriter, first.ID, original.Task).
				Scan(&state, &diagnostic, &retries, &isolated, &uncertain); err != nil {
				t.Fatal(err)
			}
			wantState, wantRetries, wantIsolated := "review", 1, 2
			if stale {
				wantState, wantRetries, wantIsolated = "blocked", 0, 1
			}
			if state != wantState || diagnostic != incompleteReceiptDiagnostic || retries != wantRetries || isolated != wantIsolated || uncertain != 1 {
				t.Fatalf("state=%s diagnostic=%q retries=%d isolated=%d uncertain=%d", state, diagnostic, retries, isolated, uncertain)
			}
		})
	}
}

func TestReceiptRetryWaitsForPendingParentApproval(t *testing.T) {
	s, original, first, _ := receiptRetryFixture(t)
	if err := s.complete(*first, runtimeapi.Result{Text: "No structured receipt decision."}, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	approval := newID()
	if _, err := s.db.Exec(`INSERT INTO approvals(id,project_id,task_id,requested_by,title,body,status)
		SELECT ?,?,parent_task_id,?,'Parent decision','Wait for the decision.','pending' FROM po_work_items WHERE child_task_id=?`,
		approval, original.Project, original.Agent, original.Task); err != nil {
		t.Fatal(err)
	}
	if claim, err := s.claim(nil); err != nil || claim != nil {
		t.Fatalf("pending approval permitted claim: job=%+v error=%v", claim, err)
	}
	var pending int
	if err := s.db.QueryRow(`SELECT count(*) FROM jobs j JOIN po_followups f ON f.source_id=j.source_id
		WHERE f.trigger_id=? AND f.ordinal=2 AND j.status='pending' AND COALESCE(j.diagnostic,'')=''`, original.ID).Scan(&pending); err != nil || pending != 1 {
		t.Fatalf("receipt retry did not remain pending without a permanent fence: count=%d error=%v", pending, err)
	}
	if _, err := s.db.Exec(`UPDATE approvals SET status='approved' WHERE id=?`, approval); err != nil {
		t.Fatal(err)
	}
	if claim, err := s.claim(nil); err != nil || claim == nil || !claim.Request.ChildReceiptOnly || claim.Task != original.Task || claim.ID == first.ID {
		t.Fatalf("resolved approval did not release the exact correction: job=%+v error=%v", claim, err)
	}
}
