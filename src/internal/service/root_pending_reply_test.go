package service

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"agentchat/src/internal/runtimeapi"
)

func rootReplyRequest(id, quoted, text string) *http.Request {
	body := fmt.Sprintf(`{"id":%q,"recipient":"root","text":%q,"reply_to":%q}`, id, text, quoted)
	r := httptest.NewRequest("POST", "/api/messages", strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	return r
}

func rootReplyAttachment(t *testing.T, id, quoted, text, name string) *http.Request {
	t.Helper()
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	for k, v := range map[string]string{"id": id, "recipient": root, "text": text, "reply_to": quoted} {
		if err := form.WriteField(k, v); err != nil {
			t.Fatal(err)
		}
	}
	file, err := form.CreateFormFile("files", name)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = io.WriteString(file, "Evidence in "+name); err != nil {
		t.Fatal(err)
	}
	if err = form.Close(); err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("POST", "/api/messages/upload", &body)
	r.Header.Set("Content-Type", form.FormDataContentType())
	return r
}

func rootReplyPost(t *testing.T, h http.Handler, r *http.Request, want int) {
	t.Helper()
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != want {
		t.Fatalf("operator ingress = %d, want %d: %s", w.Code, want, w.Body.String())
	}
}

func TestPendingRootReplyCombinesBeforeClaim(t *testing.T) {
	f := newFastHandoffE2E(t)
	defer f.s.Close()
	h := f.s.Handler(nil)
	original, added := newID(), newID()
	const base = "Assign the first document review."
	const clarification = "Include the second document in the same assignment."
	rootReplyPost(t, h, rootReplyAttachment(t, original, "", base, "first.txt"), 201)
	rootReplyPost(t, h, rootReplyAttachment(t, added, original, clarification, "second.txt"), 201)
	rootReplyPost(t, h, rootReplyAttachment(t, added, original, clarification, "second.txt"), 200)
	rootJob := claimBacklogStep(t, f.s, "operator_message")
	if rootJob.Source != original {
		t.Fatalf("original Root source lost: %s", rootJob.Source)
	}
	var calls int
	runner := fastHandoffTestRunner(func(ctx context.Context, req runtimeapi.Request) (runtimeapi.Result, error) {
		if err := runtimeapi.StartThroughGate(ctx, func() error { calls++; return nil }); err != nil {
			return runtimeapi.Result{}, err
		}
		for _, want := range []struct{ id, text, name string }{{original, base, "first.txt"}, {added, clarification, "second.txt"}} {
			var matched int
			for _, m := range req.Context {
				if m.ID != want.id {
					continue
				}
				matched++
				if m.Sender != operator || m.Role != "operator" || m.Text != want.text || len(m.Attachments) != 1 || m.Attachments[0].Name != want.name {
					t.Fatalf("operator input changed: %+v", m)
				}
			}
			if matched != 1 || !strings.Contains(req.Instructions, want.id) {
				t.Fatalf("operator input %s was not pinned once: %d", want.id, matched)
			}
		}
		return runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "delegate", Project: "alpha", Title: "Review both documents", Body: "Review the first and second documents."}}}, nil
	})
	if err := f.s.runJob(context.Background(), runner, rootJob); err != nil {
		t.Fatal(err)
	}
	assignment := claimBacklogStep(t, f.s, "assignment")
	if assignment.Agent != f.po || !strings.Contains(assignment.Request.Instructions, "first and second documents") {
		t.Fatalf("wrong PO handoff: %+v", assignment.Request)
	}
	var roots, links, origins int
	err := f.s.db.QueryRow(`SELECT (SELECT count(*) FROM jobs WHERE source_id IN (?,?) AND agent_id='root'),
		(SELECT count(*) FROM root_pending_reply_inputs WHERE message_id=? AND job_id=?),
		(SELECT count(*) FROM task_origins WHERE task_id=? AND message_id=?)`,
		original, added, added, rootJob.ID, assignment.Task, original).Scan(&roots, &links, &origins)
	if err != nil || roots != 1 || links != 1 || origins != 1 || calls != 1 {
		t.Fatalf("provenance roots=%d replies=%d origins=%d runs=%d err=%v", roots, links, origins, calls, err)
	}
}

