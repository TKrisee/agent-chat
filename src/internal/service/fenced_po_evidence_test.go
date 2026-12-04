package service

import (
	"context"
	"database/sql"
	"strings"
	"testing"

	"agentchat/src/internal/runtimeapi"
)

func TestFencedPOEvidenceRehomesExistingExactWake(t *testing.T) {
	for _, altered := range []string{"none", "foreign", "stopped", "changed after claim"} {
		t.Run(altered, func(t *testing.T) {
			ctx := context.Background()
			s, task, po, _ := continuationFixture(t)
			defer s.Close()
			origin := newID()
			if _, err := s.userMessage(ctx, origin, root, "", "Private operator request", "", nil); err != nil {
				t.Fatal(err)
			}
			rootJob := claimBacklogStep(t, s, "operator_message")
			completeBacklogStep(t, s, rootJob, runtimeapi.Result{Actions: []runtimeapi.Action{{
				Type: "handoff_evidence", Project: "alpha", Body: "Precisely scoped Root evidence.",
			}}})
			var wake, prior, old string
			if err := s.write(func(tx *sql.Tx) error {
				if err := tx.QueryRow("SELECT j.id,p.path FROM jobs j JOIN persistent_workspace_jobs p ON p.job_id=j.id WHERE j.kind='po_evidence'").Scan(&wake, &prior); err != nil {
					return err
				}
				if err := tx.QueryRow("SELECT id FROM jobs WHERE task_id=? AND kind='assignment'", task).Scan(&old); err != nil {
					return err
				}
				a, err := getAgent(tx, po)
				if err != nil {
					return err
				}
				if _, _, err = s.bindPersistentWorkspace(tx, a, "alpha", old); err != nil {
					return err
				}
				if _, err = tx.Exec("UPDATE jobs SET status='uncertain',diagnostic='prior effects unknown' WHERE id=?", old); err != nil {
					return err
				}
				if altered == "foreign" {
					_, err = tx.Exec("UPDATE messages SET room_id='dm:foreign:root' WHERE id=(SELECT message_id FROM root_evidence_handoffs WHERE source_id=?)", origin)
				} else if altered == "stopped" {
					_, err = tx.Exec("UPDATE projects SET stopped=1 WHERE id='alpha'")
				}
				return err
			}); err != nil {
				t.Fatal(err)
			}
			if j, err := s.claim(nil); err != nil || j != nil {
				t.Fatalf("legacy fence claim=%+v %v", j, err)
			}
			for range 2 {
				if err := s.reconcileFencedParentOutcomes(); err != nil {
					t.Fatal(err)
				}
			}
			if altered == "foreign" || altered == "stopped" {
				if j, err := s.claim(nil); err != nil || j != nil {
					t.Fatalf("stale claim=%+v %v", j, err)
				}
				return
			}
			e := claimBacklogStep(t, s, "po_evidence")
			if e.ID != wake || !e.Request.FencedPOEvidence || e.Request.Workspace == prior ||
				len(e.Request.Context) != 1 || !strings.Contains(e.Request.Context[0].Text, "Precisely scoped Root evidence.") {
				t.Fatalf("wrong pinned evidence wake: %+v", e)
			}
			if altered == "changed after claim" {
				if _, err := s.db.Exec("UPDATE messages SET text='replaced' WHERE id=(SELECT message_id FROM root_evidence_handoffs WHERE source_id=?)", origin); err != nil {
					t.Fatal(err)
				}
			}
			started := false
			run := fastHandoffTestRunner(func(ctx context.Context, req runtimeapi.Request) (runtimeapi.Result, error) {
				if err := runtimeapi.StartThroughGate(ctx, func() error { started = true; return nil }); err != nil {
					return runtimeapi.Result{}, err
				}
				runtimeapi.NotifyStart(ctx)
				return runtimeapi.Result{Text: "Stored exact evidence assessment."}, nil
			})
			if err := s.runJob(ctx, run, e); err != nil {
				t.Fatal(err)
			}
			if started != (altered == "none") {
				var state, diagnostic string
				_ = s.db.QueryRow("SELECT status,COALESCE(diagnostic,'') FROM jobs WHERE id=?", wake).Scan(&state, &diagnostic)
				t.Fatalf("start=%v state=%s diagnostic=%s", started, state, diagnostic)
			}
			var count int
			if err := s.db.QueryRow(`SELECT count(*) FROM po_evidence_assessments a
				JOIN messages m ON m.id=a.message_id JOIN po_evidence_wake_items i ON i.consumed_job_id=a.job_id
				WHERE a.job_id=? AND m.sender=? AND m.recipient=? AND m.text='Stored exact evidence assessment.'`, wake, po, po).Scan(&count); err != nil {
				t.Fatal(err)
			}
			if (count == 1) != started {
				t.Fatalf("assessment=%d start=%v", count, started)
			}
			var previous string
			if err := s.db.QueryRow(`SELECT p.path FROM persistent_workspace_jobs p JOIN jobs j ON j.id=p.job_id
				WHERE j.id=? AND j.status='uncertain' AND j.diagnostic='prior effects unknown'`, old).Scan(&previous); err != nil || previous != prior {
				t.Fatalf("old fence=%q %v", previous, err)
			}
			if j, err := s.claim(nil); err != nil || j != nil {
				t.Fatalf("duplicate wake=%+v %v", j, err)
			}
		})
	}
}

