package project

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/TKrisee/slop-machine/internal/runner"
	"github.com/TKrisee/slop-machine/internal/store"
)

func TestOperatorImageBlockerUsesSafeGuidance(t *testing.T) {
	t.Parallel()
	const private = "/private/fixture"
	for _, tc := range []struct {
		err  error
		want string
	}{
		{fmt.Errorf("%s: %w", private, runner.ErrImageStaging), "permission"},
		{&modelOutcomeError{Outcome: runner.OutcomeFailed, Detail: runner.ErrImageArtifact.Error()}, "generated_images"},
		{&modelOutcomeError{Outcome: runner.OutcomeFailed, Detail: runner.ErrImageArtifact.Error() + private}, "model settings"},
	} {
		if got := operatorImageBlocker(tc.err); !strings.Contains(got, tc.want) || strings.Contains(got, private) {
			t.Errorf("unexpected operator notice %q", got)
		}
	}
}

// Every picture in the worker's own folder counts, generated or drawn, and
// nothing else does.
func TestPicturesComeFromTheWorkersFolder(t *testing.T) {
	t.Parallel()
	dir, outside := t.TempDir(), filepath.Join(t.TempDir(), "other.png")
	if err := errors.Join(os.Mkdir(filepath.Join(dir, "art"), 0o700), os.WriteFile(filepath.Join(dir, "art/one.png"), imageFixturePNG(t), 0o600),
		os.WriteFile(outside, imageFixturePNG(t), 0o600), os.WriteFile(filepath.Join(dir, "text.png"), []byte("no picture"), 0o600)); err != nil {
		t.Fatal(err)
	}
	for _, title := range []string{"Preview", "Lantern v1.2", "../unsafe.png"} {
		if got, err := loadPictures(dir, []workerAttachment{{"art/one.png", title}}); err != nil || len(got) != 1 {
			t.Errorf("picture with display name %q: %v", title, err)
		}
	}
	for _, path := range []string{outside, "../" + filepath.Base(filepath.Dir(outside)) + "/other.png", "text.png", "missing.png"} {
		if _, err := loadPictures(dir, []workerAttachment{{RelativePath: path}}); err == nil {
			t.Errorf("took %s", path)
		}
	}
}

func TestOperatorImageStorageFailureKeepsRequestAndCleansWorkspace(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "failed.sqlite3")
	db, err := store.Open(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	e := newEngine(Config{Skills: noSkills(t), Store: db, ContextDir: t.TempDir()})
	r := setImageTestRunner(t, e, false, false)
	msg, err := db.Send(ctx, store.SendInput{ClientID: "generate", ChannelID: store.ShopID, Text: "Draw a red tile."})
	if err != nil {
		t.Fatal(err)
	}
	control, err := sql.Open("sqlite3", path)
	if err != nil {
		t.Fatal(err)
	}
	defer control.Close()
	if _, err := control.Exec(`CREATE TRIGGER reject_attachment BEFORE INSERT ON attachments
BEGIN SELECT RAISE(ABORT,'synthetic storage failure'); END`); err != nil {
		t.Fatal(err)
	}
	if err := e.operatorImage(ctx, msg, imageRequest{Prompt: msg.Text}); err == nil {
		t.Fatal("storage failure was silently treated as success")
	}
	if _, err := os.Stat(r.generatedRoot); !os.IsNotExist(err) {
		t.Fatalf("the image workspace was left behind: %v", err)
	}
	if pending, err := db.PendingProjectInputs(ctx); err != nil || len(pending) != 1 {
		t.Fatalf("failed delivery was consumed: %v %v", pending, err)
	}
}
