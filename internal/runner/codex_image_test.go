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

func TestCodexImageTransferStaysInItsFolders(t *testing.T) {
	var encoded bytes.Buffer
	if err := png.Encode(&encoded, image.NewRGBA(image.Rect(0, 0, 1, 1))); err != nil {
		t.Fatal(err)
	}
	pixels := encoded.Bytes()
	for _, test := range []string{"good", "outside_hint", "wrong_item", "wrong_thread", "symlink", "not_png", "no_overwrite", "destination_symlink"} {
		t.Run(test, func(t *testing.T) {
			home, cwd := t.TempDir(), t.TempDir()
			scope := prepareImageScope(home, cwd)
			if scope == nil {
				t.Fatal("image staging unavailable")
			}
			source := filepath.Join(home, generatedImageDirectory, "thread-1")
			if err := os.MkdirAll(source, 0700); err != nil {
				t.Fatal(err)
			}
			const name = "call-1.png"
			native := filepath.Join(source, name)
			outside := filepath.Join(t.TempDir(), name)
			if err := os.WriteFile(outside, pixels, 0600); err != nil {
				t.Fatal(err)
			}
			item := imageItem{status: "completed", savedPath: native}
			thread := "thread-1"
			var err error
			switch test {
			case "outside_hint":
				item.savedPath = outside
			case "wrong_item":
				item.savedPath = filepath.Join(source, "neighbor.png")
			case "wrong_thread":
				thread = "thread-2"
			}
			switch test {
			case "symlink":
				err = os.Symlink(outside, native)
			case "not_png":
				err = os.WriteFile(native, []byte("not an image"), 0600)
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
			rel, sum, err := scope.transfer(cwd, thread, "call-1", item)
			wantSuccess := test == "good"
			if wantSuccess != (err == nil) {
				t.Fatalf("unexpected transfer status: %v", err)
			}
			if _, err := os.Lstat(native); wantSuccess != os.IsNotExist(err) {
				t.Fatal("the Codex copy is removed only after a transfer")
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
			if entries, _ := os.ReadDir(filepath.Dir(outside)); len(entries) != 1 {
				t.Fatal("transfer wrote outside the worktree")
			}
		})
	}
}

func TestCodexImageFrameDropsInlineAndKeepsOrdinaryLimit(t *testing.T) {
	payload := []byte(strings.Repeat("x", maxFrame))
	message := map[string]any{"method": "item/completed", "params": map[string]any{
		"threadId": "thread-1", "turnId": "turn-1", "item": map[string]any{
			"id": "call-1", "type": "imageGeneration", "status": "completed", "savedPath": "/codex/call-1.png", "result": base64.StdEncoding.EncodeToString(payload),
		},
	}}
	raw, err := json.Marshal(message)
	if err != nil {
		t.Fatal(err)
	}
	f, err := decodeFrame(raw)
	if err != nil || f.image != (imageItem{status: "completed", savedPath: "/codex/call-1.png"}) || f.turn != "turn-1" || f.thread != "thread-1" {
		t.Fatal("image frame did not retain only the scoped result evidence")
	}
	raw = bytes.Replace(raw, []byte(`"type":"imageGeneration"`), []byte(`"type":"commandExecution"`), 1)
	if _, err := decodeFrame(raw); err == nil {
		t.Fatal("oversized ordinary frame accepted")
	}
}

func TestUnavailableImageStagingDoesNotBlockOrdinaryCodexWorkers(t *testing.T) {
	for _, test := range []string{"missing", "overlap"} {
		t.Run(test, func(t *testing.T) {
			home, cwd := t.TempDir(), t.TempDir()
			switch test {
			case "missing":
				home = filepath.Join(home, "absent")
			case "overlap":
				cwd = home
			}
			t.Setenv("CODEX_HOME", home)
			t.Setenv("SLOP_MACHINE_FIXTURE_VERSION", "0.177.1")
			c := startCodex(t)
			options := SessionOptions{CWD: cwd, WritableRoot: cwd, Role: "worker"}
			ordinary := openChannel(t, c, options).(*session)
			if ordinary.images != nil {
				t.Fatal("unavailable staging enabled image generation")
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
	turn := &codexTurn{
		Turn:    newTurn(nil),
		session: &session{c: &Codex{stall: time.Second}, id: "thread-1", images: &imageScope{}},
		id:      "turn-1",
		ready:   true,
	}
	turn.handleLocked(frame{method: "item/completed", kind: "imageGeneration", turn: turn.id, item: "call-1", image: imageItem{
		status: "completed", savedPath: filepath.Join(t.TempDir(), "outside.png"),
	}})
	turn.handleLocked(frame{method: "turn/completed", turn: turn.id, status: "completed"})
	event := <-turn.events
	if event.Kind != EventEnd || event.Outcome != OutcomeFailed || event.Text != ErrImageArtifact.Error() || len(event.GeneratedImages) != 0 {
		t.Fatal("transfer failure did not produce a sanitized terminal failure")
	}
}

func TestCodexImageWorkerAttachesTheGeneratedImage(t *testing.T) {
	home, cwd := t.TempDir(), t.TempDir()
	t.Setenv("CODEX_HOME", home)
	c := startCodex(t)
	channel := openChannel(t, c, SessionOptions{CWD: cwd, WritableRoot: cwd, Role: "worker", Image: true})
	defer channel.Close(t.Context())
	if _, err := os.Lstat(filepath.Join(home, generatedImageDirectory)); !os.IsNotExist(err) {
		t.Fatal("opening an image worker wrote to the Codex home")
	}
	events := collect(t, startTurn(t, channel, "generate-image"), OutcomeCompleted)
	end := events[len(events)-1]
	const want = "generated_images/call-1.png"
	data, err := os.ReadFile(filepath.Join(cwd, filepath.FromSlash(want)))
	if err != nil || len(end.GeneratedImages) != 1 || end.GeneratedImages[0] != want || end.GeneratedImageDigests[want] != sha256.Sum256(data) {
		t.Fatalf("generated image not attached: %+v, %v", end, err)
	}
}
