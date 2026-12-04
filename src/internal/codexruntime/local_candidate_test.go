package codexruntime

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"agentchat/src/internal/runtimeapi"
)

func TestLocalCandidateNativeContract(t *testing.T) {
	root := runtimeapi.Request{
		Role: "root", AgentID: "root", Kind: "operator_message", ProjectID: "fixture",
		LocalCandidateIntake: true, Context: []runtimeapi.Message{{ID: "operator-input", Sender: "operator", Role: "operator", Text: "Build only the pinned fixture."}},
	}
	root.Instructions = "Hydrated local source verified and reserved for the selected worker. Base revision: " + strings.Repeat("a", 40)
	gotPrompt := taskPrompt(root)
	if !strings.Contains(gotPrompt, root.Instructions) || !strings.Contains(gotPrompt, root.Context[0].Text) {
		t.Fatalf("local candidate Root prompt lost verified source custody or authenticated scope: %s", gotPrompt)
	}
	if err := validateLocalCandidateRequest(root); err != nil {
		t.Fatal(err)
	}
	for _, action := range actionTypes["root"] {
		if got := schemaActionOffered(root, action); got != (action == "delegate") {
			t.Fatalf("local intake action %q offered=%v", action, got)
		}
	}
	delegation := runtimeapi.Action{Type: "delegate", Project: "fixture", Title: "Scoped candidate"}
	if !validLocalCandidateIntakeResult(root, runtimeapi.Result{Actions: []runtimeapi.Action{delegation}}) {
		t.Fatal("same project candidate could not be delegated")
	}
	delegation.Project = "another"
	if validLocalCandidateIntakeResult(root, runtimeapi.Result{Actions: []runtimeapi.Action{delegation}}) {
		t.Fatal("cross-project candidate delegation was eligible")
	}
	worker := runtimeapi.Request{
		Role: "worker", AgentID: "worker", Kind: "work", ProjectID: "fixture", TaskID: "task",
		LocalCandidateWork: true, Workspace: t.TempDir(),
	}
	if err := validateLocalCandidateRequest(worker); err != nil {
		t.Fatal(err)
	}
	if schemaActionOffered(worker, "post_group") {
		t.Fatal("candidate work offered a group action")
	}
	worker.Scratch = "relative-staging"
	if validateLocalCandidateRequest(worker) == nil {
		t.Fatal("candidate work accepted relative scratch metadata")
	}
	worker.Scratch = t.TempDir()
	if err := validateLocalCandidateRequest(worker); err != nil {
		t.Fatalf("candidate work rejected app-staged reference metadata: %v", err)
	}
	jq, err := exec.LookPath("jq")
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range []struct {
		req    runtimeapi.Request
		filter string
	}{
		{root, `.properties.actions.maxItems==1 and (.properties.actions.items.properties | keys)==["title","type"] and .properties.attachments.maxItems==0`},
		{worker, `.properties.actions.maxItems==0 and .properties.attachments.items.properties.path.type=="string"`},
	} {
		cmd := exec.Command(jq, "-e", row.filter)
		cmd.Stdin = strings.NewReader(newJobSchema(row.req))
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("native candidate schema: %v %s", err, output)
		}
	}
}

func TestManagedLocalCandidatePermissionProfile(t *testing.T) {
	executable := os.Getenv("AGENTCHAT_NATIVE_CANDIDATE_CLI")
	if executable == "" {
		t.Skip("set AGENTCHAT_NATIVE_CANDIDATE_CLI to the pinned managed Codex executable on a macOS host")
	}
	if runtime.GOOS != "darwin" {
		t.Skip("local candidate execution is verified only on macOS")
	}
	t.Run("local_candidate", func(t *testing.T) { testManagedSourcePermissions(t, executable, false) })
	t.Run("standing_source", func(t *testing.T) { testManagedSourcePermissions(t, executable, true) })
}

