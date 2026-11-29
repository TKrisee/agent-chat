package service

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"agentchat/src/internal/runtimeapi"
)

func TestProjectTeamReset(t *testing.T) {
	s, task, po, worker := continuationFixture(t)
	defer s.Close()
	handler := s.Handler(nil)
	call := func(method, path, body, origin string, want int) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		if origin != "" {
			r.Header.Set("Origin", origin)
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%s %s returned %d, want %d: %s", method, path, w.Code, want, w.Body)
		}
		return w
	}
	reset := func(id, expected string) string {
		return fmt.Sprintf(`{"id":%q,"expected_po_id":%q}`, id, expected)
	}
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := s.db.Exec(query, args...); err != nil {
			t.Fatal(err)
		}
	}
	other, chat, poChat, file, approval, oldRoot, oldJob := newID(), newID(), newID(), newID(), newID(), newID(), newID()
	if err := s.write(func(tx *sql.Tx) error {
		if _, err := tx.Exec("INSERT INTO projects VALUES('beta','Beta',?,'/tmp',0)", other); err != nil {
			return err
		}
		if _, err := tx.Exec("INSERT INTO agents VALUES(?,'Other PO','po','beta','other','low')", other); err != nil {
			return err
		}
		if err := addMessage(tx, chat, worker, "group:alpha", "worker", "Previous evidence", "alpha", ""); err != nil {
			return err
		}
		if err := addMessage(tx, poChat, po, "group:alpha", "po", "Previous PO decision", "alpha", ""); err != nil {
			return err
		}
		if err := addMessage(tx, oldRoot, operator, root, "operator", "Earlier unscoped request", "", ""); err != nil {
			return err
		}
		if _, err := tx.Exec("INSERT INTO attachments VALUES(?,?,'evidence.txt','text/plain','preserved evidence')", file, chat); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO jobs(id,agent_id,project_id,task_id,source_id,kind,status,request,next_at)
			VALUES(?,?,'alpha',?,?,'work','pending','{}',0)`, oldJob, worker, task, chat); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO approvals VALUES(?,'alpha',?,?,'Prior approval','Exact decision','pending')`, approval, task, po); err != nil {
			return err
		}
		return setProjectGoal(tx, runtimeapi.Action{Type: "set_project_goal", Project: "alpha", Body: "Continue the original backlog."})
	}); err != nil {
		t.Fatal(err)
	}
	request := newID()
	path := "/api/projects/alpha/team-reset"
	call("POST", path, reset(request, po), "", http.StatusConflict)
	exec("UPDATE projects SET stopped=1 WHERE id='alpha'")
	for _, status := range []string{"pending", "submitted", "running"} {
		exec("UPDATE jobs SET status=? WHERE id=?", status, oldJob)
		call("POST", path, reset(request, po), "", http.StatusConflict)
	}
	exec("UPDATE jobs SET status='uncertain' WHERE id=?", oldJob)
	exec("UPDATE tasks SET status='blocked' WHERE id=?", task)
	call("POST", path, reset(request, other), "", http.StatusConflict)
	call("POST", path, reset(request, po), "https://other.example", http.StatusForbidden)
	before, err := s.state()
	if err != nil {
		t.Fatal(err)
	}
	first := call("POST", path, reset(request, po), "", http.StatusOK)
	replay := call("POST", path, reset(request, po), "", http.StatusOK)
	if first.Body.String() != replay.Body.String() {
		t.Fatalf("different reset reply on retry: %s vs %s", first.Body, replay.Body)
	}
	call("POST", path, reset(newID(), po), "", http.StatusConflict)
	call("POST", "/api/projects/beta/team-reset", reset(request, other), "", http.StatusConflict)

	after, err := s.state()
	if err != nil {
		t.Fatal(err)
	}
	var fresh string
	for _, p := range after.Projects {
		switch p.ID {
		case "alpha":
			fresh = p.PO
			if p.Status != "stopped" || p.PO == po || p.GoalObjective != "Continue the original backlog." || p.GoalStatus != "active" {
				t.Fatalf("unexpected reset project: %+v", p)
			}
		case "beta":
			if p.PO != other || p.Status != "running" {
				t.Fatalf("unrelated project changed: %+v", p)
			}
		}
	}
	delta, err := s.stateAfter(before.Cursor)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{po, worker} {
		if !slices.ContainsFunc(delta.Agents, func(a Agent) bool { return a.ID == id && a.Retired }) {
			t.Fatalf("retirement missing from delta for %s", id)
		}
	}
	if fresh == "" || !slices.ContainsFunc(delta.Agents, func(a Agent) bool { return a.ID == fresh && !a.Retired && a.Model == s.opts.POModel }) ||
		!slices.ContainsFunc(delta.Tasks, func(t Task) bool { return t.ID == task && t.Status == "blocked" && t.Retired && !t.ContinuePOEligible }) ||
		!slices.ContainsFunc(delta.Jobs, func(j Job) bool { return j.ID == oldJob && j.Status == "uncertain" && j.Retired }) ||
		!slices.ContainsFunc(delta.Approvals, func(a Approval) bool { return a.ID == approval && a.Status == "pending" && a.Retired }) {
		t.Fatalf("preserved history or fresh PO missing: %+v", delta)
	}
	if downloaded := call("GET", "/api/attachments/"+file, "", "", http.StatusOK); downloaded.Body.String() != "preserved evidence" {
		t.Fatalf("attachment changed: %s", downloaded.Body)
	}
	if err := s.markOperatorRead([]string{chat, poChat}); err != nil {
		t.Fatalf("historical group receipts no longer readable: %v", err)
	}
	if err := s.write(deliverPendingApprovals); err != nil {
		t.Fatal(err)
	}
	var redelivered bool
	if err := s.db.QueryRow("SELECT EXISTS(SELECT 1 FROM approval_deliveries WHERE approval_id=?)", approval).Scan(&redelivered); err != nil || redelivered {
		t.Fatalf("archived approval returned to the operator inbox: %t, %v", redelivered, err)
	}
	call("POST", "/api/approvals/"+approval, `{"decision":"approved"}`, "", http.StatusConflict)
	if code := postContinuationID(s, task, "Continue old task", newID()); code != http.StatusConflict {
		t.Fatalf("retired continuation returned %d", code)
	}
	call("POST", "/api/projects/alpha/resume", "", "", http.StatusOK)
	call("POST", "/api/messages", fmt.Sprintf(`{"id":%q,"recipient":%q,"text":"wake old team"}`, newID(), worker), "", http.StatusConflict)
	call("POST", "/api/messages", fmt.Sprintf(`{"id":%q,"project_id":"alpha","text":"wake old team","mention_ids":[%q]}`, newID(), po), "", http.StatusConflict)
	action := runtimeapi.Action{Type: "delegate", Project: "alpha", Title: "Fresh work", Body: "Continue the authorized backlog."}
	if err := s.write(func(tx *sql.Tx) error {
		return s.applyAction(tx, agent{ID: root, Role: "root"}, job{Agent: root, Kind: "operator_message", Source: oldRoot}, action)
	}); !errors.Is(err, errWorkflow) {
		t.Fatalf("stale Root proposal applied: %v", err)
	}
	if _, err := s.userMessage(context.Background(), newID(), root, "", "New operator request", "", nil); err != nil {
		t.Fatal(err)
	}
	rootJob, err := s.claim(nil)
	if err != nil || rootJob == nil || rootJob.Agent != root {
		t.Fatalf("could not claim fresh Root turn: %+v %v", rootJob, err)
	}
	if err := s.complete(*rootJob, runtimeapi.Result{Text: "New assignment", Actions: []runtimeapi.Action{action}}, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	poJob, err := s.claim(nil)
	if err != nil || poJob == nil || poJob.Agent != fresh || poJob.Kind != "scope_review" || poJob.Task == task {
		t.Fatalf("fresh PO did not take the new assignment: %+v %v", poJob, err)
	}
	if err := s.write(func(tx *sql.Tx) error {
		owner, err := getAgent(tx, fresh)
		if err != nil {
			return err
		}
		return s.createProjectWorker(tx, *poJob, owner, runtimeapi.Action{Type: "create_worker", Project: "alpha", Title: "Worker"})
	}); err != nil {
		t.Fatalf("could not use the original worker name: %v", err)
	}
}
