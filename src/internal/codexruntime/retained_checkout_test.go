package codexruntime

import (
	"context"
	"errors"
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

func TestNativeRetainedCheckoutWorkerProcess(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("verified sandbox available only on macOS")
	}
	runner, request, fixture := setup(t)
	workspace, err := filepath.EvalSymlinks(request.Workspace)
	if err != nil {
		t.Fatal(err)
	}
	request.Workspace = workspace
	request.Role, request.Kind, request.AgentID = "worker", "work", "fixture-worker"
	request.ProjectID, request.TaskID = "fixture", "fixture-task"
	request.RetainedCheckoutWork = true
	request.RetainedCheckoutIdentity, err = canonicalRetainedIdentity(workspace)
	if err != nil {
		t.Fatal(err)
	}
	argsFile := filepath.Join(fixture, "retained-args")
	t.Setenv("FAKE_ARGS", argsFile)
	runner.retainedBoundaryProbe = func(_ context.Context, _, state string, probe runtimeapi.Request) ([]string, error) {
		if !candidateWithin(state, probe.Workspace) || probe.Workspace == state {
			t.Fatal("sandbox preflight was not isolated from the retained checkout")
		}
		return nil, nil
	}
	const withFile = `{"text":"local check returned","actions":[],"attachments":[{"path":"proof.txt","name":"proof.txt","media_type":"text/plain"}]}`
	const receipt = `{"text":"local check returned; proof.txt SHA-256 verified","actions":[],"attachments":[]}`
	t.Setenv("FAKE_RESULT", receipt)
	if err := os.WriteFile(filepath.Join(workspace, "proof.txt"), []byte("synthetic evidence"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := runner.Execute(context.Background(), request); err == nil {
		t.Fatal("retained worker launched without service gate")
	}
	stale := runtimeapi.WithStartGate(context.Background(), func(func() error) error { return runtimeapi.ErrStartWithheld })
	if _, err := runner.Execute(stale, request); !errors.Is(err, runtimeapi.ErrStartWithheld) {
		t.Fatalf("withheld gate: %v", err)
	}
	if _, err := os.Stat(argsFile); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("withheld gate launched actual native worker")
	}
	replaced := request
	replaced.ID += "-replaced"
	stalePath := runtimeapi.WithStartGate(context.Background(), func(start func() error) error {
		if err := os.Rename(workspace, workspace+"-original"); err != nil {
			return err
		}
		if err := os.Mkdir(workspace, 0700); err != nil {
			return err
		}
		return start()
	})
	if _, err := runner.Execute(stalePath, replaced); err == nil {
		t.Fatal("changed checkout reached actual process launch")
	}
	if _, err := os.Stat(argsFile); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("changed checkout reached actual process launch")
	}
	if err := os.Remove(workspace); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(workspace+"-original", workspace); err != nil {
		t.Fatal(err)
	}
	request.ID += "-approved"
	ok := runtimeapi.WithStartGate(context.Background(), func(start func() error) error { return start() })
	result, err := runner.Execute(ok, request)
	if err != nil || len(result.Attachments) != 0 || !strings.Contains(result.Text, "proof.txt") {
		t.Fatalf("native receipt: %+v, %v", result, err)
	}
	savedSchema, err := os.ReadFile(filepath.Join(runner.dir(request.ID), "schema.json"))
	if err != nil {
		t.Fatal(err)
	}
	schemaCheck(t, string(savedSchema), `.properties.text.minLength == 1 and (.properties.text.description | contains("SHA-256")) and .properties.attachments.maxItems == 0 and .properties.actions.maxItems == 0`)
	if text := prompt(request); strings.Contains(text, "Attach only") || !strings.Contains(text, "relative path and SHA-256") {
		t.Fatal("retained receipt guidance disagrees with structured output")
	}
	if result, err := readContractRaw(t, request, withFile); !errors.Is(err, errActionContractShape) || len(result.Attachments) != 0 {
		t.Fatalf("new retained receipt accepted an attachment: %+v %v", result, err)
	}
	for name, content := range map[string]string{"schema.json": legacyJobSchema(request), "result.json": withFile} {
		if err = os.WriteFile(filepath.Join(fixture, name), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	legacy, err := runner.readResult(ok, fixture, request)
	if err != nil || len(legacy.Attachments) != 1 || legacy.Attachments[0].Path != filepath.Join(workspace, "proof.txt") {
		t.Fatalf("historical retained journal changed: %+v %v", legacy, err)
	}
	ordinary := request
	ordinary.RetainedCheckoutWork, ordinary.RetainedCheckoutIdentity = false, ""
	if result, err := readContractRaw(t, ordinary, withFile); err != nil || len(result.Attachments) != 1 {
		t.Fatalf("ordinary worker attachment no longer accepted: %+v %v", result, err)
	}
	args, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatal(err)
	}
	got := "\n" + string(args) + "\n"
	for _, want := range []string{"\nexec\n", "--ignore-user-config", "--ignore-rules", "network={enabled=false}", `approval_policy="never"`, `web_search="disabled"`, `mcp_servers={}`, `"` + workspace + `"="write"`} {
		if !strings.Contains(got, want) {
			t.Errorf("missing native boundary argument %q", want)
		}
	}
	for _, disallowed := range []string{"\n--add-dir\n", "\n--cd\n" + workspace + "\n", "--dangerously-bypass-approvals-and-sandbox"} {
		if strings.Contains(got, disallowed) {
			t.Errorf("unexpected native argument %q", disallowed)
		}
	}
}

func TestManagedRetainedCheckoutPermissionProfile(t *testing.T) {
	executable := os.Getenv("AGENTCHAT_NATIVE_CANDIDATE_CLI")
	if executable == "" || runtime.GOOS != "darwin" {
		t.Skip("set AGENTCHAT_NATIVE_CANDIDATE_CLI to the pinned managed Codex executable on macOS")
	}
	workspace, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "outside.txt")
	if err := os.WriteFile(outside, []byte("outside"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(workspace, "outside-link")); err != nil {
		t.Fatal(err)
	}
	identity, err := canonicalRetainedIdentity(workspace)
	if err != nil {
		t.Fatal(err)
	}
	req := runtimeapi.Request{Workspace: workspace, RetainedCheckoutIdentity: identity}
	ctx := runtimeapi.WithStartGate(context.Background(), func(start func() error) error { return start() })
	args, err := prepareRetainedCheckoutSandbox(ctx, executable, t.TempDir(), req, prepareLocalCandidateSandbox)
	if err != nil {
		t.Fatal(err)
	}
	var rules, network string
	for _, arg := range args {
		if strings.HasPrefix(arg, "permissions."+candidateProfile+".filesystem=") {
			rules = arg
		}
		if strings.HasPrefix(arg, "permissions."+candidateProfile+".network=") {
			network = arg
		}
	}
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	port := fmt.Sprint(listener.Addr().(*net.TCPAddr).Port)
	cmd := exec.CommandContext(ctx, executable, "sandbox", "-c", rules, "-c", network, "-P", candidateProfile,
		"--cd", workspace, "--", "/bin/sh", "-c", `set -e
		! /bin/cat outside-link >/dev/null 2>&1 || exit 11
		! (printf x >>outside-link) 2>/dev/null || exit 12
		! /usr/bin/nc -z -G 1 127.0.0.1 "$1" 2>/dev/null || exit 13
		printf 'scoped proof' >receipt.txt`, "retained-boundary", port)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("managed profile did not enforce retained checkout permissions: %v %s", err, output)
	}
	if receipt, err := os.ReadFile(filepath.Join(workspace, "receipt.txt")); err != nil || string(receipt) != "scoped proof" {
		t.Fatalf("retained checkout did not receive proof: %v", err)
	}
}

