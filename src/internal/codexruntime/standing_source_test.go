package codexruntime

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"agentchat/src/internal/runtimeapi"
)

func TestStandingSourceWorkerContract(t *testing.T) {
	req := runtimeapi.Request{AgentID: "worker", Role: "worker", Kind: "work", ProjectID: "fixture", TaskID: "task", Workspace: t.TempDir(), StandingSource: &runtimeapi.StandingSourceInput{
		Repository: "https://example.test/fixture/source", Root: t.TempDir(), Revision: strings.Repeat("a", 40), ManifestSHA256: strings.Repeat("b", 64), UnavailableModules: []string{"Assets/Separate"},
	}}
	if err := validateStandingSourceRequest(req); (err == nil) != (runtime.GOOS == "darwin") {
		t.Fatalf("unexpected host gate outcome: %v", err)
	}
	prompt := taskPrompt(req)
	for _, claim := range []string{req.StandingSource.Revision, "Separate repository component unavailable", "Write only to your private workspace"} {
		if !strings.Contains(prompt, claim) {
			t.Fatalf("prompt lacks %q", claim)
		}
	}
	jq := exec.Command("jq", "-e", `.properties.actions.maxItems==0 and .properties.attachments.items.properties.path.type=="string"`)
	jq.Stdin = strings.NewReader(newJobSchema(req))
	if out, err := jq.CombinedOutput(); err != nil {
		t.Fatalf("schema: %v %s", err, out)
	}
	old := fingerprint(req)
	req.StandingSource.ManifestSHA256 = strings.Repeat("c", 64)
	if fingerprint(req) == old {
		t.Fatal("manifest is absent from native journal identity")
	}
	req.Scratch = t.TempDir()
	if validateStandingSourceRequest(req) == nil {
		t.Fatal("accepted an alternate writable root")
	}
	req.Scratch = ""
	check, err := standingSourceLaunchCheck(req, "")
	if err != nil {
		t.Fatal(err)
	}
	if err = check(); err != nil {
		t.Fatal(err)
	}
	oldRoot := filepath.Join(t.TempDir(), "original")
	if err = os.Rename(req.StandingSource.Root, oldRoot); err != nil {
		t.Fatal(err)
	}
	if err = os.Mkdir(req.StandingSource.Root, 0700); err != nil {
		t.Fatal(err)
	}
	if err = check(); !errors.Is(err, runtimeapi.ErrStartWithheld) {
		t.Fatalf("accepted a substituted source: %v", err)
	}
}

func TestStandingSourceWorkerSelectedReferenceStartBoundary(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	const jobID = "eeeeeeee-4444-4444-8444-444444444444"
	const fileID = "aaaaaaaa-1111-4111-8111-111111111111"
	state := filepath.Join(root, "codex")
	refs := filepath.Join(root, "scratch", jobID, "references")
	if err := os.MkdirAll(refs, 0700); err != nil {
		t.Fatal(err)
	}
	selected := filepath.Join(refs, fileID)
	if err := os.WriteFile(selected, []byte("public synthetic reference"), 0400); err != nil {
		t.Fatal(err)
	}
	req := runtimeapi.Request{
		ID: jobID, Workspace: t.TempDir(), StandingSource: &runtimeapi.StandingSourceInput{Root: t.TempDir()},
		Context: []runtimeapi.Message{{Attachments: []runtimeapi.AttachmentRef{{ID: fileID, Name: "Fictional reference", Path: selected}}}},
	}
	foreign := req
	foreign.Context = []runtimeapi.Message{{Attachments: []runtimeapi.AttachmentRef{{ID: fileID, Path: filepath.Join(refs, "unselected")}}}}
	if _, err := standingSourceLaunchCheck(foreign, state); err == nil {
		t.Fatal("foreign reference path was accepted")
	}
	if runtime.GOOS != "darwin" {
		return // Owner-only file modes are meaningful only on the supported host.
	}
	check, err := standingSourceLaunchCheck(req, state)
	if err != nil {
		t.Fatal(err)
	}
	if err = check(); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(selected, 0600); err != nil {
		t.Fatal(err)
	}
	if err = check(); !errors.Is(err, runtimeapi.ErrStartWithheld) {
		t.Fatalf("writable reference was accepted at start: %v", err)
	}
	if err := os.Rename(selected, filepath.Join(refs, "old-reference")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(selected, []byte("public synthetic reference"), 0400); err != nil {
		t.Fatal(err)
	}
	if err = check(); !errors.Is(err, runtimeapi.ErrStartWithheld) {
		t.Fatalf("substituted reference was accepted at start: %v", err)
	}
}
