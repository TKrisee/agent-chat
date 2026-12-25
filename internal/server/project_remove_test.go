package server

import (
	"context"
	"strings"
	"testing"

	"github.com/TKrisee/slop-machine/internal/store"
)

func TestRemoveProjectQueuesOnlyAKnownProject(t *testing.T) {
	db := openStore(t, nil)
	project, _, err := db.CreateProject(t.Context(), "", store.ProjectInput{Name: "Fixture", Folder: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	s := newHandler(t, db, "127.0.0.1:8412")
	cookie := signIn(t, s)
	s.RemoveProject = func(ctx context.Context, id string) error {
		_, err := db.QueueProjectRemoval(ctx, id, "remove")
		return err
	}
	apiCall(t, s, cookie, "POST", "/api/project/remove", `{"projectId":"unknown"}`, 404)
	if out := apiCall(t, s, cookie, "POST", "/api/project/remove", `{"projectId":"`+project.ID+`"}`, 200); !strings.Contains(out.Body.String(), `"ok":true`) {
		t.Fatalf("remove a project: %s", out.Body.String())
	}
	if pending, err := db.ProjectRemovalPending(t.Context(), project.ID); err != nil || !pending {
		t.Fatalf("the removal is not queued: %v", err)
	}
}
