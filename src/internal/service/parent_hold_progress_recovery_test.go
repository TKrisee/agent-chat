package service

import (
	"agentchat/src/internal/runtimeapi"
	"testing"
)

func TestParentHoldProgressRecovery(t *testing.T) {
	for _, tc := range []struct {
		name                   string
		stop, extra, uncertain bool
		want                   int
	}{{"valid", false, false, false, 202}, {"stopped", true, false, false, 409}, {"extra action", false, true, false, 409}, {"uncertain", false, false, true, 409}} {
		t.Run(tc.name, func(t *testing.T) {
			s, parent, child, _ := parentReportFixture(t)
			defer s.Close()
			installReviewInspector(t, s)
			if !tc.uncertain {
				if _, err := s.db.Exec(`DELETE FROM scope_draft_confirmations WHERE task_id=?`, parent); err != nil {
					t.Fatal(err)
				}
				if _, err := s.db.Exec(`DELETE FROM jobs WHERE task_id=? AND status='uncertain'`, parent); err != nil {
					t.Fatal(err)
				}
			}
			payload := `{"text":"note","actions":[{"type":"hold_task","project":"alpha","title":"Blocked","body":"Need review","recipient":""},{"type":"report_progress","project":"alpha","title":"","body":"Progress","recipient":"root"}],"attachments":[]}`
			if tc.extra {
				payload = `{"text":"","actions":[{"type":"hold_task","project":"alpha","title":"","body":"Blocked","recipient":""},{"type":"report_progress","project":"alpha","title":"","body":"Progress","recipient":"root"},{"type":"stop_project","project":"alpha","title":"","body":"","recipient":""}],"attachments":[]}`
			}
			if _, err := s.db.Exec(`UPDATE jobs SET diagnostic=?,result=? WHERE id=(SELECT id FROM jobs WHERE task_id=? ORDER BY rowid DESC LIMIT 1)`, legacyChildProgressDiagnostic, []byte(payload), parent); err != nil {
				t.Fatal(err)
			}
			if tc.stop {
				if _, err := s.db.Exec(`UPDATE projects SET stopped=1 WHERE id='alpha'`); err != nil {
					t.Fatal(err)
				}
			}
			id := newID()
			if got := postContinuationID(s, parent, "Reassess the existing task.", id); got != tc.want {
				t.Fatalf("status=%d", got)
			}
			if tc.want != 202 {
				return
			}
			if got := postContinuationID(s, parent, "Reassess the existing task.", id); got != 202 {
				t.Fatalf("retry=%d", got)
			}
			follow := followupClaim(t, s)
			if !follow.Request.ParentHoldProgressReview {
				t.Fatal("missing bounded request")
			}
			err := s.complete(follow, runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "hold_task", Project: "alpha", Body: "Still blocked"}, {Type: "report_progress", Project: "alpha", Recipient: root, Body: "Progress"}}}, nil, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			var holds, notes, works int
			_ = s.db.QueryRow(`SELECT count(*) FROM task_holds WHERE task_id=? AND status='active'`, parent).Scan(&holds)
			_ = s.db.QueryRow(`SELECT count(*) FROM po_explicit_progress p JOIN messages m ON m.id=p.message_id WHERE m.task_id=?`, parent).Scan(&notes)
			_ = s.db.QueryRow(`SELECT count(*) FROM jobs WHERE task_id=? AND kind='work'`, child).Scan(&works)
			if holds != 1 || notes != 1 || works != 1 {
				t.Fatalf("holds=%d notes=%d work=%d", holds, notes, works)
			}
		})
	}
}
