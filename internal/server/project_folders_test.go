package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/TKrisee/slop-machine/internal/store"
)

func TestProjectFoldersAddAndRemoveMembers(t *testing.T) {
	db := openStore(t, nil)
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
	project, _, err := db.CreateProject(ctx, "", store.ProjectInput{Name: "Shop", Folder: shop})
	if err != nil {
		t.Fatal(err)
	}
	otherProject, _, err := db.CreateProject(ctx, "", store.ProjectInput{Name: "Other", Folder: other})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.SaveProjectState(ctx, otherProject.ID, nil, []byte(`{"Repository":{"CommonDir":"/git/other"},"Done":true}`), nil); err != nil {
		t.Fatal(err)
	}

	handler := newHandler(t, db, "127.0.0.1:8412")
	cookie := signIn(t, handler)
	call := func(path, body string, status int, want string) *httptest.ResponseRecorder {
		t.Helper()
		out := apiCall(t, handler, cookie, "POST", path, body, status)
		if !strings.Contains(out.Body.String(), want) {
			t.Fatalf("POST %s %s: got %s, want it to contain %q", path, body, out.Body.String(), want)
		}
		return out
	}
	add := func(path string) string {
		return `{"projectId":"` + project.ID + `","path":` + strconv.Quote(path) + `}`
	}
	call("/api/project/folders", add(billing), 503, "agent runs")

	commons := map[string]string{shop: "/git/shop", billing: "/git/billing", other: "/git/other"}
	alias := dir("billing-alias")
	commons[alias] = "/git/billing"
	otherAlias := dir("other-worktree")
	commons[otherAlias] = "/git/other"
	nested := dir("billing/packages/core")
	commons[nested] = "/git/core"
	handler.InspectFolder = func(_ context.Context, path string) (string, string, error) {
		common, ok := commons[path]
		if !ok {
			return "", "", errors.New("not a repository")
		}
		return path, common, nil
	}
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

	snapshot, err := db.Snapshot(ctx)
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
	if err := db.SetProjectProgress(ctx, project.ID, store.ProjectProgress{Status: "running", StatusText: "Working"}); err != nil {
		t.Fatal(err)
	}
	call("/api/project/folders/remove", remove(folders[1].ID), 409, "no milestone is running")
	if err := db.SetProjectProgress(ctx, project.ID, store.ProjectProgress{Status: "done", StatusText: "Delivered"}); err != nil {
		t.Fatal(err)
	}
	if err := db.SetProjectProgress(ctx, project.ID, store.ProjectProgress{Status: "paused", StatusText: "Paused"}); err != nil {
		t.Fatal(err)
	}
	call("/api/project/folders/remove", remove(folders[1].ID), 409, "no milestone is running")
	if err := db.SetProjectProgress(ctx, project.ID, store.ProjectProgress{Status: "done", StatusText: "Delivered"}); err != nil {
		t.Fatal(err)
	}
	if err := db.SaveProjectState(ctx, project.ID, nil, []byte(`{"Done":true,"Delivery":{}}`), nil); err != nil {
		t.Fatal(err)
	}
	call("/api/project/folders/remove", remove(folders[1].ID), 409, "no milestone is running")
	if err := db.SaveProjectState(ctx, project.ID, nil, []byte(`{"Done":true}`), nil); err != nil {
		t.Fatal(err)
	}
	removed := call("/api/project/folders/remove", remove(folders[1].ID), 200, "")
	if body := removed.Body.String(); !strings.Contains(body, strconv.Quote(folders[0].Path)) || strings.Contains(body, strconv.Quote(folders[1].Path)) {
		t.Fatalf("the removed folder is still listed, or the main folder is not: %s", body)
	}
	call("/api/project/folders/remove", remove(folders[1].ID), 404, "")
}
