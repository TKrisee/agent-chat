package server

import (
	"archive/zip"
	"bytes"
	"io"
	"testing"

	"github.com/TKrisee/slop-machine/internal/store"
)

// A collection is one archive with the files under the names it gives them.
func TestACollectionIsOneDownload(t *testing.T) {
	t.Parallel()
	ctx, db := t.Context(), openStore(t, nil)
	project, _, err := db.CreateProject(ctx, "", store.ProjectInput{Name: "Fixture", Folder: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	lead := store.Member{ID: "lead:" + project.ID, ProjectID: project.ID, Name: "Lead", Kind: "lead"}
	if err := db.UpdateMember(ctx, lead); err != nil {
		t.Fatal(err)
	}
	file, err := store.NewWorkerAttachment("a.txt", []byte("one"))
	if err != nil {
		t.Fatal(err)
	}
	sent, _, err := db.Post(ctx, store.ChatPost{ProjectID: project.ID, From: lead.ID, Text: "Here.", Files: []store.WorkerAttachment{file}})
	if err != nil {
		t.Fatal(err)
	}
	id := sent.Attachments[0].ID
	collected, _, err := db.Post(ctx, store.ChatPost{ProjectID: project.ID, From: lead.ID, Text: "All of it.", Collection: []store.Attachment{{ID: id, Name: "Doors.txt"}, {ID: id, Name: "Doors.txt"}}})
	if err != nil {
		t.Fatal(err)
	}
	s := newHandler(t, db, "127.0.0.1:8412")
	cookie := signIn(t, s)
	apiCall(t, s, cookie, "GET", "/api/messages/"+sent.ID+"/collection", "", 404)
	body := apiCall(t, s, cookie, "GET", "/api/messages/"+collected.ID+"/collection", "", 200).Body.Bytes()
	archive, err := zip.NewReader(bytes.NewReader(body), int64(len(body)))
	if err != nil || len(archive.File) != 2 || archive.File[0].Name != "01 Doors.txt" || archive.File[1].Name != "02 Doors.txt" {
		t.Fatalf("the archive: %+v %v", archive, err)
	}
	part, err := archive.File[1].Open()
	if err != nil {
		t.Fatal(err)
	}
	if data, err := io.ReadAll(part); err != nil || string(data) != "one" {
		t.Fatalf("the file holds %q: %v", data, err)
	}
}
