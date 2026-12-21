package runner

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestCodexImageTransferAnchoredAndExclusive(t *testing.T) {
	var encoded bytes.Buffer
	if err := png.Encode(&encoded, image.NewRGBA(image.Rect(0, 0, 1, 1))); err != nil {
		t.Fatal(err)
	}
	pixels := encoded.Bytes()
	for _, test := range []string{"good", "file_id", "outside_hint", "wrong_item", "wrong_bytes", "symlink", "in_root_symlink", "hardlink", "no_overwrite", "destination_symlink", "stale_thread"} {
		t.Run(test, func(t *testing.T) {
			home, cwd := t.TempDir(), t.TempDir()
			scope, err := prepareImageScope(home, cwd)
			if err != nil {
				t.Fatal(err)
			}
			if err := scope.bindThread("thread-1"); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Lstat(filepath.Join(home, generatedImageDirectory)); !os.IsNotExist(err) {
				t.Fatal("reserving a worker modified the Codex home")
			}
			if err := os.MkdirAll(scope.sourcePath, 0700); err != nil {
				t.Fatal(err)
			}
			const name = "call-1.png"
			native := filepath.Join(scope.sourcePath, name)
			outside := filepath.Join(t.TempDir(), name)
			if err := os.WriteFile(outside, pixels, 0600); err != nil {
				t.Fatal(err)
			}
			item := imageItem{status: "completed", savedPath: native, inline: true, digest: sha256.Sum256(pixels)}
			switch test {
			case "file_id":
				item.inline, item.fileRef = false, true
			case "outside_hint":
				item.savedPath = outside
			case "wrong_item":
				item.savedPath = filepath.Join(scope.sourcePath, "neighbor.png")
			case "wrong_bytes":
				item.digest = [32]byte{}
			case "stale_thread":
				scope.sourceIdentity, err = os.Stat(scope.sourcePath)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.Rename(scope.sourcePath, scope.sourcePath+"-old"); err != nil {
					t.Fatal(err)
				}
				if err := os.Mkdir(scope.sourcePath, 0700); err != nil {
					t.Fatal(err)
				}
			}
			switch test {
			case "symlink":
				err = os.Symlink(outside, native)
			case "in_root_symlink":
				other := filepath.Join(scope.sourcePath, "neighbor.png")
				if err := os.WriteFile(other, pixels, 0600); err != nil {
					t.Fatal(err)
				}
				err = os.Symlink("neighbor.png", native)
			case "hardlink":
				err = os.Link(outside, native)
			default:
				err = os.WriteFile(native, pixels, 0600)
			}
			if err != nil {
				t.Fatal(err)
			}
			destDir := filepath.Join(cwd, generatedImageDirectory)
			if test == "no_overwrite" {
				if err := os.Mkdir(destDir, 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(destDir, name), []byte("unchanged"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if test == "destination_symlink" {
				if err := os.Symlink(filepath.Dir(outside), destDir); err != nil {
					t.Fatal(err)
				}
			}
			rel, sum, err := scope.transfer(cwd, "call-1", item)
			wantSuccess := test == "good" || test == "file_id"
			if wantSuccess != (err == nil) {
				t.Fatalf("unexpected transfer status: %v", err)
			}
			_, err = os.Lstat(native)
			wantNativeRemoved := wantSuccess || test == "no_overwrite" || test == "destination_symlink"
			if wantNativeRemoved != os.IsNotExist(err) {
				t.Fatal("source cleanup did not match provenance")
			}
			if wantSuccess {
				destination, err := os.ReadFile(filepath.Join(cwd, rel))
				if err != nil || !bytes.Equal(destination, pixels) || sum != sha256.Sum256(pixels) {
					t.Fatal("destination bytes or hash differ")
				}
			}
			if test == "no_overwrite" {
				dest, err := os.ReadFile(filepath.Join(destDir, name))
				if err != nil || string(dest) != "unchanged" {
					t.Fatal("existing destination was overwritten")
				}
			}
			if got, err := os.ReadFile(outside); err != nil || !bytes.Equal(got, pixels) {
				t.Fatal("outside file changed")
			}
		})
	}
}

func TestCodexImageFrameDropsInlineAndKeepsOrdinaryLimit(t *testing.T) {
	payload := []byte(strings.Repeat("x", maxFrame))
	message := map[string]any{"method": "item/completed", "params": map[string]any{
		"threadId": "thread-1", "turnId": "turn-1", "item": map[string]any{
			"id": "call-1", "type": "imageGeneration", "status": "completed", "result": base64.StdEncoding.EncodeToString(payload),
		},
	}}
	raw, err := json.Marshal(message)
	if err != nil {
		t.Fatal(err)
	}
	f, err := decodeFrame(raw)
	if err != nil || f.params != "" || !f.image.inline || f.image.digest != sha256.Sum256(payload) || f.turn != "turn-1" || f.thread != "thread-1" {
		t.Fatal("image frame did not retain only the scoped result evidence")
	}
	raw = bytes.Replace(raw, []byte(`"type":"imageGeneration"`), []byte(`"type":"commandExecution"`), 1)
	if _, err := decodeFrame(raw); err == nil {
		t.Fatal("oversized ordinary frame accepted")
	}
}

func TestUnsafeImageStagingDoesNotBlockOrdinaryCodexWorkers(t *testing.T) {
	for _, test := range []string{"symlink", "missing", "overlap"} {
		t.Run(test, func(t *testing.T) {
			home, cwd := t.TempDir(), t.TempDir()
			switch test {
			case "symlink":
				if err := os.Symlink(t.TempDir(), filepath.Join(home, generatedImageDirectory)); err != nil {
					t.Fatal(err)
				}
			case "missing":
				home = filepath.Join(home, "absent")
			case "overlap":
				cwd = home
			}
			t.Setenv("CODEX_HOME", home)
			t.Setenv("AGENTCHAT_FIXTURE_VERSION", "0.177.1")
			c, _ := startFixture(t, time.Second)
			options := SessionOptions{CWD: cwd, WritableRoot: cwd, Role: "worker"}
			ordinary := openFixture(t, c, options).(*session)
			if ordinary.images != nil {
				t.Fatal("unsafe staging enabled image generation")
			}
			if err := ordinary.Close(t.Context()); err != nil {
				t.Fatal(err)
			}
			options.Image = true
			if explicit, err := c.Open(t.Context(), options); err == nil || explicit != nil {
				t.Fatal("explicit image request bypassed staging preflight")
			}
		})
	}
}

func TestCodexImageTransferFailureRejectsCompletedTurn(t *testing.T) {
	turn := &Turn{
		session: &session{c: &Codex{stall: time.Second}, images: &imageScope{}},
		id:      "turn-1",
		ready:   true,
		events:  make(chan Event, 4),
		done:    make(chan struct{}),
	}
	turn.handleLocked(frame{method: "item/started", kind: "imageGeneration", turn: turn.id, item: "call-1", image: imageItem{status: "in_progress"}})
	turn.handleLocked(frame{method: "item/completed", kind: "imageGeneration", turn: turn.id, item: "call-1", image: imageItem{
		status: "completed", fileRef: true, savedPath: filepath.Join(t.TempDir(), "outside.png"),
	}})
	turn.handleLocked(frame{method: "turn/completed", turn: turn.id, status: "completed"})
	event := <-turn.events
	if event.Kind != EventEnd || event.Outcome != OutcomeFailed || event.Text != ErrImageArtifact.Error() || len(event.GeneratedImages) != 0 {
		t.Fatal("transfer failure did not produce a sanitized terminal failure")
	}
}

func TestCodexImageWorkerAcceptsNewerSupportedVersion(t *testing.T) {
	home, cwd := t.TempDir(), t.TempDir()
	t.Setenv("CODEX_HOME", home)
	t.Setenv("AGENTCHAT_FIXTURE_VERSION", "0.177.2")
	c, _ := startFixture(t, time.Second)
	options := SessionOptions{CWD: cwd, WritableRoot: cwd, Role: "worker", Image: true}
	channel := openFixture(t, c, options).(*session)
	defer channel.Close(t.Context())
	if channel.images == nil {
		t.Fatal("newer supported Codex worker did not bind verified staging")
	}
	if _, err := os.Lstat(filepath.Join(home, generatedImageDirectory)); !os.IsNotExist(err) {
		t.Fatal("opening an image worker wrote to the Codex home")
	}
}
