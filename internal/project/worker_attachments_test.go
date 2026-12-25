package project

import (
	"crypto/sha256"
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

// Only the exact files the runner confirmed attach, and only valid images.
func TestGeneratedImagesAreTheConfirmedFiles(t *testing.T) {
	t.Parallel()
	dir, path, pngData := t.TempDir(), "art/one.png", imageFixturePNG(t)
	if err := errors.Join(os.Mkdir(filepath.Join(dir, "art"), 0o700), os.WriteFile(filepath.Join(dir, path), pngData, 0o600)); err != nil {
		t.Fatal(err)
	}
	confirmed := map[string][32]byte{path: sha256.Sum256(pngData)}
	for _, title := range []string{"Preview", "Lantern v1.2", "../unsafe.png"} {
		if got, err := loadGeneratedImages(dir, []workerAttachment{{RelativePath: path, DisplayName: title}}, confirmed); err != nil || len(got) != 1 {
			t.Errorf("confirmed image with display name %q: %v", title, err)
		}
	}
	moved := map[string][32]byte{"generated_images/source.png": sha256.Sum256(pngData)}
	for _, unconfirmed := range []map[string][32]byte{{}, moved, {path: sha256.Sum256([]byte("other"))}} {
		if _, err := loadGeneratedImages(dir, []workerAttachment{{RelativePath: path}}, unconfirmed); err == nil {
			t.Errorf("allowed an image the runner did not confirm: %v", unconfirmed)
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
	if err := e.operatorImage(ctx, nil, msg, imageRequest{Prompt: msg.Text}); err == nil {
		t.Fatal("storage failure was silently treated as success")
	}
	if _, err := os.Stat(r.generatedRoot); !os.IsNotExist(err) {
		t.Fatalf("the image workspace was left behind: %v", err)
	}
	if pending, err := db.PendingProjectInputs(ctx); err != nil || len(pending) != 1 {
		t.Fatalf("failed delivery was consumed: %v %v", pending, err)
	}
}
