package service

import (
	"database/sql"
	"os"
	"path/filepath"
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
