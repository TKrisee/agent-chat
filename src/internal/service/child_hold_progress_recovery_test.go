package service

import (
	"agentchat/src/internal/runtimeapi"
	"strings"
	"testing"
)

func TestChildHoldProgressRecovery(t *testing.T) {
	for _, tc := range []struct {
		name, payload, fence string
		want                 int
	}{
		{"eligible", `{"text":"note","actions":[{"type":"hold_task","project":"alpha","title":"","body":"Blocked","recipient":""},{"type":"report_progress","project":"alpha","title":"","body":"Progress","recipient":"root"}],"attachments":[]}`, "", 202},
		{"successful hold", `{"text":"note","actions":[{"type":"hold_task","project":"alpha","title":"","body":"Blocked","recipient":""},{"type":"report_progress","project":"alpha","title":"","body":"Progress","recipient":"root"}],"attachments":[]}`, "", 202},
		{"extra action", `{"text":"","actions":[{"type":"hold_task","project":"alpha","title":"","body":"Blocked","recipient":""},{"type":"report_progress","project":"alpha","title":"","body":"Progress","recipient":"root"},{"type":"stop_project","project":"alpha","title":"","body":"","recipient":""}],"attachments":[]}`, "", 409},
		{"stopped", `{"text":"","actions":[{"type":"hold_task","project":"alpha","title":"","body":"Blocked","recipient":""},{"type":"report_progress","project":"alpha","title":"","body":"Progress","recipient":"root"}],"attachments":[]}`, "stop", 409},
		{"child hold", `{"text":"","actions":[{"type":"hold_task","project":"alpha","title":"","body":"Blocked","recipient":""},{"type":"report_progress","project":"alpha","title":"","body":"Progress","recipient":"root"}],"attachments":[]}`, "hold", 409},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, j, _, _, _ := childReviewFixture(t)
			defer s.Close()
			installReviewInspector(t, s)
			if _, err := s.db.Exec(`UPDATE jobs SET status='completed',diagnostic=?,result=? WHERE id=?`, legacyChildProgressDiagnostic, []byte(tc.payload), j.ID); err != nil {
				t.Fatal(err)
			}
			if _, err := s.db.Exec(`UPDATE tasks SET status='blocked' WHERE id=?`, j.Task); err != nil {
				t.Fatal(err)
			}
			if tc.fence == "stop" {
				if _, err := s.db.Exec(`UPDATE projects SET stopped=1 WHERE id='alpha'`); err != nil {
					t.Fatal(err)
				}
			}
			if tc.fence == "hold" {
				if _, err := s.db.Exec(`INSERT INTO task_holds(job_id,task_id,project_id,po_id,phase,assignment_id,root_source_id,status) VALUES(?,?,?,?,?,?,?,'active')`, j.ID, j.Task, j.Project, j.Agent, "review", j.Source, j.Source); err != nil {
					t.Fatal(err)
				}
			}
			id := newID()
			if got := postContinuationID(s, j.Task, "Review the existing receipt.", id); got != tc.want {
				t.Fatalf("status=%d", got)
			}
			if tc.want != 202 {
				return
			}
			if got := postContinuationID(s, j.Task, "Review the existing receipt.", id); got != 202 {
				t.Fatalf("retry=%d", got)
			}
			follow, err := s.claim(nil)
			if err != nil || follow == nil {
				t.Fatalf("claim %v %v", follow, err)
			}
			if !follow.Request.ChildHoldReview || !strings.Contains(strings.ToLower(follow.Request.Instructions), "do not combine a hold with progress") {
				t.Fatal("missing bounded hold review guidance")
			}
			found := false
			for _, m := range follow.Request.Context {
				if m.ID == j.Source {
					found = true
				}
			}
			if !found {
				t.Fatal("missing pinned receipt")
			}
			actions := []runtimeapi.Action{{Type: "hold_task", Project: "alpha", Body: "Still blocked"}, {Type: "report_progress", Project: "alpha", Body: "Not allowed"}}
			if tc.name == "successful hold" {
				actions = actions[:1]
			}
			if err := s.complete(*follow, runtimeapi.Result{Actions: actions}, nil, nil, nil); err != nil {
				t.Fatal(err)
			}
			var holds int
			wantHolds := 0
			if tc.name == "successful hold" {
				wantHolds = 1
			}
			if err := s.db.QueryRow(`SELECT count(*) FROM task_holds WHERE task_id=? AND status='active'`, j.Task).Scan(&holds); err != nil || holds != wantHolds {
				t.Fatalf("forbidden batch applied: holds=%d err=%v", holds, err)
			}
		})
	}
}

