package project

import (
	"errors"
	"strings"
	"testing"

	"github.com/TKrisee/agent-chat/internal/checks"
	"github.com/TKrisee/agent-chat/internal/store"
)

func TestSandboxSettingsHintRequiresRecordedScopedDenial(t *testing.T) {
	e, s, _ := checkedDelivery(t)
	ctx := t.Context()
	exit := 17
	result := checks.Result{Command: "fixture-check", TreeID: "fixture-tree", ExitCode: &exit, Stderr: "listen EPERM /tmp/fixture.sock"}
	if hint := e.sandboxSettingsHint(ctx, s, checkFailure(result)); !strings.Contains(hint, "Run checks outside the sandbox in Project settings") {
		t.Fatalf("missing actionable hint: %q", hint)
	}
	if hint := e.sandboxSettingsHint(ctx, s, errors.New("sandbox denied")); hint != "" {
		t.Fatal("unobserved prose triggered a hint")
	}
	for _, message := range []string{"attempt to write a readonly database", "attempt to write a read-only database"} {
		result.Stderr = message
		if e.sandboxSettingsHint(ctx, s, checkFailure(result)) == "" {
			t.Fatalf("missing hint for recorded SQLite denial %q", message)
		}
	}
	result.Stderr = "permission denied"
	if e.sandboxSettingsHint(ctx, s, checkFailure(result)) != "" {
		t.Fatal("unqualified permission failure triggered a hint")
	}

	result.Stderr = "test assertion failed"
	if hint := e.sandboxSettingsHint(ctx, s, checkFailure(result)); hint != "" {
		t.Fatal("ordinary assertion failure triggered a hint")
	}
	result.Stderr = "open: read-only file system"
	result.OutsideSandbox = true
	if hint := e.sandboxSettingsHint(ctx, s, checkFailure(result)); hint != "" {
		t.Fatal("outside run triggered a sandbox hint")
	}
	result.OutsideSandbox = false
	on := true
	if _, err := e.cfg.Store.UpdateProjectWorkspaceSettings(ctx, store.OperatorID, s.ProjectID, nil, nil, nil, &on); err != nil {
		t.Fatal(err)
	}
	if hint := e.sandboxSettingsHint(ctx, s, checkFailure(result)); hint != "" {
		t.Fatal("currently enabled project triggered a hint")
	}
}