func TestFencedWorkerEvidenceLeavesCheckoutOperationsHeld(t *testing.T) {
	for _, mode := range []string{"new handoff", "pending before fix", "new fence after enqueue", "foreign source", "already attempted", "changed provider before rehome", "changed provider after claim"} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			s, task, po, worker := continuationFixture(t)
			defer s.Close()
			var old, prior string
			fence := func() {
				t.Helper()
				if err := s.write(func(tx *sql.Tx) error {
					if err := tx.QueryRow("SELECT id FROM jobs WHERE task_id=? AND kind='assignment'", task).Scan(&old); err != nil {
						return err
					}
					a, err := getAgent(tx, po)
					if err != nil {
						return err
					}
					prior, _, err = s.bindPersistentWorkspace(tx, a, "alpha", old)
					if err != nil {
						return err
					}
					status := "uncertain"
					if mode == "new fence after enqueue" {
						status = "submitted"
					}
					if _, err = tx.Exec("UPDATE jobs SET status=?,diagnostic='prior effects unknown' WHERE id=?", status, old); err != nil {
						return err
					}
					source := newID()
					if err := addMessage(tx, source, "service", po, "system", "Continue existing checkout operations.", "alpha", task); err != nil {
						return err
					}
					if _, err := tx.Exec(`INSERT INTO po_followups(source_id,trigger_id,ordinal,phase,assignment_id)
						SELECT ?, id, 1, 'assigned', source_id FROM jobs WHERE id=?`, source, old); err != nil {
						return err
					}
					return s.enqueue(tx, a, "alpha", task, source, "po_followup", "Continue existing checkout operations.")
				}); err != nil {
					t.Fatal(err)
				}
			}
			if mode == "new handoff" {
				fence()
			}
			source := newID()
			if _, err := s.userMessage(ctx, source, worker, "", "Private operator request", "", nil); err != nil {
				t.Fatal(err)
			}
			wj := claimBacklogStep(t, s, "operator_message")
			completeBacklogStep(t, s, wj, runtimeapi.Result{Text: "Shared.", Actions: []runtimeapi.Action{{
				Type: "share_with_po", Body: "Exact technical observation.",
			}}})
			var wake string
			if err := s.db.QueryRow("SELECT id FROM jobs WHERE kind='po_evidence'").Scan(&wake); err != nil {
				var diagnostic string
				_ = s.db.QueryRow("SELECT COALESCE(diagnostic,'') FROM jobs WHERE id=?", wj.ID).Scan(&diagnostic)
				t.Fatalf("no wake: %v, worker result diagnostic %q", err, diagnostic)
			}
			if mode != "new handoff" {
				fence()
			}
			switch mode {
			case "new fence after enqueue":
				if err := s.disposition(old, "uncertain", "prior effects unknown", 0); err != nil {
					t.Fatal(err)
				}
				var marked bool
				if err := s.db.QueryRow("SELECT EXISTS(SELECT 1 FROM fenced_po_evidence WHERE job_id=?)", wake).Scan(&marked); err != nil || !marked {
					t.Fatalf("new fence left report-only evidence in the held workspace: marked=%v err=%v", marked, err)
				}
			case "changed provider before rehome":
				setFencedEvidenceLocalProvider(t, s, po)
			case "foreign source":
				if _, err := s.db.Exec("UPDATE messages SET room_id='dm:foreign:operator' WHERE id=?", source); err != nil {
					t.Fatal(err)
				}
			case "already attempted":
				if _, err := s.db.Exec("INSERT INTO job_attempt_timing(job_id,ordinal,claimed_at) VALUES(?,1,?)", wake, now()); err != nil {
					t.Fatal(err)
				}
			}
			for range 2 {
				if err := s.reconcileFencedParentOutcomes(); err != nil {
					t.Fatal(err)
				}
			}
			if mode == "changed provider before rehome" {
				var marked bool
				if err := s.db.QueryRow("SELECT EXISTS(SELECT 1 FROM fenced_po_evidence WHERE job_id=?)", wake).Scan(&marked); err != nil || marked {
					t.Fatalf("changed provider moved old evidence: marked=%v err=%v", marked, err)
				}
			}
			if mode == "foreign source" || mode == "already attempted" || mode == "changed provider before rehome" {
				if j, err := s.claim(nil); err != nil || j != nil {
					t.Fatalf("unproven custody claim=%+v %v", j, err)
				}
				return
			}
			e := claimBacklogStep(t, s, "po_evidence")
			if e.ID != wake || !e.Request.FencedPOEvidence || e.Request.Workspace == prior ||
				len(e.Request.Context) != 1 || !strings.Contains(e.Request.Context[0].Text, "Exact technical observation.") {
				t.Fatalf("incorrect isolated assessment: %+v", e)
			}
			if mode == "changed provider after claim" {
				setFencedEvidenceLocalProvider(t, s, po)
			}
			started := 0
			run := fastHandoffTestRunner(func(ctx context.Context, req runtimeapi.Request) (runtimeapi.Result, error) {
				if err := runtimeapi.StartThroughGate(ctx, func() error { started++; return nil }); err != nil {
					return runtimeapi.Result{}, err
				}
				runtimeapi.NotifyStart(ctx)
				return runtimeapi.Result{Text: "Assessed exact observation privately."}, nil
			})
			wantStarts := 1
			if mode == "changed provider after claim" {
				wantStarts = 0
			}
			if err := s.runJob(ctx, run, e); err != nil || started != wantStarts {
				t.Fatalf("start=%d err=%v", started, err)
			}
			var assessments, held, jobs, lingering int
			if err := s.db.QueryRow(`SELECT
			 (SELECT count(*) FROM po_evidence_wake_items WHERE consumed_job_id=?),
			 (SELECT count(*) FROM jobs j JOIN persistent_workspace_jobs p ON p.job_id=j.id WHERE p.path=? AND (j.id=? AND j.status='uncertain' OR j.kind='po_followup' AND j.status='pending')),
			 (SELECT count(*) FROM jobs WHERE kind IN ('po_evidence','work')),
			 (SELECT count(*) FROM persistent_workspace_jobs WHERE job_id=?)`, wake, prior, old, wake).Scan(&assessments, &held, &jobs, &lingering); err != nil {
				t.Fatal(err)
			}
			if assessments != wantStarts || held != 2 || jobs != 1 || lingering != 0 {
				t.Fatalf("assessments=%d held=%d jobs=%d lingering=%d", assessments, held, jobs, lingering)
			}
			if j, err := s.claim(nil); err != nil || j != nil {
				t.Fatalf("duplicate evidence or fenced work: %+v %v", j, err)
			}
		})
	}
}

func setFencedEvidenceLocalProvider(t *testing.T, s *Service, po string) {
	t.Helper()
	if _, err := s.db.Exec("INSERT INTO local_model_providers(id,name,enabled,port) VALUES('local:evidence','Evidence provider',1,7331)"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec("INSERT INTO agent_model_providers(agent_id,provider,port) VALUES(?,'local:evidence',7331)", po); err != nil {
		t.Fatal(err)
	}
}
