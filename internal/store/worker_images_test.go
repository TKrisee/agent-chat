package store

import (
	"bytes"
	"encoding/base64"
	"errors"
	"image"
	"image/jpeg"
	"image/png"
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
		picture, err := NewWorkerImage(name, data)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		data, err := picture.PNG()
		if _, format, decodeErr := image.DecodeConfig(bytes.NewReader(data)); err != nil || decodeErr != nil || format != "png" {
			t.Errorf("%s as a PNG: %s %v %v", name, format, err, decodeErr)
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
	st := newStore(t)
	source, err := st.Send(ctx, SendInput{ChannelID: ShopID, ClientID: "ask", Text: "Make an image."})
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
	if _, err := st.SendWorkerImages(ctx, input); err == nil {
		t.Fatal("invalid second image accepted")
	}
	var count int
	if err := st.db.QueryRow("SELECT count(*) FROM attachments").Scan(&count); err != nil || count != 0 {
		t.Fatalf("partial attachment: %d %v", count, err)
	}
	if pending, err := st.PendingProjectInputs(ctx); err != nil || len(pending) != 1 {
		t.Fatalf("lost pending input: %v %v", pending, err)
	}
	input.Images = input.Images[:1]
	msg, err := st.SendWorkerImages(ctx, input)
	if err != nil || len(msg.Attachments) != 1 {
		t.Fatalf("delivery: %+v %v", msg, err)
	}
	if pending, err := st.PendingProjectInputs(ctx); err != nil || len(pending) != 0 {
		t.Fatalf("input not consumed: %v %v", pending, err)
	}
	a := msg.Attachments[0]
	again, err := st.SendWorkerImages(ctx, input)
	if err != nil || again.ID != msg.ID || len(again.Attachments) != 1 || again.Attachments[0] != a {
		t.Fatalf("replay: %+v %v", again, err)
	}
	events, err := st.Events(ctx, msg.Seq-1, 10)
	if err != nil || len(events) != 2 || events[0].Type != "message.created" || !bytes.Contains(events[0].Data, []byte(a.URL)) {
		t.Fatalf("events: %+v %v", events, err)
	}

	project, channel := newProject(t, st, "Art")
	input.ChannelID, input.SourceID = channel.ID, ""
	if _, err := st.SendWorkerImages(ctx, input); err != nil {
		t.Fatal(err)
	}
	// What agents attach to their messages is listed with it.
	worker := Member{ID: "worker:art", ProjectID: project.ID, Name: "Worker 1", Kind: "worker"}
	if err := st.UpdateMember(ctx, worker); err != nil {
		t.Fatal(err)
	}
	doc := []byte("# Repository roadmap\n")
	picture, err := NewWorkerAttachment("after.png", raw)
	if err != nil {
		t.Fatal(err)
	}
	file, err := NewWorkerAttachment("roadmap.md", doc)
	if err != nil {
		t.Fatal(err)
	}
	for _, post := range []ChatPost{{ClientID: "shown", Text: "Look.", Files: []WorkerAttachment{picture}}, {ClientID: "shown", Text: "Look.", Files: []WorkerAttachment{picture}},
		{Text: "The roadmap.", Files: []WorkerAttachment{file}}} {
		post.ProjectID, post.From = project.ID, worker.ID
		if posted, _, err := st.Post(ctx, post); err != nil || len(posted.Attachments) != 1 {
			t.Fatalf("a message lost its file: %+v %v", posted, err)
		}
	}
	page, err := st.ListAttachments(ctx, project.ID, false, 0, 10)
	if err != nil || page.Total != 1 || len(page.Attachments) != 1 || page.Attachments[0].ChannelID != channel.ID {
		t.Fatalf("the project's other files: %+v %v", page, err)
	}
	newest, err := st.ListAttachments(ctx, project.ID, true, 0, 1)
	if err != nil || newest.Total != 2 || len(newest.Attachments) != 1 || newest.Attachments[0].Kind != "image" {
		t.Fatalf("first page of pictures: %+v %v", newest, err)
	}
	if older, err := st.ListAttachments(ctx, project.ID, true, 1, 1); err != nil || older.Total != 2 || len(older.Attachments) != 1 ||
		older.Attachments[0].ID == newest.Attachments[0].ID {
		t.Fatalf("next page of pictures: %+v %v", older, err)
	}
	saved, got, err := st.AttachmentContent(ctx, page.Attachments[0].ID)
	if err != nil || saved.Name != "roadmap.md" || saved.Kind != "text" || saved.MIME != "text/plain; charset=utf-8" || !bytes.Equal(got, doc) {
		t.Fatalf("the attached file did not round-trip: %+v %v", saved, err)
	}
}