func TestPendingRootReplyKeepsOrdinaryRoutes(t *testing.T) {
	for _, tc := range []struct{ name, before, state, after string }{
		{"submitted", "Review documents.", "submitted", "Include a second document."},
		{"running", "Review documents.", "running", "Include a second document."},
		{"uncertain", "Review documents.", "uncertain", "Include a second document."},
		{"positive no start retry", "Review documents.", "pending", "Include a second document."},
		{"original command", "/unknown-command original input", "", "Include a second document."},
		{"reply command", "Review documents.", "", "/unknown-command separate input"},
		{"quoted agent", "", "", "Please review the document."},
		{"unlinked message", "Review documents.", "", "Arrange a different assignment."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFastHandoffE2E(t)
			defer f.s.Close()
			h := f.s.Handler(nil)
			original, added := newID(), newID()
			if tc.name == "quoted agent" {
				if err := f.s.write(func(tx *sql.Tx) error {
					return addMessage(tx, original, root, operator, "root", "Which document?", "", "")
				}); err != nil {
					t.Fatal(err)
				}
			} else {
				rootReplyPost(t, h, rootReplyRequest(original, "", tc.before), 201)
			}
			if tc.state != "" {
				j := claimBacklogStep(t, f.s, "operator_message")
				if tc.state != "submitted" {
					if err := f.s.disposition(j.ID, tc.state, "", 0); err != nil {
						t.Fatal(err)
					}
				}
			}
			quoted := original
			if tc.name == "unlinked message" {
				quoted = ""
			}
			rootReplyPost(t, h, rootReplyRequest(added, quoted, tc.after), 201)
			var jobs, links int
			err := f.s.db.QueryRow(`SELECT (SELECT count(*) FROM jobs WHERE source_id=? AND agent_id='root' AND kind='operator_message'),
				(SELECT count(*) FROM root_pending_reply_inputs WHERE message_id=?)`, added, added).Scan(&jobs, &links)
			if err != nil || jobs != 1 || links != 0 {
				t.Fatalf("ordinary route changed: jobs=%d links=%d err=%v", jobs, links, err)
			}
		})
	}
}

