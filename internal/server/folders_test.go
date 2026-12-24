package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"testing"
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
	server := newHandler(t, openStore(t, nil), "127.0.0.1:61000")
	origin := server.origin
	cookie := signIn(t, server)
	fetch := func(path, requestOrigin, site string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, origin+"/api/folders?path="+url.QueryEscape(path), nil)
		if requestOrigin != "" {
			req.Header.Set("Origin", requestOrigin)
		}
		req.Header.Set("Sec-Fetch-Site", site)
		req.AddCookie(cookie)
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
	check(fetch("", "", "same-origin"), home, "alpha", "zeta")
	check(fetch("~/alpha", origin, ""), filepath.Join(home, "alpha"), "subdir")
	check(fetch(filepath.Join(home, "zeta"), origin, ""), filepath.Join(home, "zeta"))

	for _, tc := range []struct {
		path, origin, site string
		want               int
	}{
		{home, "https://foreign.invalid", "cross-site", http.StatusForbidden},
		{home, "", "same-site", http.StatusForbidden},
		{"relative", origin, "", http.StatusBadRequest},
		{filepath.Join(home, ".private"), origin, "", http.StatusNotFound},
		{filepath.Join(home, "ordinary.txt"), origin, "", http.StatusNotFound},
		{filepath.Join(home, "missing"), origin, "", http.StatusNotFound},
	} {
		if res := fetch(tc.path, tc.origin, tc.site); res.Code != tc.want {
			t.Errorf("%q returned %d, want %d", tc.path, res.Code, tc.want)
		}
	}
	if linkAvailable {
		if res := fetch(filepath.Join(link, "subdir"), origin, ""); res.Code != http.StatusNotFound {
			t.Fatalf("folder listing traversed a symbolic link: %d", res.Code)
		}
	}
}
