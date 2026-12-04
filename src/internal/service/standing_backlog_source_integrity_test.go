package service

import (
	"database/sql"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestStandingSourceAuthorityAndPostExportIntegrity(t *testing.T) {
	const repository = "https://example.test/fixture/source"
	f := newStalledBackboneFixture(t)
	checkout, revision := standingGitFixture(t, repository)
	authority := newID()
	if err := f.s.write(func(tx *sql.Tx) error {
		return addMessage(tx, authority, operator, root, "operator", "Approved read-only source fixture.", "", "")
	}); err != nil {
		t.Fatal(err)
	}
	in := standingSourceRequest{project: "other-project", snapshot: f.snapshot, authority: authority}
	if err := f.s.write(func(tx *sql.Tx) error {
		_, _, _, err := standingSourceAuthority(tx, in)
		return err
	}); err != errConflict {
		t.Fatalf("cross-project source authority = %v", err)
	}
	if runtime.GOOS != "darwin" {
		t.Run("unsupported host rejects registration", func(t *testing.T) {
			form := url.Values{
				"id": {newID()}, "authority": {authority}, "snapshot": {f.snapshot},
				"repository": {repository}, "revision": {revision}, "checkout": {checkout},
			}
			req := httptest.NewRequest(http.MethodPost, "/api/projects/alpha/backlog-source", strings.NewReader(form.Encode()))
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			response := httptest.NewRecorder()
			f.s.Handler(nil).ServeHTTP(response, req)
			if response.Code != http.StatusConflict || !strings.Contains(response.Body.String(), "cannot isolate a standing read-only source") {
				t.Fatalf("unsupported source registration did not fail closed: %d %q", response.Code, response.Body.String())
			}
			var added int
			if err := f.s.db.QueryRow("SELECT count(*) FROM standing_backlog_sources").Scan(&added); err != nil || added != 0 {
				t.Fatalf("unsupported host registered source: count=%d err=%v", added, err)
			}
		})
		return
	}
	if _, err := f.s.exportStandingSource(t.Context(), checkout, repository, strings.Repeat("b", 40)); err == nil {
		t.Fatal("an unrelated revision matched acquired main")
	}
	files, err := f.s.exportStandingSource(t.Context(), checkout, repository, revision)
	if err != nil {
		t.Fatal(err)
	}
	defer discardStandingSource(filepath.Dir(files.root))
	commitObject := filepath.Join(checkout, ".git", "objects", revision[:2], revision[2:])
	if err := os.Remove(commitObject); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.exportStandingSource(t.Context(), checkout, repository, revision); err == nil {
		t.Fatal("acquired main without its commit object was exported")
	}
	if err := os.WriteFile(commitObject, []byte("damaged loose object"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.exportStandingSource(t.Context(), checkout, repository, revision); err == nil {
		t.Fatal("acquired main with a damaged commit was exported")
	}
	current := standingBacklogSource{root: files.root, Revision: revision, ManifestSHA256: files.manifest, count: files.count, total: files.total}
	if err := f.s.verifyStandingSourceFiles(current); err != nil {
		t.Fatal(err)
	}
	name := filepath.Join(files.root, "program.txt")
	if err := os.Chmod(name, 0600); err != nil {
		t.Fatal(err)
	}
	if err := f.s.verifyStandingSourceFiles(current); err == nil {
		t.Fatal("writable input passed the pre-launch source check")
	}
	body, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	body[0] ^= 0x20
	if err := os.WriteFile(name, body, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(name, 0400); err != nil {
		t.Fatal(err)
	}
	if err := f.s.verifyStandingSourceFiles(current); err == nil {
		t.Fatal("tampered same-length read-only input passed the pre-launch source check")
	}
}
