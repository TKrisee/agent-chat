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

func TestRootFileHandoffBatchesEvidenceByAggregateBudget(t *testing.T) {
	s, _, po, _ := continuationFixture(t)
	defer s.Close()
	var original bytes.Buffer
	if err := png.Encode(&original, image.NewRGBA(image.Rect(0, 0, 2, 2))); err != nil {
		t.Fatal(err)
	}
	upload := func(project string, count int, payload []byte, want int) string {
		t.Helper()
		id := newID()
		var body bytes.Buffer
		form := multipart.NewWriter(&body)
		for field, value := range map[string]string{"id": id, "recipient": root, "text": "Operator's private provenance notes."} {
			if err := form.WriteField(field, value); err != nil {
				t.Fatal(err)
			}
		}
		if project != "" {
			if err := form.WriteField("handoff_project", project); err != nil {
				t.Fatal(err)
			}
		}
		for range count {
			f, err := form.CreateFormFile("files", "original.png")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := f.Write(payload); err != nil {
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
		if w.Code != want {
			t.Fatalf("upload status=%d want=%d: %s", w.Code, want, w.Body)
		}
		if want == http.StatusRequestEntityTooLarge && !strings.Contains(w.Body.String(), "Split larger sets") {
			t.Fatal("budget rejection omits actionable limit")
		}
		return id
	}
	large := make([]byte, 7<<20)
	overImages := upload("alpha", 17, original.Bytes(), http.StatusRequestEntityTooLarge)
	overBytes := upload("alpha", 5, large, http.StatusRequestEntityTooLarge)
	waitProjectPlanCount(t, s, 0, "SELECT count(*) FROM messages WHERE id IN (?,?)", overImages, overBytes)
	ordinary := upload("", 17, original.Bytes(), http.StatusCreated)
	pickRoot := func(source string) job {
		t.Helper()
		next, err := s.claim(map[string]bool{po: true})
		if err != nil || next == nil || next.Agent != root || next.Source != source {
			t.Fatalf("unexpected Root claim: %+v %v", next, err)
		}
		return *next
	}
	completeBacklogStep(t, s, pickRoot(ordinary), runtimeapi.Result{Text: "Private upload received."})
	forward := func(count int, payload []byte) string {
		t.Helper()
		source := upload("alpha", count, payload, http.StatusCreated)
		next := pickRoot(source)
		action := runtimeapi.Action{Type: "handoff_evidence", Project: "alpha", Body: "Selected evidence."}
		for _, ref := range next.Request.Context[0].Attachments {
			action.ReferenceIDs = append(action.ReferenceIDs, ref.ID)
		}
		completeBacklogStep(t, s, next, runtimeapi.Result{Actions: []runtimeapi.Action{action}})
		return source
	}
	first := forward(1, original.Bytes())
	text := newID()
	if _, err := s.userMessage(context.Background(), text, root, "", "Share the text summary.", "", nil); err != nil {
		t.Fatal(err)
	}
	completeBacklogStep(t, s, pickRoot(text), runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "handoff_evidence", Project: "alpha", Body: "Independent text-only summary."}}})
	second := forward(9, original.Bytes())
	third := forward(8, original.Bytes())
	fourth := forward(4, large)
	fifth := forward(1, large)
	for _, want := range []struct {
		source               string
		references, messages int
	}{{first, 1, 1}, {second, 9, 2}, {third, 8, 2}, {fifth, 1, 1}} {
		next := claimBacklogStep(t, s, "po_evidence")
		if got := len(next.Request.Context); got != want.messages {
			t.Fatalf("unexpected message count for %s: %d want=%d", want.source, got, want.messages)
		}
		var found bool
		for _, m := range next.Request.Context {
			if strings.Contains(m.Text, want.source) {
				found = true
				if len(m.Attachments) != want.references || strings.Contains(m.Text, "private provenance notes") {
					t.Fatalf("unexpected selected source context for %s", want.source)
				}
			}
		}
		if !found {
			t.Fatalf("missing operator provenance for %s", want.source)
		}
		completeBacklogStep(t, s, next, runtimeapi.Result{Text: "Reviewed the exact evidence."})
	}
	waitProjectPlanCount(t, s, 1, "SELECT count(*) FROM po_evidence_wake_items i JOIN root_evidence_handoffs h ON h.message_id=i.message_id WHERE h.source_id=? AND i.consumed_job_id IS NOT NULL", fourth)
	waitProjectPlanCount(t, s, 6, "SELECT count(*) FROM po_evidence_wake_items WHERE consumed_job_id IS NOT NULL")
}
