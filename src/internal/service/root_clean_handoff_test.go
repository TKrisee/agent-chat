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
	"testing"

	"agentchat/src/internal/runtimeapi"
)

func TestRootCleanHandoffKeepsOperatorProseAndRootBriefSeparate(t *testing.T) {
	s, oldTask, po, worker := continuationFixture(t)
	defer s.Close()
	old, approval, denial, historical, input, receipt, reference := newID(), newID(), newID(), newID(), newID(), newID(), newID()
	const parentRequest = "Show me the mockup before I decide."
	const rootBrief = "Produce the visual only using the verified historical HTML. Keep the product direction unapproved."
	const source = "<html><title>Approved source fixture</title></html>"
	if err := s.write(func(tx *sql.Tx) error {
		owner, err := getAgent(tx, po)
		if err != nil {
			return err
		}
		if err = addMessage(tx, denial, operator, po, "operator", "Operator denied “Prior direction”.\nUse the prior choice.\n\nOperator decision note: Show me the visual first.", "alpha", oldTask); err != nil {
			return err
		}
		if _, err = tx.Exec(`INSERT INTO approvals VALUES(?,'alpha',?,?,'Prior direction','Use the prior choice.','denied')`, approval, oldTask, po); err != nil {
			return err
		}
		if _, err = tx.Exec(`INSERT INTO approval_decision_notes VALUES(?,'Show me the visual first.')`, approval); err != nil {
			return err
		}
		if _, err = tx.Exec(`INSERT INTO jobs(id,agent_id,project_id,task_id,source_id,kind,status,request,diagnostic,next_at)
   VALUES(?,?,'alpha',?,?,'approval_denied','uncertain',X'7B7D','unknown prior effects',0)`, old, po, oldTask, denial); err != nil {
			return err
		}
		if _, _, err = s.bindPersistentWorkspace(tx, owner, "alpha", old); err != nil {
			return err
		}
		if _, err = tx.Exec(`INSERT INTO tasks VALUES(?,'alpha','Historical visual reference','completed',?)`, historical, po); err != nil {
			return err
		}
		if err = addMessage(tx, input, po, worker, "po", "Produce authorized reference.", "alpha", historical); err != nil {
			return err
		}
		if err = addMessage(tx, receipt, worker, po, "worker", "Verified source receipt.", "alpha", historical); err != nil {
			return err
		}
		if _, err = tx.Exec(`INSERT INTO attachments VALUES(?,?,'reference.html','text/html',?)`, reference, receipt, []byte(source)); err != nil {
			return err
		}
		_, err = tx.Exec(`INSERT INTO jobs(id,agent_id,project_id,task_id,source_id,kind,status,request,result,next_at)
    VALUES(?,?,'alpha',?,?,'work','completed',X'7B7D',X'7B7D',0),(?,?,'alpha',?,?,'review','completed',X'7B7D',X'7B7D',0)`,
			newID(), worker, historical, input, newID(), po, historical, receipt)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	origin := newID()
	post := func(project, id string) (int, string) {
		body := fmt.Sprintf(`{"id":%q,"recipient":"root","text":%q,"clean_handoff":{"project_id":%q,"uncertain_job_id":%q,"denial_approval_id":%q,"denial_source_id":%q,"reference_ids":[%q]}}`, origin, parentRequest, project, old, approval, denial, id)
		r := httptest.NewRequest(http.MethodPost, "/api/messages", strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		s.Handler(nil).ServeHTTP(w, r)
		return w.Code, w.Body.String()
	}
	if code, body := post("foreign-project", reference); code != 409 {
		t.Fatalf("cross-project grant %d %s", code, body)
	}
	if code, body := post("alpha", newID()); code != 409 {
		t.Fatalf("unknown source reference grant %d %s", code, body)
	}
	if code, body := post("alpha", reference); code != 201 {
		t.Fatalf("new ingress %d %s", code, body)
	}
	if code, body := post("alpha", reference); code != 200 {
		t.Fatalf("same ingress %d %s", code, body)
	}
	if code, body := post("alpha", newID()); code != 409 {
		t.Fatalf("changed reference replay %d %s", code, body)
	}
	ranWorker := false
	runner := fastHandoffTestRunner(func(ctx context.Context, req runtimeapi.Request) (runtimeapi.Result, error) {
		if err := runtimeapi.StartThroughGate(ctx, func() error { return nil }); err != nil {
			return runtimeapi.Result{}, err
		}
		runtimeapi.NotifyStart(ctx)
		switch req.Kind {
		case "operator_message":
			return runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "delegate", Project: "alpha", Title: "Review visual", Body: rootBrief}}}, nil
		case "assignment":
			if !req.IsolatedOperatorIntake || req.Context[0].Text != parentRequest || req.Context[1].Text != rootBrief || req.Context[1].Role != "root" {
				t.Errorf("original and narrower brief not independently pinned")
			}
			return runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "queue_work_item", Project: "alpha", Recipient: worker}}}, nil
		case "work":
			ranWorker = true
			if !strings.Contains(req.Instructions, rootBrief) {
				t.Errorf("worker does not have exact Root brief")
			}
			found := false
			for _, m := range req.Context {
				for _, ref := range m.Attachments {
					if ref.ID == reference {
						data, err := os.ReadFile(ref.Path)
						wantPath := filepath.Join(s.dir, "scratch", req.ID, "references", reference)
						found = err == nil && string(data) == source && ref.Path == wantPath
					}
				}
			}
			if !found {
				t.Error("verified source not staged")
			}
			return runtimeapi.Result{Text: "Scoped visual evidence fixture."}, nil
		}
		return runtimeapi.Result{}, fmt.Errorf("unexpected job kind %s", req.Kind)
	})
	for _, stage := range []string{"operator_message", "assignment", "work"} {
		j, err := s.claim(nil)
		if err != nil || j == nil || j.Kind != stage {
			t.Fatalf("%s claim %+v %v", stage, j, err)
		}
		if err = s.runJob(context.Background(), runner, *j); err != nil {
			t.Fatal(err)
		}
		if stage == "operator_message" {
			if err = s.write(func(tx *sql.Tx) error {
				raw, err := scanJob(tx.QueryRow(`SELECT `+jobColumns+` FROM jobs WHERE id IN (SELECT job_id FROM isolated_operator_intakes WHERE origin_id=?)`, origin))
				if err != nil {
					return err
				}
				if err = raw.decodeRequest(); err != nil {
					return err
				}
				in, bound, err := readIsolatedIntakeBinding(tx, raw.job)
				if err != nil {
					return err
				}
				if !bound {
					return fmt.Errorf("clean handoff proof missing")
				}
				in.Origin = newID()
				if _, current, err := readIsolatedIntakeProof(tx, raw.job, in); err != nil || current {
					return fmt.Errorf("mismatched operator origin accepted: %v %v", current, err)
				}
				local := raw.job
				owner, err := getAgent(tx, local.Agent)
				if err != nil {
					return err
				}
				if err = s.shareWorkerReferences(tx, local, owner, "", []string{newID()}, false); err == nil {
					return fmt.Errorf("ungranted worker reference accepted")
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		}
	}
	if !ranWorker {
		t.Fatal("worker never invoked")
	}
	var retained bool
	if err := s.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM jobs j JOIN persistent_workspace_jobs w ON w.job_id=j.id JOIN approvals a ON a.id=?
  WHERE j.id=? AND j.status='uncertain' AND j.result IS NULL AND a.status='denied')`, approval, old).Scan(&retained); err != nil || !retained {
		t.Fatalf("uncertain denial custody changed: %v %v", retained, err)
	}
}
