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
