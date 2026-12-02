package codexruntime

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"agentchat/src/internal/runtimeapi"
)

func TestPODenialWorkspaceRelativeOutputAttachments(t *testing.T) {
	r, req, _ := setup(t)
	req.Role, req.Kind = "po", "approval_denied"
	const folder = "visual review"
	if err := os.Mkdir(filepath.Join(req.Workspace, folder), 0700); err != nil {
		t.Fatal(err)
	}
	paths := []string{
		filepath.Join(req.Workspace, folder, "settings.png"),
		filepath.Join(req.Workspace, folder, "reference.png"),
	}
	for _, path := range paths {
		if err := os.WriteFile(path, []byte("\x89PNG\r\n\x1a\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	// The relative response from a normal PO denial goes through the same
	// native result decoder and durable journal as any other response.
	t.Setenv("FAKE_RESULT", fmt.Sprintf(`{"text":"Scoped visual output.","actions":[],"attachments":[
		{"path":"visual review/settings.png","name":"Settings.png","media_type":"image/png"},
		{"path":%q,"name":"Reference.png","media_type":"image/png"}]}`, paths[1]))
	got, err := r.Execute(context.Background(), req)
	if err != nil || len(got.Attachments) != len(paths) {
		t.Fatalf("PO denial attachments=%+v err=%v", got.Attachments, err)
	}
	for i, path := range paths {
		want, err := filepath.EvalSymlinks(path)
		if err != nil || got.Attachments[i].Path != want {
			t.Fatalf("attachment %d path=%q want=%q err=%v", i, got.Attachments[i].Path, want, err)
		}
	}

	// An older rejected attempt remains unverified even if the new decoder
	// can now understand its output. It still has no native completion marker.
	req.ID = "earlier-rejected-attachment"
	journal := r.dir(req.ID)
	if err := os.Mkdir(journal, 0700); err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{
		"intent": fingerprint(req), "validation": "invalid_attachment", "result.json": os.Getenv("FAKE_RESULT"),
	} {
		if err := os.WriteFile(filepath.Join(journal, name), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	earlier, state, err := r.Recover(context.Background(), req)
	if err != nil || state != runtimeapi.Unknown || len(earlier.Attachments) != 0 || launchCount(t) != 1 {
		t.Fatalf("earlier rejected result was reused: state=%v attachments=%+v err=%v", state, earlier.Attachments, err)
	}
}

func TestWorkspaceRelativeAttachmentsKeepContainment(t *testing.T) {
	_, req, tmp := setup(t)
	req.Role, req.Kind = "po", "approval_denied"
	outside := filepath.Join(tmp, "outside.png")
	if err := os.WriteFile(outside, []byte("outside"), 0600); err != nil {
		t.Fatal(err)
	}
	paths := []string{filepath.Join("..", "outside.png"), outside, ".", "missing.png"}
	if err := os.Symlink(outside, filepath.Join(req.Workspace, "outside-link.png")); err == nil {
		paths = append(paths, "outside-link.png")
	} else if runtime.GOOS != "windows" {
		t.Fatal(err)
	}
	if runtime.GOOS == "windows" {
		paths = append(paths, `C:outside.png`, `\outside.png`, "NUL")
	}
	for _, path := range paths {
		raw := fmt.Sprintf(`{"text":"","actions":[],"attachments":[{"path":%q,"name":"Reference.png","media_type":"image/png"}]}`, path)
		if _, err := readRaw(t, req, raw); !errors.Is(err, errResultAttachment) {
			t.Errorf("unsafe path %q accepted: %v", path, err)
		}
	}
}
