package server

import (
	"context"
	"strings"
	"testing"

	"github.com/TKrisee/slop-machine/internal/store"
)

func TestTheCustomersFolderIsUpdatedFromThePage(t *testing.T) {
	t.Parallel()
	db := openStore(t, nil)
	project, _, err := db.CreateProject(t.Context(), "", store.ProjectInput{Name: "Fixture", Folder: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	s := newHandler(t, db, "127.0.0.1:8412")
	cookie := signIn(t, s)
	s.FolderBehind = func(string) int { return 3 }
	s.UpdateFolder = func(_ context.Context, id string, anyway bool, seen []string) (store.FolderUpdate, error) {
		if id != project.ID {
			return store.FolderUpdate{}, store.ErrNotFound
		}
		if !anyway || len(seen) != 1 {
			return store.FolderUpdate{Files: []string{"notes.txt"}}, nil
		}
		return store.FolderUpdate{Note: "Updated."}, nil
	}
	if out := apiCall(t, s, cookie, "GET", "/api/snapshot", "", 200); !strings.Contains(out.Body.String(), `"folderBehind":3`) {
		t.Fatal("the page doesn't learn what the folder lacks")
	}
	apiCall(t, s, cookie, "POST", "/api/project/folder", `{"projectId":"unknown"}`, 404)
	for body, want := range map[string]string{`"anyway":false`: `"files":["notes.txt"]`, `"anyway":true,"files":["notes.txt"]`: `"note":"Updated."`} {
		if out := apiCall(t, s, cookie, "POST", "/api/project/folder", `{"projectId":"`+project.ID+`",`+body+`}`, 200); !strings.Contains(out.Body.String(), want) {
			t.Fatalf("%s: %s", body, out.Body.String())
		}
	}
	if _, err := db.QueueProjectRemoval(t.Context(), project.ID, "remove"); err != nil {
		t.Fatal(err)
	}
	apiCall(t, s, cookie, "POST", "/api/project/folder", `{"projectId":"`+project.ID+`"}`, 409)
}

// Only a folder that a message of the app's own names can be opened.
func TestAFolderInTheChatOpens(t *testing.T) {
	t.Parallel()
	db := openStore(t, nil)
	folder := t.TempDir()
	_, channel, err := db.CreateProject(t.Context(), "", store.ProjectInput{Name: "Fixture", Folder: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	send := func(folder string) string {
		message, err := db.SendAppMessage(t.Context(), store.AppMessageInput{ChannelID: channel.ID, Text: "Finished", Folder: folder})
		if err != nil {
			t.Fatal(err)
		}
		return "/api/messages/" + message.ID + "/folder"
	}
	s := newHandler(t, db, "127.0.0.1:8412")
	cookie := signIn(t, s)
	opened := ""
	s.OpenFolder = func(_ context.Context, path string) error { opened = path; return nil }
	apiCall(t, s, cookie, "POST", send(""), "{}", 404)
	apiCall(t, s, cookie, "POST", send(folder+"/gone"), "{}", 409)
	if opened != "" {
		t.Fatalf("opened %q", opened)
	}
	apiCall(t, s, cookie, "POST", send(folder), "{}", 200)
	if opened != folder {
		t.Fatalf("opened %q", opened)
	}
}
