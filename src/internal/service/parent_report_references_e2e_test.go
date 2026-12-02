package service

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"agentchat/src/internal/runtimeapi"
)

func TestParentReportForwardsAcceptedChildArtifactsWithoutWorkerReplay(t *testing.T) {
	for _, foreign := range []bool{false, true} {
		t.Run(fmt.Sprintf("foreign=%t", foreign), func(t *testing.T) {
			f := newFastHandoffE2E(t)
			const reviewedBody = "Accepted the exact generated evidence from the original worker run."
			names := []string{"comparison.txt", "submission-receipt.txt", "candidate.txt", "texture-details.txt"}
			foreignID := newID()
			if foreign {
				if err := f.s.write(func(tx *sql.Tx) error {
					message := newID()
					if err := addMessage(tx, message, operator, root, "operator", "Unrelated private file", "", ""); err != nil {
						return err
					}
					_, err := tx.Exec(`INSERT INTO attachments(id,message_id,name,media_type,content) VALUES(?,?,'private.txt','text/plain',?)`,
						foreignID, message, []byte("private"))
					return err
				}); err != nil {
					t.Fatal(err)
				}
			}
			var workerStarts atomic.Int32
			attachmentInputs := func(req runtimeapi.Request) []runtimeapi.Attachment {
				var inputs []runtimeapi.Attachment
				for _, message := range req.Context {
					for _, ref := range message.Attachments {
						if ref.ID == foreignID {
							t.Error("unrelated operator attachment entered project context")
						}
						inputs = append(inputs, runtimeapi.Attachment{Path: ref.Path, Name: ref.Name, MediaType: ref.MediaType})
					}
				}
				return inputs
			}
			runner := fastHandoffTestRunner(func(ctx context.Context, req runtimeapi.Request) (runtimeapi.Result, error) {
				switch req.Kind {
				case "operator_message":
					return runtimeapi.Result{Actions: []runtimeapi.Action{
						{Type: "fast_delegate", Project: "alpha", Task: f.task, Body: "Complete the authorized fixture and report its evidence."},
					}}, nil
				case "po_continue":
					return runtimeapi.Result{Actions: []runtimeapi.Action{
						{Type: "queue_work_item", Project: "alpha", Recipient: f.worker, Title: "Generate fixture evidence", Body: "Produce the four isolated fixture artifacts once."},
					}}, nil
				case "work":
					if err := runtimeapi.StartThroughGate(ctx, func() error {
						workerStarts.Add(1)
						return nil
					}); err != nil {
						return runtimeapi.Result{}, err
					}
					runtimeapi.NotifyStart(ctx)
					var outputs []runtimeapi.Attachment
					for _, name := range names {
						path := filepath.Join(req.Workspace, name)
						if err := os.WriteFile(path, []byte("Original isolated evidence: "+name), 0600); err != nil {
							return runtimeapi.Result{}, err
						}
						outputs = append(outputs, runtimeapi.Attachment{Path: path, Name: name, MediaType: "text/plain"})
					}
					return runtimeapi.Result{Text: "Completed the exact isolated job once.", Attachments: outputs}, nil
				case "review":
					refs := attachmentInputs(req)
					if len(refs) != len(names) {
						t.Errorf("worker review received %d attachments", len(refs))
					}
					return runtimeapi.Result{
						Actions:     []runtimeapi.Action{{Type: "accept_result", Recipient: f.worker}, {Type: "report", Body: reviewedBody}},
						Attachments: refs,
					}, nil
				case "po_followup":
					outcome := false
					for _, message := range req.Context {
						if strings.Contains(message.Text, reviewedBody) {
							outcome = true
						}
					}
					if !outcome {
						return runtimeapi.Result{Text: "Waiting for the worker result."}, nil
					}
					refs := attachmentInputs(req)
					if len(refs) != len(names) {
						t.Errorf("fresh accepted child's exact attachment inputs: got %d, want %d", len(refs), len(names))
					}
					if foreign {
						refs = append(refs, runtimeapi.Attachment{Path: filepath.Join(f.s.dir, "attachments", foreignID), Name: "private.txt", MediaType: "text/plain"})
					}
					return runtimeapi.Result{Actions: []runtimeapi.Action{
						{Type: "report", Project: "alpha", Recipient: root, Body: "The reviewed evidence is ready for Root."},
					}, Attachments: refs}, nil
				case "project_report":
					if refs := attachmentInputs(req); len(refs) != len(names) {
						t.Errorf("Root received %d exact attachments", len(refs))
					}
					return runtimeapi.Result{Text: "The evidence is available for operator review."}, nil
				default:
					return runtimeapi.Result{}, fmt.Errorf("unexpected runner turn %q", req.Kind)
				}
			})
			stop := runTest(t, f.s, runner)
			defer stop()
			server := httptest.NewServer(f.s.Handler(nil))
			defer server.Close()
			call(t, server.URL+"/api/messages", http.MethodPost, map[string]string{
				"id": newID(), "recipient": root, "text": "Continue " + f.task + ".",
			}, http.StatusCreated)
			if foreign {
				await(t, server.URL, func(view State) bool {
					for _, job := range view.Jobs {
						if job.Kind == "po_followup" && job.Task == f.task && job.Status == "completed" && job.Diagnostic == errPOWorkspaceAttachment.Error() {
							return true
						}
					}
					return false
				})
			} else {
				await(t, server.URL, func(view State) bool {
					for _, job := range view.Jobs {
						if job.Kind == "project_report" && job.Task == f.task && job.Status == "completed" && job.Diagnostic == "" {
							return true
						}
					}
					return false
				})
			}
			var blobs, delivered, distinct, sharedOriginal, workJobs int
			if err := f.s.db.QueryRow(`SELECT
			 (SELECT count(*) FROM attachments WHERE id<>?),
			 (SELECT count(*) FROM project_report_deliveries d JOIN jobs j ON j.id=d.relay_job_id WHERE j.task_id=?),
			 (SELECT count(DISTINCT a.attachment_id) FROM project_report_deliveries d JOIN jobs j ON j.id=d.relay_job_id
			   JOIN message_attachments a ON a.message_id=d.message_id WHERE j.task_id=?),
			 (SELECT count(DISTINCT a.attachment_id) FROM project_report_deliveries d JOIN jobs j ON j.id=d.relay_job_id
			   JOIN message_attachments a ON a.message_id=d.message_id JOIN attachments stored ON stored.id=a.attachment_id
			   JOIN messages original ON original.id=stored.message_id AND original.sender=? AND original.role='worker' WHERE j.task_id=?),
			 (SELECT count(*) FROM jobs j JOIN po_work_items item ON item.child_task_id=j.task_id WHERE item.parent_task_id=? AND j.kind='work')`,
				foreignID, f.task, f.task, f.worker, f.task, f.task).
				Scan(&blobs, &delivered, &distinct, &sharedOriginal, &workJobs); err != nil {
				t.Fatal(err)
			}
			if workerStarts.Load() != 1 || workJobs != 1 || blobs != len(names) {
				t.Fatalf("worker starts=%d jobs=%d stored blobs=%d", workerStarts.Load(), workJobs, blobs)
			}
			if (foreign && (delivered != 0 || distinct != 0 || sharedOriginal != 0)) ||
				(!foreign && (delivered != 1 || distinct != len(names) || sharedOriginal != len(names))) {
				t.Fatalf("operator deliveries=%d refs=%d original worker refs=%d", delivered, distinct, sharedOriginal)
			}
		})
	}
}
