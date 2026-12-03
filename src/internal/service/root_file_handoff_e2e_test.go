package service

import (
	"bytes"
	"context"
	"database/sql"
	"image"
	"image/png"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"agentchat/src/internal/runtimeapi"
)

func TestRootFileHandoffStagesOnlySelectedOperatorFiles(t *testing.T) {
	s, _, po, _ := continuationFixture(t)
	defer s.Close()
	var originalImage bytes.Buffer
	if err := png.Encode(&originalImage, image.NewRGBA(image.Rect(0, 0, 2, 2))); err != nil {
		t.Fatal(err)
	}
	payload := func(name string) []byte {
		if name == "rear.txt" {
			return []byte("Exact rear reference note.")
		}
		return originalImage.Bytes()
	}
	upload := func(id, project string) int {
		t.Helper()
		var body bytes.Buffer
		form := multipart.NewWriter(&body)
		for field, value := range map[string]string{"id": id, "recipient": root, "text": "Private text: send selected artwork only."} {
			if err := form.WriteField(field, value); err != nil {
				t.Fatal(err)
			}
		}
		if project != "" {
			if err := form.WriteField("handoff_project", project); err != nil {
				t.Fatal(err)
			}
		}
		for _, name := range []string{"front.png", "rear.txt", "private.png"} {
			f, err := form.CreateFormFile("files", name)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := f.Write(payload(name)); err != nil {
				t.Fatal(err)
			}
		}
		if err := form.Close(); err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodPost, "/api/messages/upload", &body)
		req.Header.Set("Content-Type", form.FormDataContentType())
		w := httptest.NewRecorder()
		s.Handler(nil).ServeHTTP(w, req)
		return w.Code
	}
	foreignSource := newID()
	if code := upload(foreignSource, ""); code != 201 {
		t.Fatal(code)
	}
	foreignJob := claimBacklogStep(t, s, "operator_message")
	completeBacklogStep(t, s, foreignJob, runtimeapi.Result{Text: "Private upload received."})
	if _, err := s.db.Exec("UPDATE projects SET stopped=1 WHERE id='alpha'"); err != nil {
		t.Fatal(err)
	}
	if code := upload(newID(), "alpha"); code != http.StatusUnprocessableEntity {
		t.Fatalf("stopped project accepted upload, HTTP %d", code)
	}
	if _, err := s.db.Exec("UPDATE projects SET stopped=0 WHERE id='alpha'"); err != nil {
		t.Fatal(err)
	}
	source := newID()
	if code := upload(source, "alpha"); code != 201 {
		t.Fatal(code)
	}
	if code := upload(source, "alpha"); code != 200 {
		t.Fatal(code)
	}
	if code := upload(source, ""); code != 409 {
		t.Fatal(code)
	}
	rj := claimBacklogStep(t, s, "operator_message")
	if rj.Source != source || rj.Request.RootFileHandoffProject != "alpha" || len(rj.Request.Context) != 1 ||
		len(rj.Request.Context[0].Attachments) != 3 || rj.Request.Context[0].ID != source {
		t.Fatal("Root did not get the exact upload and project")
	}
	ref := func(source, name string) (id string) {
		t.Helper()
		if err := s.db.QueryRow("SELECT id FROM attachments WHERE message_id=? AND name=?", source, name).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	front, rear := ref(source, "front.png"), ref(source, "rear.txt")
	for _, action := range []runtimeapi.Action{
		{Type: "handoff_evidence", Project: "another", Body: "Wrong project.", ReferenceIDs: []string{front}},
		{Type: "handoff_evidence", Project: "alpha", Body: "Wrong upload.", ReferenceIDs: []string{front, ref(foreignSource, "rear.txt")}},
		{Type: "handoff_evidence", Project: "alpha", Body: "Repeated ID.", ReferenceIDs: []string{front, front}},
		{Type: "delegate", Project: "alpha", Title: "Unauthorized task", Body: "Do work."},
	} {
		if err := s.write(func(tx *sql.Tx) error {
			return s.applyResult(tx, rj, runtimeapi.Result{Actions: []runtimeapi.Action{action}}, nil)
		}); err == nil {
			t.Fatalf("invalid result was accepted: %s", action.Body)
		}
	}
	action := runtimeapi.Action{Type: "handoff_evidence", Project: "alpha", Body: "The front and rear are the original references.", ReferenceIDs: []string{front, rear}}
	completeBacklogStep(t, s, rj, runtimeapi.Result{Actions: []runtimeapi.Action{action}})
	if err := s.write(func(tx *sql.Tx) error { return s.handoffEvidence(tx, rj, action) }); err != nil {
		t.Fatal(err)
	}
	waitProjectPlanCount(t, s, 1, "SELECT count(*) FROM root_evidence_handoffs WHERE source_id=?", source)
	waitProjectPlanCount(t, s, 1, "SELECT count(*) FROM messages WHERE sender='service' AND text LIKE ?", "%Delivery receipt:%")
	pj := claimBacklogStep(t, s, "po_evidence")
	if pj.Agent != po || pj.Project != "alpha" {
		t.Fatal("evidence reached the wrong PO")
	}
	runner := fastHandoffTestRunner(func(ctx context.Context, req runtimeapi.Request) (runtimeapi.Result, error) {
		if err := runtimeapi.StartThroughGate(ctx, func() error { return nil }); err != nil {
			return runtimeapi.Result{}, err
		}
		if len(req.Context) != 1 || req.Context[0].Sender != root || strings.Contains(req.Context[0].Text, "Private text") || len(req.Context[0].Attachments) != 2 {
			t.Fatal("wrong file handoff context")
		}
		for _, a := range req.Context[0].Attachments {
			got, err := os.ReadFile(a.Path)
			if (a.ID != front && a.ID != rear) || err != nil || !bytes.Equal(got, payload(a.Name)) || (a.ID == front && filepath.Ext(a.Path) != ".png") || (a.ID == rear && filepath.Ext(a.Path) != "") {
				t.Fatalf("invalid original file staging: %q %v", a.Name, err)
			}
		}
		return runtimeapi.Result{Text: "Read original front and rear reference files."}, nil
	})
	if err := s.runJob(context.Background(), runner, pj); err != nil {
		t.Fatal(err)
	}
	waitProjectPlanCount(t, s, 1, "SELECT count(*) FROM po_evidence_assessments WHERE job_id=?", pj.ID)
	waitProjectPlanCount(t, s, 1, "SELECT count(*) FROM jobs WHERE kind='po_evidence'")
}
