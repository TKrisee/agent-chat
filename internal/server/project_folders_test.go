package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/TKrisee/agent-chat/internal/store"
)

func TestProjectFoldersAddAndRemoveMembers(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "folders.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := t.Context()
	herd := t.TempDir()
	dir := func(name string) string {
		path := filepath.Join(herd, name)
		if err := os.MkdirAll(path, 0700); err != nil {
			t.Fatal(err)
		}
		return path
	}
	shop, billing, other := dir("shop"), dir("billing"), dir("other")
	project, _, err := db.CreateProject(ctx, store.OperatorID, store.ProjectInput{Name: "Shop", Folder: shop})
	if err != nil {
		t.Fatal(err)
	}
	otherProject, _, err := db.CreateProject(ctx, store.OperatorID, store.ProjectInput{Name: "Other", Folder: other})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.SaveProjectState(ctx, otherProject.ID, []byte(`{"Repository":{"CommonDir":"/git/other"},"Done":true}`)); err != nil {
		t.Fatal(err)
	}

	const host = "127.0.0.1:8412"
	handler, err := New(db, host, fstest.MapFS{}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	var cookie *http.Cookie
	call := func(path, body string, status int, want string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest("POST", "http://"+host+path, strings.NewReader(body))
		req.Header.Set("Origin", "http://"+host)
		req.Header.Set("Content-Type", "application/json")
		if path == "/api/session" {
			req.Header.Set("Authorization", "Bearer "+strings.TrimPrefix(launchURL(t, handler).Fragment, "t="))
		}
		if cookie != nil {
			req.AddCookie(cookie)
		}
		out := httptest.NewRecorder()
		handler.ServeHTTP(out, req)
		if out.Code != status || !strings.Contains(out.Body.String(), want) {
			t.Fatalf("POST %s %s: got %d %s, want %d containing %q", path, body, out.Code, out.Body.String(), status, want)
		}
		return out
	}
	cookie = call("/api/session", "", 200, "").Result().Cookies()[0]
	add := func(path string) string { return `{"projectId":"` + project.ID + `","path":"` + path + `"}` }
	call("/api/project/folders", add(billing), 503, "agent runs")

	commons := map[string]string{shop: "/git/shop", billing: "/git/billing", other: "/git/other"}
	alias := dir("billing-alias")
	commons[alias] = "/git/billing"
	otherAlias := dir("other-worktree")
	commons[otherAlias] = "/git/other"
	nested := dir("billing/packages/core")
	commons[nested] = "/git/core"
	handler.SetFolderInspector(func(_ context.Context, path string) (string, string, error) {
		common, ok := commons[path]
		if !ok {
			return "", "", errors.New("not a repository")
		}
		return path, common, nil
	})
	added := call("/api/project/folders", add(billing), 200, `"folders"`)
	var view struct{ Project store.Project }
	if err := json.Unmarshal(added.Body.Bytes(), &view); err != nil {
		t.Fatal(err)
	}
	folders := view.Project.Folders
	if len(folders) != 2 || folders[0].ID != store.MainFolderID || folders[0].Path != shop || folders[1].Name != "billing" || folders[1].Path != billing {
		t.Fatalf("unexpected members: %+v", folders)
	}
	if strings.Contains(added.Body.String(), "/git/") {
		t.Fatal("common directories reached the browser")
	}
	call("/api/project/folders", add(billing), 400, "already in the project")
	call("/api/project/folders", add(alias), 400, "same repository")
	call("/api/project/folders", add(nested), 400, "nested")
	call("/api/project/folders", add(other), 409, "Other")
	call("/api/project/folders", add(otherAlias), 409, "Other")
	call("/api/project/folders", add(dir("plain")), 400, "Git repository")
	call("/api/project/folders", add("relative/path"), 400, "")

	snapshot, err := db.Snapshot(ctx, store.OperatorID)
	if err != nil {
		t.Fatal(err)
	}
	for _, listed := range snapshot.Projects {
		if listed.ID == project.ID && len(listed.Folders) != 2 {
			t.Fatalf("snapshot lost members: %+v", listed.Folders)
		}
	}

	remove := func(id string) string { return `{"projectId":"` + project.ID + `","folderId":"` + id + `"}` }
	call("/api/project/folders/remove", remove(store.MainFolderID), 400, "main folder")
	if err := db.SetProjectProgress(ctx, store.OperatorID, project.ID, store.ProjectProgress{Status: "running", StatusText: "Working"}); err != nil {
		t.Fatal(err)
	}
	call("/api/project/folders/remove", remove(folders[1].ID), 409, "no milestone is running")
	if err := db.SetProjectProgress(ctx, store.OperatorID, project.ID, store.ProjectProgress{Status: "done", StatusText: "Delivered"}); err != nil {
		t.Fatal(err)
	}
	if err := db.SetProjectProgress(ctx, store.OperatorID, project.ID, store.ProjectProgress{Status: "paused", StatusText: "Paused"}); err != nil {
		t.Fatal(err)
	}
	call("/api/project/folders/remove", remove(folders[1].ID), 409, "no milestone is running")
	if err := db.SetProjectProgress(ctx, store.OperatorID, project.ID, store.ProjectProgress{Status: "done", StatusText: "Delivered"}); err != nil {
		t.Fatal(err)
	}
	if err := db.SaveProjectState(ctx, project.ID, []byte(`{"Done":true,"MultiDelivery":{}}`)); err != nil {
		t.Fatal(err)
	}
	call("/api/project/folders/remove", remove(folders[1].ID), 409, "no milestone is running")
	if err := db.SaveProjectState(ctx, project.ID, []byte(`{"Done":true}`)); err != nil {
		t.Fatal(err)
	}
	removed := call("/api/project/folders/remove", remove(folders[1].ID), 200, "")
	if strings.Contains(removed.Body.String(), `"folders"`) {
		t.Fatal("a single-folder project still lists members")
	}
	call("/api/project/folders/remove", remove(folders[1].ID), 404, "")
}