func TestChildHoldProgressRecoveryWithHeldParent(t *testing.T) {
	for _, forbidden := range []bool{false, true} {
		t.Run(map[bool]string{false: "receipt report", true: "reject dispatch"}[forbidden], func(t *testing.T) {
			s, j, parent, worker, _ := childReviewFixture(t)
			defer s.Close()
			installReviewInspector(t, s)
			payload := `{"text":"","actions":[{"type":"hold_task","project":"alpha","title":"","body":"Blocked","recipient":""},{"type":"report_progress","project":"alpha","title":"","body":"Progress","recipient":"root"}],"attachments":[]}`
			if _, err := s.db.Exec(`UPDATE jobs SET status='completed',diagnostic=?,result=? WHERE id=?`, legacyChildProgressDiagnostic, []byte(payload), j.ID); err != nil {
				t.Fatal(err)
			}
			if _, err := s.db.Exec(`UPDATE tasks SET status='blocked' WHERE id IN (?,?)`, parent, j.Task); err != nil {
				t.Fatal(err)
			}
			if _, err := s.db.Exec(`INSERT INTO task_holds(job_id,task_id,project_id,po_id,phase,assignment_id,root_source_id,status) SELECT id,task_id,project_id,agent_id,'assigned',source_id,source_id,'active' FROM jobs WHERE task_id=? AND kind='assignment'`, parent); err != nil {
				t.Fatal(err)
			}
			if got := postContinuation(s, j.Task, "Review the pinned receipt."); got != 202 {
				t.Fatalf("status=%d", got)
			}
			follow := followupClaim(t, s)
			if !follow.Request.ChildReceiptOnly || follow.Request.ChildHoldReview {
				t.Fatal("not receipt-only")
			}
			actions := []runtimeapi.Action{{Type: "accept_result", Project: "alpha", Recipient: worker}, {Type: "report", Project: "alpha", Body: "Reviewed", Recipient: root}}
			if forbidden {
				actions = append(actions, runtimeapi.Action{Type: "queue_work_item", Project: "alpha", Recipient: worker, Title: "New", Body: "New work"})
			}
			if err := s.complete(follow, runtimeapi.Result{Actions: actions}, nil, nil, nil); err != nil {
				t.Fatal(err)
			}
			var status string
			var holds, works int
			if err := s.db.QueryRow(`SELECT status FROM tasks WHERE id=?`, parent).Scan(&status); err != nil {
				t.Fatal(err)
			}
			if err := s.db.QueryRow(`SELECT count(*) FROM task_holds WHERE task_id=? AND status='active'`, parent).Scan(&holds); err != nil {
				t.Fatal(err)
			}
			if err := s.db.QueryRow(`SELECT count(*) FROM jobs WHERE task_id=? AND kind='work'`, j.Task).Scan(&works); err != nil {
				t.Fatal(err)
			}
			if status != "blocked" || holds != 1 || works != 1 {
				t.Fatalf("parent=%s holds=%d works=%d", status, holds, works)
			}
			var child string
			if err := s.db.QueryRow(`SELECT status FROM tasks WHERE id=?`, j.Task).Scan(&child); err != nil {
				t.Fatal(err)
			}
			if (!forbidden && child != "completed") || (forbidden && child == "completed") {
				t.Fatalf("child=%s forbidden=%v", child, forbidden)
			}
		})
	}
}
