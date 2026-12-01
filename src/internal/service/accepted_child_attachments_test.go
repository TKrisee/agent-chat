package service

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"agentchat/src/internal/runtimeapi"
)

func TestAcceptedChildReportSharesExactReceiptAttachments(t *testing.T) {
	for _, mode := range []string{"review_report", "accepted_followup"} {
		t.Run(mode, func(t *testing.T) {
			s := openTest(t, t.TempDir())
			defer s.Close()
			follow := make(chan struct{}, 1)
			runner := fastHandoffTestRunner(func(ctx context.Context, req runtimeapi.Request) (runtimeapi.Result, error) {
				switch req.Kind {
				case "operator_message":
					return runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "create_project", Project: "deliverables", Title: "Project", Body: "Deliver fixture."}, {Type: "set_project_goal", Project: "deliverables", Body: "Deliver fixture."}}}, nil
				case "assignment":
					return runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "create_worker", Title: "Worker"}, {Type: "queue_work_item", PlanKey: "work", Recipient: "Worker", Title: "Produce artifact", Body: "Produce evidence."}}}, nil
				case "work":
					if err := runtimeapi.StartThroughGate(ctx, func() error { return nil }); err != nil {
						return runtimeapi.Result{}, err
					}
					runtimeapi.NotifyStart(ctx)
					if _, err := s.db.Exec(`INSERT INTO tasks(id,project_id,title,status,owner_id) VALUES('private-task',?,'Private','queued',?)`, req.ProjectID, req.AgentID); err != nil {
						return runtimeapi.Result{}, err
					}
					if _, err := s.db.Exec(`INSERT INTO messages(id,sender,recipient,role,text,at,task_id,project_id) VALUES('private-message',?,?,'worker','private',1,'private-task',?)`, req.AgentID, req.AgentID, req.ProjectID); err != nil {
						return runtimeapi.Result{}, err
					}
					if _, err := s.db.Exec(`INSERT INTO attachments(id,message_id,name,media_type,content) VALUES('private-attachment','private-message','private.txt','text/plain',X'31')`); err != nil {
						return runtimeapi.Result{}, err
					}
					p := filepath.Join(req.Workspace, "deliverable.txt")
					if err := os.WriteFile(p, []byte("artifact"), 0600); err != nil {
						return runtimeapi.Result{}, err
					}
					return runtimeapi.Result{Text: "Artifact produced.", Attachments: []runtimeapi.Attachment{{Path: p, Name: "deliverable.txt", MediaType: "text/plain"}}}, nil
				case "review":
					actions := []runtimeapi.Action{{Type: "accept_result"}}
					if mode == "review_report" {
						actions = append(actions, runtimeapi.Action{Type: "report", Body: "Accepted."})
					}
					return runtimeapi.Result{Actions: actions}, nil
				case "po_followup":
					if mode == "accepted_followup" {
						follow <- struct{}{}
						return runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "report", Body: "Accepted."}}}, nil
					}
					return runtimeapi.Result{Text: "No extra work."}, nil
				default:
					return runtimeapi.Result{}, fmt.Errorf("unexpected kind %s", req.Kind)
				}
			})
			stop := runTest(t, s, runner)
			defer stop()
			sendProjectPlanRequest(t, s, "Create project and deliver artifact.")
			if mode == "accepted_followup" {
				select {
				case <-follow:
				case <-time.After(12 * time.Second):
					t.Fatal("accepted followup did not start")
				}
			}
			waitProjectPlanCount(t, s, 1, `SELECT count(*) FROM accepted_task_reports r JOIN tasks t ON t.id=r.task_id JOIN message_attachments link ON link.message_id=r.message_id JOIN attachments a ON a.id=link.attachment_id JOIN messages m ON m.id=a.message_id WHERE t.title='Produce artifact' AND m.role='worker' AND m.task_id=t.id AND a.name='deliverable.txt'`)
			waitProjectPlanCount(t, s, 0, `SELECT count(*) FROM accepted_task_reports r JOIN message_attachments x ON x.message_id=r.message_id JOIN attachments a ON a.id=x.attachment_id JOIN messages m ON m.id=a.message_id WHERE x.attachment_id='private-attachment'`)
		})
	}
}
