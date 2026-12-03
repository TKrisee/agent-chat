package service

import (
	"archive/tar"
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func TestCandidateSourceArchiveSkipsCommitMetadataAndRejectsLinks(t *testing.T) {
	for _, linked := range []bool{false, true} {
		var fixture bytes.Buffer
		writer := tar.NewWriter(&fixture)
		if err := writer.WriteHeader(&tar.Header{Name: "pax_global_header", Typeflag: tar.TypeXGlobalHeader,
			PAXRecords: map[string]string{"comment": "pinned Git commit"}}); err != nil {
			t.Fatal(err)
		}
		path := "source.txt"
		content := "exact selected source"
		if err := writer.WriteHeader(&tar.Header{Name: path, Typeflag: tar.TypeReg, Mode: 0644, Size: int64(len(content))}); err != nil {
			t.Fatal(err)
		}
		if _, err := writer.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
		if linked {
			if err := writer.WriteHeader(&tar.Header{Name: "old-workspace", Typeflag: tar.TypeSymlink, Linkname: "../outside"}); err != nil {
				t.Fatal(err)
			}
		}
		if err := writer.Close(); err != nil {
			t.Fatal(err)
		}
		output := filepath.Join(t.TempDir(), "source")
		err := unpackLocalCandidateSource(output, tar.NewReader(&fixture))
		if linked {
			if err == nil {
				t.Fatal("source export accepted a symbolic link")
			}
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		got, err := os.ReadFile(filepath.Join(output, path))
		if err != nil || string(got) != content {
			t.Fatalf("pinned file differs: %v", err)
		}
		if _, err = os.Lstat(filepath.Join(output, "pax_global_header")); !os.IsNotExist(err) {
			t.Fatalf("commit metadata materialized: %v", err)
		}
	}
}
