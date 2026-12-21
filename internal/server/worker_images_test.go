package server

import (
	"bytes"
	"image"
	"image/png"
	"strings"
	"testing"

	"github.com/TKrisee/agent-chat/internal/store"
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
	msg, err := handler.store.SendWorkerImages(t.Context(), store.OperatorID, store.WorkerImageInput{
		ChannelID: store.ShopID, ClientID: "result", Author: store.Author{Kind: "worker", ID: "worker:image", Name: "Image worker"},
		Images: []store.WorkerImage{img},
	})
	if err != nil || len(msg.Attachments) != 1 {
		t.Fatalf("worker result: %+v %v", msg, err)
	}
	a := msg.Attachments[0].(store.Attachment)
	if a.Kind != "image" || a.MIME != "image/png" || a.URL != "/api/attachments/"+a.ID {
		t.Fatalf("metadata: %+v", a)
	}
	client := host.Client()
	readBody(t, request(t, client, "GET", host.URL+a.URL, host.URL, "", "", nil), 401)
	token := strings.TrimPrefix(launchURL(t, handler).Fragment, "t=")
	session := request(t, client, "POST", host.URL+"/api/session", host.URL, token, "", nil)
	readBody(t, session, 200)
	resp := request(t, client, "GET", host.URL+a.URL, host.URL, "", "", session.Cookies()[0])
	if got := readBody(t, resp, 200); got != pngData.String() || resp.Header.Get("Content-Type") != "image/png" {
		t.Fatalf("download: %s, %d bytes", resp.Header.Get("Content-Type"), len(got))
	}
}
