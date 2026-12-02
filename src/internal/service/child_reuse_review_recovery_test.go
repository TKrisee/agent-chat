package service

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"agentchat/src/internal/runtimeapi"
)

func TestChildReuseReviewRecoveryUnderParentHold(t *testing.T) {
	for _, variant := range []string{"success", "forbidden", "stop", "child_hold", "parent_uncertain", "extra_action"} {
		t.Run(variant, func(t *testing.T) {
			s, j, parent, worker, other := childReviewFixture(t)
			defer s.Close()
			installReviewInspector(t, s)
			actions := []runtimeapi.Action{{Type: "accept_result", Project: "alpha", Title: "Review", Body: "Accept"}, {Type: "report", Project: "alpha", Title: "Report", Body: "Reviewed"}, {Type: "queue_work_item", Project: "alpha", Title: "World", Body: "Continue", Recipient: other, Category: "routine_checks", ReuseWorkspaceJob: newID()}}
			refs := []runtimeapi.Attachment{{Path: "/old/a", Name: "A", MediaType: "text/html"}, {Path: "/old/b", Name: "B", MediaType: "text/markdown"}, {Path: "/old/c", Name: "C", MediaType: "text/markdown"}}
			// This is an already-settled legacy result. Its attachment
			// declarations are historical input, not a new PO upload.
			legacy, err := json.Marshal(runtimeapi.Result{Actions: actions, Attachments: refs})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := s.db.Exec(`UPDATE jobs SET status='completed',result=?,diagnostic=? WHERE id=?`, legacy, legacyChildReusePlanningDiagnostic, j.ID); err != nil {
				t.Fatal(err)
			}
			if _, err := s.db.Exec(`UPDATE tasks SET status='blocked' WHERE id=?`, j.Task); err != nil {
				t.Fatal(err)
			}
			var diagnostic, status string
			if err := s.db.QueryRow(`SELECT COALESCE(diagnostic,''),status FROM jobs WHERE id=?`, j.ID).Scan(&diagnostic, &status); err != nil {
				t.Fatal(err)
			}
			if diagnostic != legacyChildReusePlanningDiagnostic || status != "completed" {
				t.Fatalf("rejection %q %s", diagnostic, status)
			}
			var attachments, children int
			_ = s.db.QueryRow(`SELECT count(*) FROM attachments WHERE name IN ('A','B','C')`).Scan(&attachments)
			_ = s.db.QueryRow(`SELECT count(*) FROM po_work_items WHERE parent_task_id=?`, parent).Scan(&children)
			if attachments != 0 || children != 1 {
				t.Fatalf("rolled back attachments=%d children=%d", attachments, children)
			}
			if _, err := s.db.Exec(`UPDATE tasks SET status='blocked' WHERE id=?`, parent); err != nil {
				t.Fatal(err)
			}
			// Simulate the already-settled parent control turn that established its hold.
			if _, err := s.db.Exec(`UPDATE jobs SET status='completed' WHERE task_id=? AND status='pending'`, parent); err != nil {
				t.Fatal(err)
			}
			if _, err := s.db.Exec(`INSERT INTO task_holds(job_id,task_id,project_id,po_id,phase,assignment_id,root_source_id,status) SELECT id,task_id,project_id,agent_id,'assigned',source_id,source_id,'active' FROM jobs WHERE task_id=? AND kind='assignment'`, parent); err != nil {
				t.Fatal(err)
			}
			switch variant {
			case "stop":
				_, _ = s.db.Exec(`UPDATE projects SET stopped=1 WHERE id='alpha'`)
			case "parent_uncertain":
				_, _ = s.db.Exec(`UPDATE jobs SET status='uncertain' WHERE task_id=? AND kind='assignment'`, parent)
			case "child_hold":
				_, _ = s.db.Exec(`INSERT INTO task_holds(job_id,task_id,project_id,po_id,phase,assignment_id,root_source_id,status) SELECT id,task_id,project_id,agent_id,'review',source_id,source_id,'active' FROM jobs WHERE id=?`, j.ID)
			case "extra_action":
				_, _ = s.db.Exec(`UPDATE jobs SET result=replace(CAST(result AS TEXT),'queue_work_item','stop_project') WHERE id=?`, j.ID)
			}
			code := postContinuation(s, j.Task, "Review receipt only.")
			if variant == "stop" || variant == "child_hold" || variant == "parent_uncertain" || variant == "extra_action" {
				if code != 409 {
					t.Fatalf("%s code=%d", variant, code)
				}
				return
			}
			if code != 202 {
				t.Fatalf("continue=%d", code)
			}
			follow := followupClaim(t, s)
			if !follow.Request.ChildReceiptOnly || !strings.Contains(follow.Request.Instructions, "exactly accept_result followed by report") {
				t.Fatalf("not restricted: %+v", follow.Request)
			}
			retry := []runtimeapi.Action{{Type: "accept_result", Project: "alpha", Recipient: worker}, {Type: "report", Project: "alpha", Body: "Reviewed", Recipient: root}}
			if variant == "forbidden" {
				retry = append(retry, runtimeapi.Action{Type: "report_progress", Project: "alpha", Body: "extra"})
			}
			if err := s.complete(follow, runtimeapi.Result{Actions: retry}, nil, nil, nil); err != nil {
				t.Fatal(err)
			}
			var child, parentStatus string
			var holds, works int
			_ = s.db.QueryRow(`SELECT status FROM tasks WHERE id=?`, j.Task).Scan(&child)
			_ = s.db.QueryRow(`SELECT status FROM tasks WHERE id=?`, parent).Scan(&parentStatus)
			_ = s.db.QueryRow(`SELECT count(*) FROM task_holds WHERE task_id=? AND status='active'`, parent).Scan(&holds)
			_ = s.db.QueryRow(`SELECT count(*) FROM jobs WHERE task_id=? AND kind='work'`, j.Task).Scan(&works)
			if parentStatus != "blocked" || holds != 1 || works != 1 || ((child == "completed") != (variant == "success")) {
				t.Fatal(fmt.Sprintf("child=%s parent=%s holds=%d works=%d", child, parentStatus, holds, works))
			}
			if variant == "success" {
				var work string
				if err := s.db.QueryRow(`SELECT id FROM jobs WHERE task_id=? AND kind='work'`, j.Task).Scan(&work); err != nil {
					t.Fatal(err)
				}
				ok, err := workspaceSourceProven(s.db, work)
				if err != nil || !ok {
					t.Fatalf("recovered receipt provenance=%v error=%v", ok, err)
				}
			}
		})
	}
}
