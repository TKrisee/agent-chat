package server

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/TKrisee/agent-chat/internal/store"
)

func TestFolderEndpointListsOnlyVisibleRealDirectories(t *testing.T) {
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS == "windows" {
		t.Setenv("USERPROFILE", home)
	} else {
		t.Setenv("HOME", home)
	}
	for _, sub := range []string{"zeta", "alpha/subdir", ".private"} {
		if err := os.MkdirAll(filepath.Join(home, filepath.FromSlash(sub)), 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(home, "ordinary.txt"), []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(home, "linked")
	linkAvailable := os.Symlink(filepath.Join(home, "alpha"), link) == nil
	if !linkAvailable && runtime.GOOS != "windows" {
		t.Fatal("could not create fixture symlink")
	}
	host := "127.0.0.1:61000"
	origin := "http://" + host
	database, err := store.Open(filepath.Join(t.TempDir(), "test.sqlite3"))
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	server, err := New(database, host, fstest.MapFS{}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	launch := launchURL(t, server)
	bootstrap := httptest.NewRequest(http.MethodPost, origin+"/api/session", nil)
	bootstrap.Header.Set("Origin", origin)
	bootstrap.Header.Set("Authorization", "Bearer "+strings.TrimPrefix(launch.Fragment, "t="))
	signedIn := httptest.NewRecorder()
	server.ServeHTTP(signedIn, bootstrap)
	cookies := signedIn.Result().Cookies()
	if signedIn.Code != http.StatusOK || len(cookies) != 1 {
		t.Fatal("folder fixture failed to authenticate")
	}
	fetch := func(method, path, requestOrigin, site string, authenticated bool) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, origin+"/api/folders?path="+url.QueryEscape(path), nil)
		if requestOrigin != "" {
			req.Header.Set("Origin", requestOrigin)
		}
		req.Header.Set("Sec-Fetch-Site", site)
		if authenticated {
			req.AddCookie(cookies[0])
		}
		res := httptest.NewRecorder()
		server.ServeHTTP(res, req)
		return res
	}
	check := func(res *httptest.ResponseRecorder, path string, names ...string) {
		t.Helper()
		var result folderListing
		if res.Code != http.StatusOK || json.Unmarshal(res.Body.Bytes(), &result) != nil ||
			result.Home != home || result.Path != path || result.Parent != filepath.Dir(path) || len(result.Dirs) != len(names) {
			t.Fatalf("unexpected folder response: %d %s", res.Code, res.Body)
		}
		for i, name := range names {
			if result.Dirs[i] != (folderEntry{Name: name, Path: filepath.Join(path, name)}) {
				t.Fatalf("directory %d: %+v", i, result.Dirs[i])
			}
		}
	}
	check(fetch(http.MethodGet, "", "", "same-origin", true), home, "alpha", "zeta")
	check(fetch(http.MethodGet, "~/alpha", origin, "", true), filepath.Join(home, "alpha"), "subdir")
	check(fetch(http.MethodGet, filepath.Join(home, "zeta"), origin, "", true), filepath.Join(home, "zeta"))

	for _, tc := range []struct {
		method, path, origin, site string
		signedIn                   bool
		want                       int
	}{
		{http.MethodGet, home, origin, "", false, http.StatusUnauthorized},
		{http.MethodGet, home, "https://foreign.invalid", "cross-site", true, http.StatusForbidden},
		{http.MethodGet, home, "", "same-site", true, http.StatusForbidden},
		{http.MethodPost, home, origin, "", true, http.StatusMethodNotAllowed},
		{http.MethodGet, "relative", origin, "", true, http.StatusBadRequest},
		{http.MethodGet, filepath.Join(home, ".private"), origin, "", true, http.StatusNotFound},
		{http.MethodGet, filepath.Join(home, "ordinary.txt"), origin, "", true, http.StatusNotFound},
		{http.MethodGet, filepath.Join(home, "missing"), origin, "", true, http.StatusNotFound},
	} {
		if res := fetch(tc.method, tc.path, tc.origin, tc.site, tc.signedIn); res.Code != tc.want {
			t.Errorf("%s %q returned %d, want %d", tc.method, tc.path, res.Code, tc.want)
		}
	}
	if linkAvailable {
		if res := fetch(http.MethodGet, filepath.Join(link, "subdir"), origin, "", true); res.Code != http.StatusNotFound {
			t.Fatalf("folder listing traversed a symbolic link: %d", res.Code)
		}
	}
}
