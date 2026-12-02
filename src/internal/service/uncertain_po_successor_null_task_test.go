package service

import (
	"database/sql"
	"testing"
)

// A project-level PO job (NULL task) bound to the same persistent workspace is
// not a supported successor: the review route refuses with 409, never 500.
func TestUncertainPOReviewProjectLevelWorkspaceJobRefuses(t *testing.T) {
	for _, projectLevel := range []bool{false, true} {
		t.Run(map[bool]string{false: "single-successor", true: "project-level-job"}[projectLevel], func(t *testing.T) {
			f := newUncertainPOFixture(t, independentPreapplyRoleDiagnostic)
			defer f.s.Close()
			if projectLevel {
				// The fixture's Root evidence handoff wakes a project-level PO
				// evidence job in the PO's persistent workspace.
				if err := f.s.write(func(tx *sql.Tx) error { return f.s.reconcileProjectWakes(tx, "alpha") }); err != nil {
					t.Fatal(err)
				}
				var n int
				if err := f.s.db.QueryRow(`SELECT count(*) FROM jobs j JOIN persistent_workspace_jobs pw ON pw.job_id=j.id WHERE j.kind='po_evidence' AND j.task_id IS NULL AND j.status='pending' AND j.agent_id=?`, f.po).Scan(&n); err != nil || n != 1 {
					t.Fatalf("project-level workspace jobs=%d err=%v", n, err)
				}
			}
			want := 202
			if projectLevel {
				want = 409
			}
			if got := f.review(t, newID()); got != want {
				t.Fatalf("review=%d want %d", got, want)
			}
			var reviews int
			if err := f.s.db.QueryRow(`SELECT count(*) FROM po_uncertain_job_reviews WHERE uncertain_job_id=?`, f.uncertain).Scan(&reviews); err != nil || reviews != map[bool]int{false: 1, true: 0}[projectLevel] {
				t.Fatalf("reviews=%d err=%v", reviews, err)
			}
		})
	}
}
