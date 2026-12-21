package project

import (
	"bytes"
	"crypto/sha256"
	"database/sql"
	"fmt"
	"image"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/TKrisee/agent-chat/internal/runner"
	"github.com/TKrisee/agent-chat/internal/store"
)

func TestOperatorImageBlockerUsesSafeGuidance(t *testing.T) {
	const private = "/private/fixture"
	for _, tc := range []struct {
		err  error
		want string
	}{
		{fmt.Errorf("%s: %w", private, runner.ErrImageVersion), runner.MinimumCodexVersion + " or later"},
		{fmt.Errorf("%s: %w", private, runner.ErrImageStaging), "permission"},
		{&modelOutcomeError{Outcome: runner.OutcomeFailed, Detail: runner.ErrImageArtifact.Error()}, "generated_images"},
		{&modelOutcomeError{Outcome: runner.OutcomeFailed, Detail: runner.ErrImageArtifact.Error() + private}, "model settings"},
	} {
		if got := operatorImageBlocker(tc.err); !strings.Contains(got, tc.want) || strings.Contains(got, private) {
			t.Errorf("unexpected operator notice %q", got)
		}
	}
}

func TestWorkerAttachmentsPinAndVerify(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "worker")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	tree, err := workerAttachmentRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	var pngData bytes.Buffer
	must(png.Encode(&pngData, image.NewRGBA(image.Rect(0, 0, 1, 1))))
	path := "art/one.png"
	must(os.Mkdir(filepath.Join(dir, "art"), 0700))
	must(os.WriteFile(filepath.Join(dir, path), pngData.Bytes(), 0600))
	must(os.Symlink("art", filepath.Join(dir, "linked")))
	must(os.Symlink(path, filepath.Join(dir, "link.png")))
	must(os.WriteFile(filepath.Join(dir, ".secret.png"), pngData.Bytes(), 0600))
	must(syscall.Mkfifo(filepath.Join(dir, "pipe.png"), 0600))
	must(os.WriteFile(filepath.Join(dir, "oversize.png"), nil, 0600))
	must(os.Truncate(filepath.Join(dir, "oversize.png"), store.MaxAttachmentBytes+1))
	external := filepath.Join(t.TempDir(), "external.png")
	must(os.WriteFile(external, pngData.Bytes(), 0600))
	must(os.Link(external, filepath.Join(dir, "hard.png")))
	item := workerAttachment{RelativePath: path, DisplayName: "Preview"}
	digests := map[string][32]byte{"generated_images/source.png": sha256.Sum256(pngData.Bytes())}
	got, err := loadWorkerAttachments(t.Context(), tree, []workerAttachment{item}, []string{path}, digests)
	if err != nil || len(got) != 1 {
		t.Fatalf("valid moved image: %v %v", len(got), err)
	}
	native := map[string][32]byte{path: sha256.Sum256(pngData.Bytes())}
	for _, title := range []string{"Lantern v1.2", "../unsafe.png"} {
		if _, err := loadWorkerAttachments(t.Context(), tree, []workerAttachment{{RelativePath: path, DisplayName: title}}, []string{path}, native); err != nil {
			t.Errorf("verified basename fallback: %v", err)
		}
	}
	for _, bad := range []string{"linked/one.png", "link.png", "hard.png", "pipe.png", "oversize.png", ".secret.png", "../one.png", external, "art/../art/one.png", "art//one.png", "art\\one.png"} {
		if _, err := loadWorkerAttachments(t.Context(), tree, []workerAttachment{{RelativePath: bad}}, []string{bad}); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
	for name, items := range map[string][]workerAttachment{
		"duplicate": {item, item}, "display": {{RelativePath: path, DisplayName: "../one.png"}}, "too many": make([]workerAttachment, store.MaxAttachments+1),
	} {
		if _, err := loadWorkerAttachments(t.Context(), tree, items, []string{path}); err == nil {
			t.Errorf("accepted %s", name)
		}
	}
	if _, err := loadWorkerAttachments(t.Context(), tree, []workerAttachment{item}, nil); err == nil {
		t.Error("allowed unrelated file")
	}
	if _, err := loadWorkerAttachments(t.Context(), tree, []workerAttachment{item}, []string{path}, map[string][32]byte{}); err == nil {
		t.Error("allowed unverified bytes")
	}
	must(os.Rename(dir, dir+"-old"))
	must(os.MkdirAll(filepath.Join(dir, "art"), 0700))
	must(os.WriteFile(filepath.Join(dir, path), pngData.Bytes(), 0600))
	if _, err := loadWorkerAttachments(t.Context(), tree, []workerAttachment{item}, []string{path}); err == nil {
		t.Error("allowed stale directory")
	}
}

func TestOperatorImageRetainsVerifiedFileOnAttachmentFailure(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "failed.sqlite3")
	db, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	e := &Engine{cfg: Config{Store: db, ContextDir: t.TempDir()}}
	r := setImageTestRunner(t, e, false, false)
	msg, err := db.Send(ctx, store.OperatorID, store.SendInput{ClientID: "generate", ChannelID: store.ShopID, Text: "Draw a red tile."})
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
	data, err := os.ReadFile(filepath.Join(r.generatedRoot, "generated_images", "tile.png"))
	if err != nil || !bytes.Equal(data, r.data) {
		t.Fatalf("lost verified output: %v", err)
	}
	if pending, err := db.PendingImageRequest(ctx, store.OperatorID, store.ShopID, msg.ID); err != nil || !pending {
		t.Fatalf("failed delivery was consumed: %v %v", pending, err)
	}
}
