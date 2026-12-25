package server

import (
	"bytes"
	"image"
	"image/png"
	"testing"

	"github.com/TKrisee/slop-machine/internal/store"
)

func TestWorkerImageHTTP(t *testing.T) {
	handler, host := testServer(t)
	var pngData bytes.Buffer
	if err := png.Encode(&pngData, image.NewRGBA(image.Rect(0, 0, 2, 2))); err != nil {
		t.Fatal(err)
	}
	img, err := store.NewWorkerImage("concept.png", pngData.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	msg, err := handler.Store.SendWorkerImages(t.Context(), store.WorkerImageInput{
		ChannelID: store.ShopID, ClientID: "result", Author: store.Author{Kind: "worker", ID: "worker:image", Name: "Image worker"},
		Images: []store.WorkerImage{img},
	})
	if err != nil || len(msg.Attachments) != 1 {
		t.Fatalf("worker result: %+v %v", msg, err)
	}
	a := msg.Attachments[0]
	if a.Kind != "image" || a.MIME != "image/png" || a.URL != "/api/attachments/"+a.ID {
		t.Fatalf("metadata: %+v", a)
	}
	resp := request(t, host.Client(), "GET", host.URL+a.URL, host.URL, "", "", signIn(t, handler))
	if got := readBody(t, resp, 200); got != pngData.String() || resp.Header.Get("Content-Type") != "image/png" {
		t.Fatalf("download: %s, %d bytes", resp.Header.Get("Content-Type"), len(got))
	}
}
