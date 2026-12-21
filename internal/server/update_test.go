package server

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/TKrisee/agent-chat/internal/store"
	"github.com/TKrisee/agent-chat/internal/update"
)

type fakeUpdates struct{ checks int }

func (f *fakeUpdates) Status(context.Context) update.Status {
	return update.Status{State: "unchecked", Current: "v1.1.0"}
}

func (f *fakeUpdates) Check(context.Context) update.Status {
	f.checks++
	return update.Status{State: "available", Current: "v1.1.0", Latest: "v1.2.0", URL: "https://github.com/TKrisee/agent-chat/releases/tag/v1.2.0"}
}

func TestUpdateStatusAndCheck(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "update.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	const host = "127.0.0.1:8413"
	handler, err := New(db, host, fstest.MapFS{}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	var cookie *http.Cookie
	call := func(method, path string, status int, want string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, "http://"+host+path, nil)
		req.Header.Set("Origin", "http://"+host)
		if path == "/api/session" {
			req.Header.Set("Authorization", "Bearer "+strings.TrimPrefix(launchURL(t, handler).Fragment, "t="))
		}
		if cookie != nil {
			req.AddCookie(cookie)
		}
		out := httptest.NewRecorder()
		handler.ServeHTTP(out, req)
		if out.Code != status || !strings.Contains(out.Body.String(), want) {
			t.Fatalf("%s %s: got %d %s, want %d containing %q", method, path, out.Code, out.Body.String(), status, want)
		}
		return out
	}
	call("GET", "/api/update", 401, "launch URL")
	cookie = call("POST", "/api/session", 200, "").Result().Cookies()[0]
	call("GET", "/api/update", 200, `"state":"off"`)
	fake := &fakeUpdates{}
	handler.SetUpdateChecker(fake)
	call("GET", "/api/update", 200, `"state":"unchecked"`)
	call("POST", "/api/update", 405, "")
	call("POST", "/api/update/check", 200, `"latest":"v1.2.0"`)
	if fake.checks != 1 {
		t.Fatalf("checks = %d", fake.checks)
	}
}
