package platform

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestProgramsThatWriteInAFolderAreNamed(t *testing.T) {
	if _, err := exec.LookPath("lsof"); err != nil {
		t.Skip("no lsof")
	}
	folder := filepath.Join(t.TempDir(), "Játék ő")
	if err := os.Mkdir(folder, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(folder, "scene"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	open := func(flag int) func() {
		file, err := os.OpenFile(filepath.Join(folder, "scene"), flag, 0)
		if err != nil {
			t.Fatal(err)
		}
		return func() { file.Close() }
	}
	const someoneElse = -1 // the test counts as another program
	done := open(os.O_RDONLY)
	if got := programsWriting(t.Context(), []string{folder}, someoneElse); len(got) != 0 {
		t.Fatalf("a program that only reads is named: %q", got)
	}
	done()
	defer open(os.O_RDWR)()
	if got := programsWriting(t.Context(), []string{folder}, someoneElse); len(got) != 1 {
		t.Fatalf("named %q", got)
	}
	if got := ProgramsWriting(t.Context(), []string{folder}); len(got) != 0 {
		t.Fatalf("the app names itself: %q", got)
	}
	if got := programsWriting(t.Context(), []string{folder + "/other", filepath.Join(filepath.Dir(folder), "Játék")}, someoneElse); len(got) != 0 {
		t.Fatalf("named for another folder: %q", got)
	}
}
