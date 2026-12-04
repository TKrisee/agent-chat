package service

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"agentchat/src/internal/runtimeapi"
)

func TestStalledBacklogStagesOnlyChosenOperatorOriginals(t *testing.T) {
	t.Run("selected bytes", func(t *testing.T) { exerciseStalledBacklogReferences(t, false, false) })
	t.Run("changed grant before start", func(t *testing.T) { exerciseStalledBacklogReferences(t, true, false) })
	t.Run("pinned source and selected bytes", func(t *testing.T) { exerciseStalledBacklogReferences(t, false, true) })
	t.Run("pinned source and changed grant", func(t *testing.T) { exerciseStalledBacklogReferences(t, true, true) })
}

func exerciseStalledBacklogReferences(t *testing.T, revoke, withSource bool) {
	t.Helper()
	if withSource && runtime.GOOS != "darwin" {
		t.Skip("standing source is enabled only on the verified Darwin sandbox")
	}
	f := newStalledBackboneFixture(t)
	startBacklogReviewFixturePOFence(t, f)
	prior := claimBacklogStep(t, f.s, runtimeapi.BacklogPlanKind)
	completeBacklogStep(t, f.s, prior, runtimeapi.Result{Text: "Exact production material is missing."})
	if withSource {
		registerReferenceFixtureStandingSource(t, f)
		prior = claimBacklogStep(t, f.s, runtimeapi.BacklogPlanKind)
		completeBacklogStep(t, f.s, prior, runtimeapi.Result{Text: "Pinned source received; production material is still missing."})
	}

	origin := newID()
	const contents = "verified operator-supplied production input"
	var body bytes.Buffer
	upload := multipart.NewWriter(&body)
	for k, v := range map[string]string{"id": origin, "recipient": f.first, "text": "Supply the distinct fixture files."} {
		if err := upload.WriteField(k, v); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"chosen.txt", "also-chosen.txt", "unused.txt", "ungranted.txt"} {
		part, err := upload.CreateFormFile("files", name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := part.Write([]byte(contents)); err != nil {
			t.Fatal(err)
		}
	}
	if err := upload.Close(); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/messages/upload", &body)
	req.Header.Set("Content-Type", upload.FormDataContentType())
	w := httptest.NewRecorder()
	f.s.Handler(nil).ServeHTTP(w, req)
	if w.Code != http.StatusCreated {
		t.Fatalf("upload: %d %s", w.Code, w.Body)
	}
	dm := claimBacklogStep(t, f.s, "operator_message")
	completeBacklogStep(t, f.s, dm, runtimeapi.Result{Text: "Files received."})
	originalID := func(name string) string {
		t.Helper()
		var id string
		if err := f.s.db.QueryRow("SELECT id FROM attachments WHERE message_id=? AND name=?", origin, name).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	chosen, alsoChosen, unused, ungranted := originalID("chosen.txt"), originalID("also-chosen.txt"), originalID("unused.txt"), originalID("ungranted.txt")
	grant := newID()
	post := func(ids []string) int {
		t.Helper()
		form := url.Values{"id": {grant}, "attachment": ids}
		req := httptest.NewRequest(http.MethodPost, "/api/tasks/"+f.parent+"/share-operator-reference", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		w := httptest.NewRecorder()
		f.s.Handler(nil).ServeHTTP(w, req)
		return w.Code
	}
	if got := post([]string{chosen, newID()}); got < 400 {
		t.Fatalf("partial batch accepted: %d", got)
	}
	waitProjectPlanCount(t, f.s, 0, "SELECT count(*) FROM attachment_shares WHERE message_id=?", grant)
	for _, ids := range [][]string{{chosen, unused, alsoChosen}, {unused, alsoChosen, chosen}} {
		if got := post(ids); got != http.StatusAccepted {
			t.Fatalf("share or idempotent retry: %d", got)
		}
	}
	waitProjectPlanCount(t, f.s, 3, "SELECT count(*) FROM attachment_shares WHERE message_id=?", grant)
	waitProjectPlanCount(t, f.s, 1, `SELECT count(*) FROM backlog_stall_preparation_turns turn JOIN jobs j ON j.id=turn.job_id
		WHERE turn.snapshot_id=? AND j.rowid>(SELECT rowid FROM jobs WHERE id=?)`, f.snapshot, prior.ID)
	plan := claimBacklogStep(t, f.s, runtimeapi.BacklogPlanKind)
	if len(plan.Request.BacklogPlan.References) != 3 || !slices.ContainsFunc(plan.Request.BacklogPlan.References, func(ref runtimeapi.BacklogReference) bool {
		return ref.ID == chosen && ref.Name == "chosen.txt" && ref.Bytes == len(contents)
	}) || slices.ContainsFunc(plan.Request.Context, func(message runtimeapi.Message) bool { return len(message.Attachments) != 0 }) {
		t.Fatalf("expected metadata only for the three scoped originals: %+v", plan.Request.BacklogPlan.References)
	}
	proposal := runtimeapi.Action{Type: runtimeapi.BacklogPlanPreparationAction, Project: "alpha", BacklogIssueID: stalledFirstIssue,
		BacklogIssueRevision: "r1", BacklogDisposition: "ready", Recipient: f.first, Title: "Use the supplied production input",
		Body: "Assemble the bounded fixture from only the explicitly selected source."}
	for _, ids := range [][]string{{ungranted}, {chosen, chosen}} {
		bad := proposal
		bad.ReferenceIDs = ids
		if err := f.s.write(func(tx *sql.Tx) error {
			return f.s.applyResult(tx, plan, runtimeapi.Result{Actions: []runtimeapi.Action{bad}}, nil)
		}); err == nil {
			t.Fatalf("unoffered or duplicate references accepted: %v", ids)
		}
	}
	proposal.ReferenceIDs = []string{chosen, alsoChosen}
	completeBacklogStep(t, f.s, plan, runtimeapi.Result{Actions: []runtimeapi.Action{proposal}})
	worker := claimBacklogStep(t, f.s, "work")
	waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM worker_reference_inputs WHERE source_id=? AND attachment_id=? AND po_job_id=?", worker.Source, chosen, plan.ID)
	waitProjectPlanCount(t, f.s, 2, "SELECT count(*) FROM worker_reference_inputs WHERE source_id=?", worker.Source)
	if revoke {
		if _, err := f.s.db.Exec("DELETE FROM attachment_shares WHERE message_id=? AND attachment_id=?", grant, chosen); err != nil {
			t.Fatal(err)
		}
	}
	var callbackEntered bool
	if err := f.s.runJob(t.Context(), fastHandoffTestRunner(func(ctx context.Context, req runtimeapi.Request) (runtimeapi.Result, error) {
		if err := runtimeapi.StartThroughGate(ctx, func() error {
			callbackEntered = true
			root := req.Scratch
			if withSource {
				if req.StandingSource == nil || req.Scratch != "" {
					return fmt.Errorf("standing source or empty scratch binding lost")
				}
				source, err := os.ReadFile(filepath.Join(req.StandingSource.Root, "program.txt"))
				if err != nil || string(source) != "pinned fixture program input\n" {
					return fmt.Errorf("pinned source missing or changed: %q, %v", source, err)
				}
				root = filepath.Join(f.s.dir, "scratch", req.ID)
			}
			for _, id := range []string{chosen, alsoChosen} {
				path := filepath.Join(root, "references", id)
				data, err := os.ReadFile(path)
				if err != nil || string(data) != contents {
					return fmt.Errorf("selected source missing or changed: %q, %v", data, err)
				}
				info, err := os.Stat(path)
				if err != nil || withSource && info.Mode().Perm()&0222 != 0 {
					return fmt.Errorf("standing reference is not read-only: %v", err)
				}
			}
			if _, err := os.Stat(filepath.Join(root, "references", unused)); !os.IsNotExist(err) || req.Workspace == f.fencedWorkspace {
				return fmt.Errorf("unselected source or old workspace reached worker: %v", err)
			}
			return nil
		}); err != nil {
			return runtimeapi.Result{}, err
		}
		runtimeapi.NotifyStart(ctx)
		return runtimeapi.Result{Text: "Used the exact selected material in a clean workspace."}, nil
	}), worker); err != nil {
		t.Fatal(err)
	}
	if revoke {
		if callbackEntered {
			t.Fatal("worker started after the source grant was removed")
		}
		waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM jobs WHERE id=? AND diagnostic LIKE 'Worker reference unavailable before launch; %'", worker.ID)
		return
	}
	waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM jobs WHERE id=? AND status='completed' AND COALESCE(diagnostic,'')=''", worker.ID)
	waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM jobs WHERE id=? AND status='uncertain'", f.fencedWorkerJob)
}

func registerReferenceFixtureStandingSource(t *testing.T, f stalledBackboneFixture) {
	t.Helper()
	const repository = "https://example.test/fixture/source"
	checkout, revision := standingGitFixture(t, repository)
	authority, operation := newID(), newID()
	if err := f.s.write(func(tx *sql.Tx) error {
		return addMessage(tx, authority, operator, root, "operator", "Pin this exact fixture source read-only.", "", "")
	}); err != nil {
		t.Fatal(err)
	}
	form := url.Values{"id": {operation}, "authority": {authority}, "snapshot": {f.snapshot}, "repository": {repository}, "revision": {revision}, "checkout": {checkout}}
	req := httptest.NewRequest(http.MethodPost, "/api/projects/alpha/backlog-source", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w := httptest.NewRecorder()
	f.s.Handler(nil).ServeHTTP(w, req)
	if w.Code != http.StatusAccepted {
		t.Fatalf("standing source registration: %d %s", w.Code, w.Body)
	}
	var root string
	if err := f.s.db.QueryRow("SELECT source_root FROM standing_backlog_sources WHERE id=?", operation).Scan(&root); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := discardStandingSource(filepath.Dir(root)); err != nil {
			t.Error(err)
		}
	})
}
