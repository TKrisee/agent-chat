package service

import (
	"context"
	"database/sql"
	"fmt"
	"image"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"agentchat/src/internal/runtimeapi"
)

func TestIsolatedOperatorIntakeKeepsDeniedTurnFencedAndStartsOneWorker(t *testing.T) {
	s, oldTask, po, worker := continuationFixture(t)
	defer s.Close()
	old, fresh, denial, approval, origin, assignment := newID(), newID(), newID(), newID(), newID(), newID()
	const brief = "Produce the authorized independent 2D sheet. Stop at review."
	const deniedText = "Operator denied “Different decision”.\nUse the older proposal.\n\nOperator decision note: Prepare a mockup first."
	var intake, oldPath string
	if err := s.write(func(tx *sql.Tx) error {
		owner, err := getAgent(tx, po)
		if err != nil {
			return err
		}
		if err = addMessage(tx, denial, operator, po, "operator", deniedText, "alpha", oldTask); err != nil {
			return err
		}
		if _, err = tx.Exec(`INSERT INTO approvals VALUES(?,'alpha',?,?,'Different decision','Use the older proposal.','denied')`, approval, oldTask, po); err != nil {
			return err
		}
		if _, err = tx.Exec(`INSERT INTO approval_decision_notes VALUES(?,'Prepare a mockup first.')`, approval); err != nil {
			return err
		}
		if _, err = tx.Exec(`INSERT INTO jobs(id,agent_id,project_id,task_id,source_id,kind,status,request,diagnostic,next_at)
   VALUES(?,?,'alpha',?,?,'approval_denied','uncertain',X'7B7D','unknown prior effects',0)`, old, po, oldTask, denial); err != nil {
			return err
		}
		if oldPath, _, err = s.bindPersistentWorkspace(tx, owner, "alpha", old); err != nil {
			return err
		}
		if _, err = tx.Exec(`INSERT INTO tasks VALUES(?,'alpha','Independent sheet','assigned',?)`, fresh, po); err != nil {
			return err
		}
		if err = addMessage(tx, origin, operator, po, "operator", "Please reconstruct the missing sheet.", "alpha", ""); err != nil {
			return err
		}
		if err = addMessage(tx, assignment, "service", po, "system", brief, "alpha", fresh); err != nil {
			return err
		}
		if _, err = tx.Exec(`INSERT INTO task_origins VALUES(?,?)`, fresh, origin); err != nil {
			return err
		}
		if _, err = tx.Exec(`INSERT INTO po_operator_intakes(source_id,task_id,assignment_id,po_id,project_id) VALUES(?,?,?,?,'alpha')`, origin, fresh, assignment, po); err != nil {
			return err
		}
		if err = s.enqueue(tx, owner, "alpha", fresh, assignment, "assignment", brief); err != nil {
			return err
		}
		return tx.QueryRow(`SELECT id FROM jobs WHERE source_id=? AND kind='assignment'`, assignment).Scan(&intake)
	}); err != nil {
		t.Fatal(err)
	}
	if j, err := s.claim(nil); err != nil || j != nil {
		t.Fatalf("ordinary lane did not stay fenced: %+v %v", j, err)
	}
	id := newID()
	post := func(source string) (int, string) {
		body := fmt.Sprintf(`{"id":%q,"assignment_job_id":%q,"uncertain_job_id":%q,"denial_approval_id":%q,"denial_source_id":%q,"origin_message_id":%q,"deliver_operator_preview":true}`, id, intake, old, approval, source, origin)
		req := httptest.NewRequest(http.MethodPost, "/api/tasks/"+fresh+"/isolate-operator-intake", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		s.Handler(nil).ServeHTTP(w, req)
		return w.Code, w.Body.String()
	}
	if code, body := post(newID()); code != 409 {
		t.Fatalf("foreign denial source: %d %s", code, body)
	}
	code, receipt := post(denial)
	if code != 202 {
		t.Fatalf("rehome: %d %s", code, receipt)
	}
	if code, body := post(denial); code != 202 || receipt != body {
		t.Fatalf("replay: %d %s", code, body)
	}
	job, err := s.claim(nil)
	if err != nil || job == nil || job.ID != intake {
		t.Fatalf("isolated PO claim %+v %v", job, err)
	}
	ranWorker := false
	runner := fastHandoffTestRunner(func(ctx context.Context, req runtimeapi.Request) (runtimeapi.Result, error) {
		if err := runtimeapi.StartThroughGate(ctx, func() error { return nil }); err != nil {
			return runtimeapi.Result{}, err
		}
		runtimeapi.NotifyStart(ctx)
		if req.ID == intake {
			if req.Workspace == oldPath || !req.IsolatedOperatorIntake || len(req.Context) != 4 || req.Context[0].ID != origin ||
				req.Context[1].Text != brief || req.Context[2].Text != deniedText || req.Context[3].ID != worker {
				t.Errorf("wrong isolated PO request: %+v", req)
			}
			return runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "queue_work_item", Project: "alpha", Recipient: worker}}}, nil
		}
		if req.Kind == "review" {
			if !req.IndependentReviewIsolation || !strings.Contains(req.Instructions, "nominate only") {
				t.Errorf("narrow review context missing")
			}
			var picked []runtimeapi.Attachment
			for _, m := range req.Context {
				for _, ref := range m.Attachments {
					if ref.Name == "front.png" || ref.Name == "rear.png" {
						picked = append(picked, runtimeapi.Attachment{Path: ref.Path, Name: ref.Name, MediaType: ref.MediaType})
					}
				}
			}
			if len(picked) != 2 {
				t.Errorf("expected two exact image refs: %+v", picked)
			}
			return runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "accept_result"}, {Type: "report", Body: "Ready for operator concept review."}}, Attachments: picked}, nil
		}
		ranWorker = true
		if req.AgentID != worker || req.Workspace == oldPath || !strings.Contains(req.Instructions, brief) {
			t.Errorf("wrong worker request: %+v", req)
		}
		files := []runtimeapi.Attachment{}
		for _, name := range []string{"front.png", "rear.png", "private-alternative.png"} {
			path := filepath.Join(req.Workspace, name)
			f, err := os.Create(path)
			if err != nil {
				return runtimeapi.Result{}, err
			}
			err = png.Encode(f, image.NewRGBA(image.Rect(0, 0, 2, 2)))
			if closed := f.Close(); err == nil {
				err = closed
			}
			if err != nil {
				return runtimeapi.Result{}, err
			}
			files = append(files, runtimeapi.Attachment{Path: path, Name: name, MediaType: "image/png"})
		}
		return runtimeapi.Result{Text: "Scoped fixture result.", Attachments: files}, nil
	})
	if err = s.runJob(context.Background(), runner, *job); err != nil {
		t.Fatal(err)
	}
	job, err = s.claim(nil)
	if err != nil || job == nil || job.Kind != "work" || job.Agent != worker {
		t.Fatalf("worker claim %+v %v", job, err)
	}
	if err = s.runJob(context.Background(), runner, *job); err != nil {
		t.Fatal(err)
	}
	if !ranWorker {
		t.Fatal("worker never invoked")
	}
	job, err = s.claim(nil)
	if err != nil || job == nil || job.Kind != "review" || job.Agent != po {
		t.Fatalf("clean review %+v %v", job, err)
	}
	if err = s.runJob(context.Background(), runner, *job); err != nil {
		t.Fatal(err)
	}
	var selected, all int
	if err = s.db.QueryRow(`SELECT count(*),sum(a.name IN ('front.png','rear.png')) FROM isolated_operator_intakes i
	  JOIN messages m ON m.id=i.preview_message_id AND m.sender='service' AND m.recipient='operator' AND m.room_id='dm:operator:root'
	  JOIN message_attachments link ON link.message_id=m.id JOIN attachments a ON a.id=link.attachment_id
	  WHERE i.job_id=?`, intake).Scan(&all, &selected); err != nil || selected != 2 || all != 2 {
		t.Fatalf("preview included wrong blobs: total=%d selected=%d %v", all, selected, err)
	}
	var retained bool
	if err = s.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM jobs j JOIN persistent_workspace_jobs p ON p.job_id=j.id
 WHERE j.id=? AND j.status='uncertain' AND j.result IS NULL AND j.diagnostic='unknown prior effects' AND p.path=?)`,
		old, oldPath).Scan(&retained); err != nil || !retained {
		t.Fatalf("uncertain custody changed: %v %v", retained, err)
	}
}