func testManagedSourcePermissions(t *testing.T, executable string, standing bool) {
	workspace, export, state, old := t.TempDir(), t.TempDir(), t.TempDir(), t.TempDir()
	scratch := t.TempDir()
	shared, err := os.CreateTemp("/private/tmp", "agentchat-synthetic-negative-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(shared.Name())
	if _, err = shared.WriteString("unrelated synthetic temporary input"); err != nil {
		t.Fatal(err)
	}
	if err = shared.Close(); err != nil {
		t.Fatal(err)
	}
	ref := filepath.Join(scratch, "selected.txt")
	sibling := filepath.Join(scratch, "unselected.txt")
	for path, content := range map[string]string{filepath.Join(export, "source.txt"): "pinned-source", filepath.Join(old, "sealed.txt"): "prior-scope", ref: "selected-reference", sibling: "not-selected"} {
		if err := os.WriteFile(path, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	req := runtimeapi.Request{
		LocalCandidateWork: true, Role: "worker", Kind: "work", ProjectID: "fixture", TaskID: "case",
		Workspace: workspace, Scratch: scratch, LocalCandidateSourceRoot: export, LocalCandidateSourceRevision: strings.Repeat("a", 40),
		Context: []runtimeapi.Message{{Attachments: []runtimeapi.AttachmentRef{{Path: ref}}}},
	}
	if standing {
		canonicalExport, err := filepath.EvalSymlinks(export)
		if err != nil {
			t.Fatal(err)
		}
		req.LocalCandidateWork, req.Scratch = false, ""
		req.LocalCandidateSourceRoot, req.LocalCandidateSourceRevision = "", ""
		req.StandingSource = &runtimeapi.StandingSourceInput{Repository: "https://example.test/fixture/source", Root: canonicalExport, Revision: strings.Repeat("a", 40), ManifestSHA256: strings.Repeat("b", 64)}
	}
	args, err := prepareLocalCandidateSandbox(context.Background(), executable, state, req)
	if err != nil {
		t.Fatal(err)
	}
	workspace, err = candidatePath(workspace, true)
	if err != nil {
		t.Fatal(err)
	}
	rules, _, err := candidatePathRules(req, workspace)
	if err != nil {
		t.Fatal(err)
	}
	for _, value := range []string{"--ignore-user-config", "--ignore-rules", `mcp_servers={}`, `approval_policy="never"`, `shell_environment_policy.inherit="none"`, rules} {
		if !strings.Contains(strings.Join(args, "\n"), value) {
			t.Fatalf("candidate argv missing %s", value)
		}
	}

	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	port := fmt.Sprint(listener.Addr().(*net.TCPAddr).Port)
	cmd := exec.Command(executable, "sandbox", "-c", rules, "-c", "permissions."+candidateProfile+".network={enabled=false}",
		"-P", candidateProfile, "--cd", workspace, "--", "/bin/sh", "-c",
		`set -e
		[ "$(/bin/cat "$1/source.txt")" = pinned-source ]
		[ "$(/bin/cat "$2")" = selected-reference ]
		! /bin/cat "$3/sealed.txt" >/dev/null 2>&1 || exit 11
		! /usr/bin/touch "$3/unwanted" 2>/dev/null || exit 12
		! /usr/bin/touch "$1/unwanted" 2>/dev/null || exit 13
		! /usr/bin/nc -z -G 1 127.0.0.1 "$5" 2>/dev/null || exit 14
		! /bin/cat "$6" >/dev/null 2>&1 || exit 15
		! (printf x >>"$6") 2>/dev/null || exit 16
		! /bin/cat "$7" >/dev/null 2>&1 || exit 17
		! (printf x >>"$7") 2>/dev/null || exit 18
		printf local-proof >"$4/receipt"`,
		"candidate-boundary", export, ref, old, workspace, port, sibling, shared.Name())
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("managed profile did not enforce the candidate boundary: %v %s", err, output)
	}
	if content, err := os.ReadFile(filepath.Join(workspace, "receipt")); err != nil || string(content) != "local-proof" {
		t.Fatalf("candidate did not write its local output: %v", err)
	}
}
