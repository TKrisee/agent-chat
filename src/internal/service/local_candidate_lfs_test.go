package service

import (
	"archive/tar"
	"bytes"
	"crypto/sha1"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCandidateSourceLFSOptInVerifiesAndSharesOnlyStagedBytes(t *testing.T) {
	const payload = "locally retained artwork bytes"
	oid := fmt.Sprintf("%x", sha256.Sum256([]byte(payload)))
	pointer := fmt.Sprintf("%soid sha256:%s\nsize %d\n", candidateLFSPointerVersion, oid, len(payload))
	temp := t.TempDir()
	temp, err := filepath.EvalSymlinks(temp)
	if err != nil {
		t.Fatal(err)
	}
	cache := filepath.Join(temp, "objects")
	object := filepath.Join(cache, oid[:2], oid[2:4], oid)
	if err := os.MkdirAll(filepath.Dir(object), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(object, []byte(payload), 0600); err != nil {
		t.Fatal(err)
	}
	makeArchive := func() *tar.Reader {
		var fixture bytes.Buffer
		writer := tar.NewWriter(&fixture)
		for _, name := range []string{"original.png", "another.png"} {
			if err := writer.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeReg, Size: int64(len(pointer))}); err != nil {
				t.Fatal(err)
			}
			if _, err := writer.Write([]byte(pointer)); err != nil {
				t.Fatal(err)
			}
		}
		if err := writer.Close(); err != nil {
			t.Fatal(err)
		}
		return tar.NewReader(&fixture)
	}

	unhydrated := filepath.Join(temp, "legacy")
	if err := unpackLocalCandidateSource(unhydrated, makeArchive()); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(filepath.Join(unhydrated, "original.png")); err != nil || string(got) != pointer {
		t.Fatal("ordinary source export must keep its exact Git pointer")
	}

	export := func(name string, maximum int64) error {
		lfs := &candidateLFS{path: cache, hydrated: map[string]string{}}
		defer lfs.close()
		budget := candidateSourceBudget{remaining: maximum}
		blob := fmt.Sprintf("%x", sha1.Sum([]byte(fmt.Sprintf("blob %d\x00%s", len(pointer), pointer))))
		return unpackLocalCandidateTree(filepath.Join(temp, name), makeArchive(), lfs, &budget,
			map[string]string{"original.png": blob, "another.png": blob})
	}
	if err := export("under-budget", int64(2*len(payload)-1)); err == nil {
		t.Fatal("repeat files evaded the expanded byte budget")
	}
	if err := export("valid", int64(2*len(payload))); err != nil {
		t.Fatal(err)
	}
	first, second := filepath.Join(temp, "valid", "original.png"), filepath.Join(temp, "valid", "another.png")
	got, err := os.ReadFile(first)
	if err != nil || string(got) != payload {
		t.Fatalf("hydrated bytes differ: %v", err)
	}
	a, err := os.Stat(first)
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.Stat(second)
	if err != nil {
		t.Fatal(err)
	}
	c, err := os.Stat(object)
	if err != nil || !os.SameFile(a, b) || os.SameFile(a, c) {
		t.Fatal("verified duplicates must share a staged inode only")
	}
	if err := os.WriteFile(object, []byte(strings.Repeat("x", len(payload))), 0600); err != nil {
		t.Fatal(err)
	}
	if err := export("corrupt", int64(2*len(payload))); err == nil || !strings.Contains(err.Error(), "SHA-256") {
		t.Fatalf("same-size corrupt object: %v", err)
	}
	if err := os.Remove(object); err != nil {
		t.Fatal(err)
	}
	if err := export("missing", int64(2*len(payload))); err == nil || !strings.Contains(err.Error(), "missing") {
		t.Fatalf("missing object: %v", err)
	}
	outside := filepath.Join(temp, "outside")
	if err := os.WriteFile(outside, []byte(payload), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, object); err != nil {
		t.Fatal(err)
	}
	if err := export("linked", int64(2*len(payload))); err == nil || !strings.Contains(err.Error(), "linked") {
		t.Fatalf("linked object: %v", err)
	}
}

func TestCandidateSourceGitlinksRequireExactExplicitOneLevelPin(t *testing.T) {
	pin := strings.Repeat("a", 40)
	other := strings.Repeat("b", 40)
	tree := "100644 blob " + other + "\tPackages/manifest.json\x00160000 commit " + pin + "\tAssets/Optional\x00"
	if _, err := validateHydratedCandidateTree(strings.NewReader(tree), nil); err == nil || !strings.Contains(err.Error(), pin) {
		t.Fatalf("unselected Git link was not reported: %v", err)
	}
	if _, err := validateHydratedCandidateTree(strings.NewReader(tree), map[string]string{"Assets/Optional": other}); err == nil {
		t.Fatal("module accepted a revision differing from its parent link")
	}
	if files, err := validateHydratedCandidateTree(strings.NewReader(tree), map[string]string{"Assets/Optional": pin}); err != nil || len(files) != 1 || files["Packages/manifest.json"] != other {
		t.Fatalf("exact module and ordinary paths rejected: %v", err)
	}
	if _, err := validateHydratedCandidateTree(strings.NewReader("100644 blob "+other+"\tREADME.md\x00"), map[string]string{"Assets/Optional": pin}); err == nil {
		t.Fatal("module was supplied without being included by selected source paths")
	}
}
