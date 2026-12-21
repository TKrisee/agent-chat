package store

import (
	"bytes"
	"encoding/base64"
	"errors"
	"image"
	"image/jpeg"
	"image/png"
	"path/filepath"
	"testing"
)

func testWorkerPNG(t *testing.T) []byte {
	t.Helper()
	var data bytes.Buffer
	if err := png.Encode(&data, image.NewRGBA(image.Rect(0, 0, 2, 2))); err != nil {
		t.Fatal(err)
	}
	return data.Bytes()
}

func TestWorkerImageValidation(t *testing.T) {
	var jpg bytes.Buffer
	if err := jpeg.Encode(&jpg, image.NewRGBA(image.Rect(0, 0, 2, 2)), nil); err != nil {
		t.Fatal(err)
	}
	webp, err := base64.StdEncoding.DecodeString("UklGRiIAAABXRUJQVlA4IBYAAAAwAQCdASoBAAEADsD+JaQAA3AAAAAA")
	if err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string][]byte{"ok.png": testWorkerPNG(t), "ok.jpg": jpg.Bytes(), "ok.webp": webp} {
		if _, err := NewWorkerImage(name, data); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	pngData := testWorkerPNG(t)
	var oversized bytes.Buffer
	if err := png.Encode(&oversized, image.NewGray(image.Rect(0, 0, 8193, 1))); err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string][]byte{
		"../escape.png": pngData, "wrong.jpg": pngData, "fake.png": []byte("no"), "truncated.png": pngData[:len(pngData)-8],
		"oversized.png": oversized.Bytes(),
	} {
		if _, err := NewWorkerImage(name, data); !errors.Is(err, ErrInvalid) {
			t.Errorf("accepted %s", name)
		}
	}
}

func TestWorkerImageAtomicDelivery(t *testing.T) {
	ctx := t.Context()
	st := openStore(t, filepath.Join(t.TempDir(), "worker.sqlite3"))
	defer st.Close()
	source, err := st.Send(ctx, OperatorID, SendInput{ChannelID: ShopID, ClientID: "ask", Text: "Make an image."})
	if err != nil {
		t.Fatal(err)
	}
	raw := testWorkerPNG(t)
	img, err := NewWorkerImage("art.png", raw)
	if err != nil {
		t.Fatal(err)
	}
	author := Author{Kind: "worker", ID: "worker:image", Name: "Image worker", Provider: "codex"}
	input := WorkerImageInput{ChannelID: ShopID, ClientID: "result", Author: author, SourceID: source.ID, Images: []WorkerImage{img, {}}}
	if _, err := st.SendWorkerImages(ctx, OperatorID, input); !errors.Is(err, ErrInvalid) {
		t.Fatalf("invalid second image accepted: %v", err)
	}
	var count int
	if err := st.db.QueryRow("SELECT count(*) FROM attachments").Scan(&count); err != nil || count != 0 {
		t.Fatalf("partial attachment: %d %v", count, err)
	}
	if pending, err := st.PendingProjectInputs(ctx); err != nil || len(pending) != 1 {
		t.Fatalf("lost pending input: %v %v", pending, err)
	}
	if pending, err := st.PendingImageRequest(ctx, OperatorID, ShopID, source.ID); err != nil || !pending {
		t.Fatalf("delivery cannot be retried: %v %v", pending, err)
	}
	input.Images = input.Images[:1]
	msg, err := st.SendWorkerImages(ctx, OperatorID, input)
	if err != nil || len(msg.Attachments) != 1 {
		t.Fatalf("delivery: %+v %v", msg, err)
	}
	if pending, err := st.PendingProjectInputs(ctx); err != nil || len(pending) != 0 {
		t.Fatalf("input not consumed: %v %v", pending, err)
	}
	if pending, err := st.PendingImageRequest(ctx, OperatorID, ShopID, source.ID); err != nil || pending {
		t.Fatalf("delivered image would regenerate: %v %v", pending, err)
	}
	a := msg.Attachments[0].(Attachment)
	again, err := st.SendWorkerImages(ctx, OperatorID, input)
	if err != nil || again.ID != msg.ID || len(again.Attachments) != 1 || again.Attachments[0] != a {
		t.Fatalf("replay: %+v %v", again, err)
	}
	events, err := st.Events(ctx, OperatorID, msg.Seq-1, 10)
	if err != nil || len(events) != 2 || events[0].Type != "message.created" || !bytes.Contains(events[0].Data, []byte(a.URL)) {
		t.Fatalf("events: %+v %v", events, err)
	}
	if _, _, err := st.AttachmentContent(ctx, "other", a.ID); !errors.Is(err, ErrNotFound) {
		t.Fatal("foreign principal could read attachment")
	}

	project, channel, err := st.CreateProject(ctx, OperatorID, ProjectInput{Name: "Art", Folder: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	input.ChannelID, input.SourceID = channel.ID, ""
	if _, err := st.SendWorkerImages(ctx, OperatorID, input); err != nil {
		t.Fatal(err)
	}
	id := ProjectPartID(project.ID, 1, "art")
	if err := st.SaveProjectPlan(ctx, OperatorID, project.ID, ProjectPlan{
		Revision: 1, Milestone: 1, Milestones: []Milestone{{Index: 1, Title: "Concept", State: "current"}},
		Parts: []Part{{ID: id, ProjectID: project.ID, Title: "Art", Status: "queued", Milestone: 1, CheckCommand: "go test ./...", MaxTries: 3}},
	}); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := st.SendPartMessage(ctx, OperatorID, PartMessageInput{ProjectID: project.ID, PartID: id, ClientID: "preview", Author: author, Text: "Preview", Images: input.Images}); err != nil {
			t.Fatal(err)
		}
	}
	page, err := st.ListAttachments(ctx, OperatorID, project.ID, 0, 10)
	if err != nil || len(page.Attachments) != 2 || page.Attachments[0].ChannelID != "thread:"+id {
		t.Fatalf("project previews: %+v %v", page, err)
	}
	if _, got, err := st.AttachmentContent(ctx, OperatorID, page.Attachments[0].ID); err != nil || !bytes.Equal(got, raw) {
		t.Fatalf("thread bytes: %v", err)
	}
}