func TestPendingRootReplyRacesFirstClaim(t *testing.T) {
	for i := 0; i < 6; i++ {
		f := newFastHandoffE2E(t)
		h := f.s.Handler(nil)
		original, added := newID(), newID()
		rootReplyPost(t, h, rootReplyRequest(original, "", "Review the document."), 201)
		begin := make(chan struct{})
		posted := make(chan *httptest.ResponseRecorder, 1)
		claimed := make(chan *job, 1)
		claimErr := make(chan error, 1)
		go func() {
			<-begin
			w := httptest.NewRecorder()
			h.ServeHTTP(w, rootReplyRequest(added, original, "Review the appendix too."))
			posted <- w
		}()
		go func() {
			<-begin
			j, err := f.s.claim(nil)
			claimed <- j
			claimErr <- err
		}()
		close(begin)
		w, j, err := <-posted, <-claimed, <-claimErr
		if w.Code != 201 || err != nil || j == nil || j.Source != original {
			t.Fatalf("concurrent ingress failed: status=%d claim=%v err=%v", w.Code, j, err)
		}
		var merged, ownJob int
		err = f.s.db.QueryRow(`SELECT (SELECT count(*) FROM root_pending_reply_inputs WHERE job_id=? AND message_id=?),
			(SELECT count(*) FROM jobs WHERE source_id=? AND agent_id='root')`, j.ID, added, added).Scan(&merged, &ownJob)
		exactInput := strings.Contains(j.Request.Instructions, added)
		if err != nil || merged+ownJob != 1 || exactInput != (merged == 1) {
			t.Fatalf("claim/input race created or lost execution: merged=%d separate=%d pinned=%v err=%v", merged, ownJob, exactInput, err)
		}
		if err := f.s.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestPendingRootReplyKeepsDistinctAssignments(t *testing.T) {
	f := newFastHandoffE2E(t)
	defer f.s.Close()
	h := f.s.Handler(nil)
	original, added := newID(), newID()
	rootReplyPost(t, h, rootReplyRequest(original, "", "Assign document review."), 201)
	rootReplyPost(t, h, rootReplyRequest(added, original, "Also assign audio review as a separate task."), 201)
	rootJob := claimBacklogStep(t, f.s, "operator_message")
	completeBacklogStep(t, f.s, rootJob, runtimeapi.Result{Actions: []runtimeapi.Action{
		{Type: "delegate", Project: "alpha", Title: "Document review", Body: "Review the document."},
		{Type: "delegate", Project: "alpha", Title: "Audio review", Body: "Review the audio independently."},
	}})
	var assignments, jobs int
	err := f.s.db.QueryRow(`SELECT (SELECT count(*) FROM task_origins WHERE message_id=?),
		(SELECT count(*) FROM jobs WHERE agent_id='root' AND source_id IN (?,?))`, original, original, added).Scan(&assignments, &jobs)
	if err != nil || assignments != 2 || jobs != 1 {
		t.Fatalf("distinct scopes: assignments=%d root turns=%d err=%v", assignments, jobs, err)
	}
}

func TestPendingRootReplyAfterProviderStart(t *testing.T) {
	f := newFastHandoffE2E(t)
	defer f.s.Close()
	h := f.s.Handler(nil)
	original, added := newID(), newID()
	rootReplyPost(t, h, rootReplyRequest(original, "", "Review the document."), 201)
	rootJob := claimBacklogStep(t, f.s, "operator_message")
	started, release := make(chan struct{}), make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- f.s.runJob(context.Background(), fastHandoffTestRunner(func(ctx context.Context, _ runtimeapi.Request) (runtimeapi.Result, error) {
			if err := runtimeapi.StartThroughGate(ctx, func() error { return nil }); err != nil {
				return runtimeapi.Result{}, err
			}
			close(started)
			<-release
			return runtimeapi.Result{Text: "Reviewed the original request."}, nil
		}), rootJob)
	}()
	select {
	case <-started:
	case err := <-done:
		t.Fatalf("provider never started: %v", err)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, rootReplyRequest(added, original, "Add the second document."))
	close(release)
	if err := <-done; err != nil || w.Code != 201 {
		t.Fatalf("post-start reply failed: status=%d err=%v", w.Code, err)
	}
	next := claimBacklogStep(t, f.s, "operator_message")
	if next.Source != added || next.ID == rootJob.ID {
		t.Fatalf("post-start message did not remain a distinct turn: %s %s", next.Source, next.ID)
	}
}

func TestPendingRootReplyKeepsSeparateTurnForPrefilledStatusSnapshot(t *testing.T) {
	f := newFastHandoffE2E(t)
	defer f.s.Close()
	h := f.s.Handler(nil)
	original, added := newID(), newID()
	const base = "What is the current project status?"
	if err := f.s.write(func(tx *sql.Tx) error {
		if err := addMessage(tx, original, operator, root, "operator", base, "", ""); err != nil {
			return err
		}
		snapshot, err := f.s.statusSnapshot(tx)
		if err != nil {
			return err
		}
		actor, err := getAgent(tx, root)
		if err != nil {
			return err
		}
		if err = f.s.enqueue(tx, actor, "", "", original, "operator_message", base); err != nil {
			return err
		}
		saved, err := scanJob(tx.QueryRow(`SELECT `+jobColumns+` FROM jobs j WHERE j.source_id=?`, original))
		if err != nil {
			return err
		}
		if err = saved.decodeRequest(); err != nil {
			return err
		}
		saved.Request.Instructions = snapshot + saved.Request.Instructions
		payload, err := json.Marshal(saved.Request)
		if err != nil {
			return err
		}
		_, err = tx.Exec("UPDATE jobs SET request=? WHERE id=?", payload, saved.ID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	rootReplyPost(t, h, rootReplyRequest(added, original, "Please also tell me which workers are available."), 201)
	before := claimBacklogStep(t, f.s, "operator_message")
	if before.Source != original || ordinaryRootContextRefresh(before.Request) {
		t.Fatalf("status snapshot did not retain its separate claim branch: %s", before.Source)
	}
	completeBacklogStep(t, f.s, before, runtimeapi.Result{Text: "Recorded status reported."})
	after := claimBacklogStep(t, f.s, "operator_message")
	if after.Source != added || after.ID == before.ID {
		t.Fatalf("linked operator reply was not claimable as its own turn: %s", after.Source)
	}
}
