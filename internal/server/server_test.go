package server

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/TKrisee/agent-chat/internal/store"
)

func testServer(t *testing.T) (*Server, *httptest.Server) {
	t.Helper()
	database, err := store.Open(filepath.Join(t.TempDir(), "test.sqlite3"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	handler, err := New(database, listener.Addr().String(), fstest.MapFS{
		"index.html": {Data: []byte("<h1>Agent Chat</h1>")},
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		_ = listener.Close()
		t.Fatal(err)
	}
	httpServer := &httptest.Server{Listener: listener, Config: &http.Server{Handler: handler}}
	httpServer.Start()
	t.Cleanup(httpServer.Close)
	return handler, httpServer
}

func request(t *testing.T, client *http.Client, method, uri, origin, bearer, body string, cookie *http.Cookie) *http.Response {
	t.Helper()
	var payload io.Reader
	if body != "" {
		payload = strings.NewReader(body)
	}
	req, err := http.NewRequest(method, uri, payload)
	if err != nil {
		t.Fatal(err)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	if cookie != nil {
		req.AddCookie(cookie)
	}
	response, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	return response
}

func readBody(t *testing.T, response *http.Response, status int) string {
	t.Helper()
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	if response.StatusCode != status {
		t.Fatalf("got status %d, want %d: %s", response.StatusCode, status, body)
	}
	return string(body)
}

func readJSON[T any](t *testing.T, response *http.Response) T {
	t.Helper()
	var data T
	if err := json.Unmarshal([]byte(readBody(t, response, http.StatusOK)), &data); err != nil {
		t.Fatal(err)
	}
	return data
}

func TestBootstrapIsSingleUseAndCookieOnly(t *testing.T) {
	handler, host := testServer(t)
	client := host.Client()
	launch := launchURL(t, handler)
	token := strings.TrimPrefix(launch.Fragment, "t=")
	if len(token) != 64 || launch.RawQuery != "" {
		t.Fatal("launch token must be in the fragment")
	}
	if page := readBody(t, request(t, client, "GET", host.URL+"/", "", "", "", nil), 200); !strings.Contains(page, "Agent Chat") {
		t.Fatalf("static UI missing: %s", page)
	}
	readBody(t, request(t, client, "GET", host.URL+"/api/snapshot", "", token, "", nil), 401)
	readBody(t, request(t, client, "POST", host.URL+"/api/session", "http://other.invalid", token, "", nil), 403)

	wrongHost := httptest.NewRequest("GET", "http://other.invalid/api/snapshot", nil)
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, wrongHost)
	if recorder.Code != http.StatusForbidden {
		t.Fatalf("unexpected Host response %d", recorder.Code)
	}
	response := request(t, client, "POST", host.URL+"/api/session", host.URL, token, "", nil)
	cookies := response.Cookies()
	readBody(t, response, 200)
	if len(cookies) != 1 || !cookies[0].HttpOnly || cookies[0].Path != "/api" || cookies[0].SameSite != http.SameSiteStrictMode {
		t.Fatalf("unexpected session cookie attributes: %v", cookies)
	}
	readBody(t, request(t, client, "POST", host.URL+"/api/session", host.URL, token, "", nil), 401)
	readBody(t, request(t, client, "POST", host.URL+"/api/send", "", "", `{"clientId":"probe"}`, cookies[0]), 403)
	readBody(t, request(t, client, "GET", host.URL+"/api/snapshot", "", "", "", cookies[0]), 200)

	fresh := strings.TrimPrefix(launchURL(t, handler).Fragment, "t=")
	if fresh == token {
		t.Fatal("relaunched session reused the consumed bootstrap")
	}
	second := request(t, client, "POST", host.URL+"/api/session", host.URL, fresh, "", cookies[0])
	if len(second.Cookies()) != 0 {
		t.Fatal("valid relaunch unexpectedly rotated the session")
	}
	readBody(t, second, 200)
	readBody(t, request(t, client, "GET", host.URL+"/api/snapshot", "", "", "", cookies[0]), 200)
	readBody(t, request(t, client, "POST", host.URL+"/api/session", host.URL, fresh, "", nil), 401)

}

func launchURL(t *testing.T, handler *Server) *url.URL {
	t.Helper()
	address, err := handler.LaunchURL()
	if err != nil {
		t.Fatal(err)
	}
	launch, err := url.Parse(address)
	if err != nil {
		t.Fatal(err)
	}
	return launch
}

func TestChatSendReplayAndLiveEvents(t *testing.T) {
	handler, host := testServer(t)
	client := host.Client()
	launch := launchURL(t, handler)
	session := request(t, client, "POST", host.URL+"/api/session", host.URL, strings.TrimPrefix(launch.Fragment, "t="), "", nil)
	cookie := session.Cookies()[0]
	readBody(t, session, 200)

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	streamRequest, err := http.NewRequestWithContext(ctx, "GET", host.URL+"/api/events?since=0", nil)
	if err != nil {
		t.Fatal(err)
	}
	streamRequest.AddCookie(cookie)
	stream, err := client.Do(streamRequest)
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Body.Close()
	scanner := bufio.NewScanner(stream.Body)
	if !scanner.Scan() || scanner.Text() != ": connected" {
		t.Fatalf("stream did not connect: %s", scanner.Text())
	}

	type sendResponse struct {
		OK      bool          `json:"ok"`
		Message store.Message `json:"message"`
	}
	const endpoint = "/api/send"
	const text = "Hello from the test"
	const first = `{"clientId":"same","channelId":"shop","text":"Hello from the test","ping":false,"attachmentIds":[]}`
	const retry = `{"clientId":"same","channelId":"shop","text":"Retry payload must not replace the first","ping":false,"attachmentIds":[]}`
	message := readJSON[sendResponse](t, request(t, client, "POST", host.URL+endpoint, host.URL, "", first, cookie))
	duplicate := readJSON[sendResponse](t, request(t, client, "POST", host.URL+endpoint, host.URL, "", retry, cookie))
	if !message.OK || !duplicate.OK || message.Message.ID == "" ||
		message.Message.ID != duplicate.Message.ID || message.Message.Text != text || duplicate.Message.Text != text {
		t.Fatalf("unexpected send/retry return: %+v and %+v", message, duplicate)
	}
	for scanner.Scan() && scanner.Text() != "event: message.created" {
	}
	if scanner.Text() != "event: message.created" || !scanner.Scan() {
		t.Fatalf("live event missing: %q, scanner error: %v", scanner.Text(), scanner.Err())
	}
	var eventMessage store.Message
	if err := json.Unmarshal([]byte(strings.TrimPrefix(scanner.Text(), "data: ")), &eventMessage); err != nil || eventMessage.ID != message.Message.ID {
		t.Fatalf("unexpected live message: %+v, %v", eventMessage, err)
	}
	snapshot := readJSON[store.Snapshot](t, request(t, client, "GET", host.URL+"/api/snapshot", "", "", "", cookie))
	if messages := snapshot.Messages[store.ShopID]; len(messages) != 1 || messages[0].ID != message.Message.ID {
		t.Fatalf("snapshot did not contain exactly the original message: %+v", messages)
	}
	type messagePage struct {
		Messages []store.Message `json:"messages"`
	}
	history := readJSON[messagePage](t, request(t, client, "GET", host.URL+"/api/messages?channel=shop", "", "", "", cookie))
	if len(history.Messages) != 1 || history.Messages[0].ID != message.Message.ID {
		t.Fatalf("message history mismatch: %+v", history)
	}

	replay, err := http.NewRequestWithContext(ctx, "GET", host.URL+"/api/events?since=999999", nil)
	if err != nil {
		t.Fatal(err)
	}
	replay.AddCookie(cookie)
	replay.Header.Set("Last-Event-ID", "0")
	replayed, err := client.Do(replay)
	if err != nil {
		t.Fatal(err)
	}
	replayScanner := bufio.NewScanner(replayed.Body)
	for replayScanner.Scan() && replayScanner.Text() != "event: message.created" {
	}
	replayed.Body.Close()
	if replayScanner.Text() != "event: message.created" {
		t.Fatalf("event not replayed with Last-Event-ID: %s", replayScanner.Text())
	}

	resyncURL := fmt.Sprintf("%s/api/events?since=%d", host.URL, 999999)
	resync := readBody(t, request(t, client, "GET", resyncURL, "", "", "", cookie), 200)
	if resync != "event: resync\ndata: {}\n\n" {
		t.Fatalf("unexpected resync frame %q", resync)
	}
}
