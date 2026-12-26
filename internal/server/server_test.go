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
	"strconv"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/TKrisee/slop-machine/internal/credential"
	"github.com/TKrisee/slop-machine/internal/launch"
	"github.com/TKrisee/slop-machine/internal/skills"
	"github.com/TKrisee/slop-machine/internal/store"
	"github.com/TKrisee/slop-machine/internal/update"
)

func testServer(t *testing.T) (*Server, *httptest.Server) {
	t.Helper()
	database := openStore(t, nil)
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	config := testConfig(t, database, listener.Addr().String())
	config.Assets = fstest.MapFS{"index.html": {Data: []byte("<h1>Slop Machine</h1>")}}
	handler := New(config)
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
	if page := readBody(t, request(t, client, "GET", host.URL+"/", "", "", "", nil), 200); !strings.Contains(page, "Slop Machine") {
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
	if len(cookies) != 1 || !cookies[0].HttpOnly || cookies[0].Path != "/api" || cookies[0].SameSite != http.SameSiteStrictMode ||
		cookies[0].MaxAge != 0 || !cookies[0].Expires.IsZero() {
		t.Fatalf("unexpected session cookie attributes: %v", cookies)
	}
	readBody(t, request(t, client, "POST", host.URL+"/api/session", host.URL, token, "", nil), 401)
	readBody(t, request(t, client, "POST", host.URL+"/api/send", "", "", `{"clientId":"probe"}`, cookies[0]), 403)
	readBody(t, request(t, client, "GET", host.URL+"/api/snapshot", "", "", "", cookies[0]), 200)
	for _, forged := range []string{"not-a-session", strings.Repeat("0", 64), cookies[0].Value + "0"} {
		readBody(t, request(t, client, "GET", host.URL+"/api/snapshot", "", "", "", &http.Cookie{Name: sessionCookie, Value: forged}), 401)
	}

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

	for _, unknown := range []string{"/api", "/api/nothing", "/api/attachments/a/b"} {
		if body := readBody(t, request(t, client, "GET", host.URL+unknown, "", "", "", cookies[0]), 404); !strings.Contains(body, `"error":"Endpoint is not available"`) {
			t.Fatalf("%s: %s", unknown, body)
		}
	}
	wrongMethod := request(t, client, "GET", host.URL+"/api/send", "", "", "", cookies[0])
	if allow := wrongMethod.Header.Get("Allow"); allow != "POST" {
		t.Fatalf("Allow: %q", allow)
	}
	if body := readBody(t, wrongMethod, 405); !strings.Contains(body, `"ok":false`) {
		t.Fatalf("method error: %s", body)
	}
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

// testConfig serves db's app at host with no web files, a silent log, an
// update check that is off and no agent runs.
func testConfig(t *testing.T, db *store.Store, host string) Config {
	t.Helper()
	launches := launch.New()
	t.Cleanup(func() { _ = launches.Close() })
	oauth := NewMCPOAuth(db, "http://"+host)
	t.Cleanup(oauth.Close)
	_, port, _ := net.SplitHostPort(host)
	startPort, _ := strconv.Atoi(port)
	library, err := skills.Open(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	return Config{
		Store: db, Host: host, Assets: fstest.MapFS{}, Logger: slog.New(slog.NewTextHandler(io.Discard, nil)), StartPort: startPort,
		Updates: update.New("", func(context.Context) bool { return false }), Launches: launches,
		MCPOAuth: oauth, MCPProxy: http.NotFoundHandler(), Skills: library,
		RuntimeView: func(context.Context) store.RuntimeView { return store.RuntimeView{} },
		UsageView:   func(context.Context) []store.ProviderUsage { return nil },
	}
}

// openStore opens a fresh app database, with vault when it is set, that
// closes when the test ends.
func openStore(t *testing.T, vault *credential.Vault) *store.Store {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "app.sqlite"), vault)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// apiCall sends one request from the app's own origin, with body as JSON
// and cookie when they are set, and fails the test unless the answer has
// status.
func apiCall(t *testing.T, handler *Server, cookie *http.Cookie, method, path, body string, status int) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, handler.origin+path, strings.NewReader(body))
	req.Header.Set("Origin", handler.origin)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if cookie != nil {
		req.AddCookie(cookie)
	}
	out := httptest.NewRecorder()
	handler.ServeHTTP(out, req)
	if out.Code != status {
		t.Fatalf("%s %s %s: got %d %s, want %d", method, path, body, out.Code, out.Body.String(), status)
	}
	return out
}

// newHandler is the server of testConfig.
func newHandler(t *testing.T, db *store.Store, host string) *Server {
	t.Helper()
	return New(testConfig(t, db, host))
}

// signIn exchanges a fresh launch token for a browser session, as opening
// the launch URL does, and returns the session cookie.
func signIn(t *testing.T, handler *Server) *http.Cookie {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, handler.origin+"/api/session", nil)
	req.Header.Set("Origin", handler.origin)
	req.Header.Set("Authorization", "Bearer "+strings.TrimPrefix(launchURL(t, handler).Fragment, "t="))
	out := httptest.NewRecorder()
	handler.ServeHTTP(out, req)
	cookies := out.Result().Cookies()
	if out.Code != http.StatusOK || len(cookies) != 1 {
		t.Fatalf("sign-in: got %d with %d cookies: %s", out.Code, len(cookies), out.Body.String())
	}
	return cookies[0]
}

func TestChatSendReplayAndLiveEvents(t *testing.T) {
	handler, host := testServer(t)
	client := host.Client()
	cookie := signIn(t, handler)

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

func TestQuitEndsTheAppOnlyForItsOwnPage(t *testing.T) {
	s := newHandler(t, openStore(t, nil), "127.0.0.1:8412")
	quits := 0
	s.Quit = func() { quits++ }
	apiCall(t, s, nil, "POST", "/api/quit", "{}", 401)
	apiCall(t, s, signIn(t, s), "POST", "/api/quit", "{}", 200)
	if quits != 1 {
		t.Fatalf("quit %d times", quits)
	}
}