func TestNativeRetainedCheckoutTypedApproval(t *testing.T) {
	runner, request, _ := setup(t)
	request.Role, request.Kind = "po", "po_followup"
	request.ProjectID, request.TaskID = "sample", "parent"
	request.RetainedCheckoutApproval = true
	cmd := exec.Command(runner.cfg.JQPath, "-e", `.properties.actions.items | (.required | index("retained_checkout")) != null and (.properties.retained_checkout.anyOf[1].required | length) == 4`)
	cmd.Stdin = strings.NewReader(newJobSchema(request))
	if raw, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("strict approval schema: %v %s", err, raw)
	}
	raw := `{"text":"","actions":[{"type":"report","project":"sample","title":"","body":"Prior assessment completed","recipient":"root","retained_checkout":null},{"type":"request_approval","project":"sample","title":"Run the next bounded check","body":"One local check in the retained checkout.","recipient":"","retained_checkout":{"source_job":"e4de5ed0-ca5a-4a2d-b148-363eb83e24b7","accepted_report":"e4de5ed0-ca5a-4a2d-b148-363eb83e24b8","worker":"e4de5ed0-ca5a-4a2d-b148-363eb83e24b9","relative_path":"retained"}}],"attachments":[]}`
	for _, tc := range []struct {
		name, result string
		permission   bool
		wantError    bool
	}{
		{"scoped", raw, true, false},
		{"no service capability", raw, false, true},
		{"outside path", strings.Replace(raw, `"retained"}}`, `"../other"}}`, 1), true, true},
		{"missing parent report", strings.Replace(raw, `{"type":"report","project":"sample","title":"","body":"Prior assessment completed","recipient":"root","retained_checkout":null},`, "", 1), true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "result.json"), []byte(tc.result), 0600); err != nil {
				t.Fatal(err)
			}
			req := request
			req.RetainedCheckoutApproval = tc.permission
			result, err := runner.readResult(context.Background(), dir, req)
			if tc.wantError {
				if err == nil {
					t.Fatal("unsupported retained checkout approval accepted")
				}
			} else if err != nil || len(result.Actions) != 2 || result.Actions[1].RetainedCheckout == nil || result.Actions[1].RetainedCheckout.RelativePath != "retained" {
				t.Fatalf("scoped retained checkout approval: %+v, %v", result, err)
			}
		})
	}
}
