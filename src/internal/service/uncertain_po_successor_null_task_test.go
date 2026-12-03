package service

import (
	"context"
	"database/sql"
	"testing"

	"agentchat/src/internal/runtimeapi"
)

// A project-level PO job (NULL task) bound to the same persistent workspace is
// not a supported successor: the review route refuses with 409, never 500.
func TestUncertainPOReviewProjectLevelWorkspaceJobRefuses(t *testing.T) {
	for _, scenario := range []struct {
		name      string
		mixed     bool
		reconcile bool
		want      int
	}{
		{"single-successor", false, false, 202},
		{"root-evidence-clean", false, true, 202},
		{"project-level-job", true, true, 409},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			f := newUncertainPOFixture(t, independentPreapplyRoleDiagnostic)
			defer f.s.Close()
			if scenario.mixed {
				addWorkerEvidenceToUncertainFixture(t, f)
			}
			if scenario.reconcile {
				if err := f.s.write(func(tx *sql.Tx) error { return f.s.reconcileProjectWakes(tx, "alpha") }); err != nil {
					t.Fatal(err)
				}
				var persistent, isolated int
				err := f.s.db.QueryRow(`SELECT
					(SELECT count(*) FROM jobs j JOIN persistent_workspace_jobs pw ON pw.job_id=j.id WHERE j.kind='po_evidence' AND j.task_id IS NULL AND j.status='pending' AND j.agent_id=?),
					(SELECT count(*) FROM fenced_po_evidence e JOIN clean_workspace_jobs c ON c.job_id=e.job_id WHERE e.uncertain_job_id=? AND c.path<>e.uncertain_path)`, f.po, f.uncertain).Scan(&persistent, &isolated)
				wantPersistent, wantIsolated := 0, 1
				if scenario.mixed {
					wantPersistent, wantIsolated = 1, 0
				}
				if err != nil || persistent != wantPersistent || isolated != wantIsolated {
					t.Fatalf("project-level workspace jobs=%d isolated=%d err=%v", persistent, isolated, err)
				}
			}
			if scenario.reconcile && !scenario.mixed {
				if got := f.review(t, newID()); got != 409 {
					t.Fatalf("pending independent assessment review=%d want 409", got)
				}
				evidence := claimBacklogStep(t, f.s, "po_evidence")
				runner := fastHandoffTestRunner(func(ctx context.Context, req runtimeapi.Request) (runtimeapi.Result, error) {
					if err := runtimeapi.StartThroughGate(ctx, func() error { return nil }); err != nil {
						return runtimeapi.Result{}, err
					}
					runtimeapi.NotifyStart(ctx)
					return runtimeapi.Result{Text: "Prior effects remain unknown."}, nil
				})
				if err := f.s.runJob(context.Background(), runner, evidence); err != nil {
					t.Fatal(err)
				}
				if _, err := f.s.db.Exec("UPDATE po_evidence_wake_items SET consumed_job_id=NULL WHERE source_id=?", evidence.Source); err != nil {
					t.Fatal(err)
				}
				if got := f.review(t, newID()); got != 409 {
					t.Fatalf("unproven evidence receipt review=%d want 409", got)
				}
				if _, err := f.s.db.Exec("UPDATE po_evidence_wake_items SET consumed_job_id=? WHERE source_id=?", evidence.ID, evidence.Source); err != nil {
					t.Fatal(err)
				}
			}
			if got := f.review(t, newID()); got != scenario.want {
				t.Fatalf("review=%d want %d", got, scenario.want)
			}
			var reviews int
			if err := f.s.db.QueryRow(`SELECT count(*) FROM po_uncertain_job_reviews WHERE uncertain_job_id=?`, f.uncertain).Scan(&reviews); err != nil || reviews != map[bool]int{false: 1, true: 0}[scenario.mixed] {
				t.Fatalf("reviews=%d err=%v", reviews, err)
			}
		})
	}
}

// A completed worker handoff coalesces with the Root handoff but does not
// satisfy the Root-only authority required to move a wake out of its workspace.
func addWorkerEvidenceToUncertainFixture(t *testing.T, f uncertainPOFixture) {
	t.Helper()
	if err := f.s.write(func(tx *sql.Tx) error {
		var worker string
		if err := tx.QueryRow("SELECT id FROM agents WHERE project_id='alpha' AND role='worker'").Scan(&worker); err != nil {
			return err
		}
		source, message, job := newID(), newID(), newID()
		if err := addMessage(tx, source, operator, worker, "operator", "Inspect the fixture.", "", ""); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO jobs(id,agent_id,project_id,source_id,kind,status,request,next_at)
			VALUES (?,?,'alpha',?,'operator_message','completed',?,0)`, job, worker, source, []byte(`{}`)); err != nil {
			return err
		}
		if err := addMessage(tx, message, worker, f.po, "worker", "Another previously shared observation.", "alpha", ""); err != nil {
			return err
		}
		_, err := tx.Exec("INSERT INTO worker_po_handoffs(message_id,source_id,job_id,project_id) VALUES(?,?,?,'alpha')", message, source, job)
		return err
	}); err != nil {
		t.Fatal(err)
	}
}
