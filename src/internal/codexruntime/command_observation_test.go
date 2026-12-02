package codexruntime

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"agentchat/src/internal/runtimeapi"
)

func TestCommandAuditPreservesNormalExecutionAndRedactsProviderStream(t *testing.T) {
	r, req, tmp := setup(t)
	t.Setenv("FAKE_ARGS", filepath.Join(tmp, "args"))
	t.Setenv("FAKE_EVENTS", strings.Join([]string{
		`{"type":"item.completed","item":{"id":"item_0","type":"agent_message","text":"arbitrary-private-output"}}`,
		`{"type":"item.started","item":{"id":"item_1","type":"command_execution","command":"/bin/zsh -lc 'unity open /scratch --editor-version 6000.6.2f1 --wait --args -accessToken=credential-sentinel'","status":"in_progress"}}`,
		"malformed line",
		`{"type":"item.completed","item":{"id":"item_1","type":"command_execution","command":"unity open /scratch","aggregated_output":"output-sentinel","exit_code":0,"status":"completed"}}`,
		`{"type":"item.completed","item":{"id":"item_2","type":"command_execution","command":"curl -H Authorization:bearer-sentinel","status":"failed","exit_code":22}}`,
		`{"type":"item.started","item":{"id":"item_3","type":"command_execution","command":"echo value-sentinel","status":"in_progress"}}`,
		`{"type":"item.completed","item":{"id":"item_4","type":"command_execution","command":"echo denied-sentinel","status":"declined"}}`,
		"",
	}, "\n"))
	var events []runtimeapi.CommandEvent
	ctx := runtimeapi.WithCommandObserver(context.Background(), func(event runtimeapi.CommandEvent) error {
		events = append(events, event)
		return nil
	})
	got, err := r.Execute(ctx, req)
	if err != nil || got.Text != "done" || len(got.Actions) != 1 {
		t.Fatalf("normal execution result changed: %+v, %v", got, err)
	}
	args, err := os.ReadFile(filepath.Join(tmp, "args"))
	if err != nil || !strings.Contains(string(args), "\n--json\n") || !strings.Contains(string(args), "\n--ephemeral\n") {
		t.Fatalf("expected native exec JSONL with ephemeral output, err=%v", err)
	}
	if len(events) != 4 {
		t.Fatalf("expected exactly four command observations, got %d", len(events))
	}
	for i, event := range events {
		if event.At.IsZero() || event.CWD != "" || strings.Contains(event.Command, "sentinel") {
			t.Fatalf("unsafe provider observation at index %d", i)
		}
	}
	start, completed, failed, secondStart := events[0], events[1], events[2], events[3]
	if !strings.HasPrefix(start.Command, "unity open --wait --editor-version 6000.6.2f1 ") || start.Status != "running" || start.ExitCode != nil {
		t.Fatalf("unexpected start: %+v", start)
	}
	if completed.ID != start.ID || completed.Status != "completed" || completed.ExitCode == nil || *completed.ExitCode != 0 {
		t.Fatalf("unexpected completion: %+v", completed)
	}
	if failed.Status != "failed" || failed.ExitCode == nil || *failed.ExitCode != 22 || failed.Command != "curl "+omittedCommand {
		t.Fatalf("unexpected failure: %+v", failed)
	}
	if secondStart.ID != "item_3" || secondStart.Status != "running" || secondStart.ExitCode != nil {
		t.Fatalf("missing finish should have only a start observation: %+v", secondStart)
	}
	_, state, err := r.Recover(ctx, req)
	if err != nil || state != runtimeapi.Completed || len(events) != 4 || launchCount(t) != 1 {
		t.Fatalf("recovery emitted another observation or relaunched: %v, %v", state, err)
	}
}

func TestCommandAuditOmitsShellSecretArguments(t *testing.T) {
	for _, raw := range []string{
		"PASSWORD=private-sentinel /bin/echo hi",
		"printf '%s' private-sentinel",
		"curl https://user:private-sentinel@example.invalid",
		"/bin/zsh -lc 'git status && echo private-sentinel'",
		"python3 -c \"private-sentinel\"",
		"bash -c 'secret=$private-sentinel'",
		"unity open /scratch --args '--wait --editor-version 6000.6.2f1 -accessToken private-sentinel'",
		"echo private-sentinel\x1b[31m",
	} {
		summary := safeCommandSummary(raw)
		if strings.Contains(summary, "private-sentinel") || strings.Contains(summary, "--wait") || strings.Contains(summary, "\x1b") {
			t.Fatal("command audit exposed an untrusted argument")
		}
	}
}

func TestCommandAuditRecognizesUnquotedShellPayload(t *testing.T) {
	for _, tc := range []struct{ raw, want string }{
		{"/bin/zsh -lc pwd", "pwd"},
		{"/bin/bash -c git status", "git status " + omittedCommand},
		{"/bin/sh -c ls -l /private/path", "ls " + omittedCommand},
		{"/bin/zsh -lc PASSWORD=secret pwd", "zsh " + omittedCommand},
		{"/bin/zsh -lc pwd; printf secret", "zsh " + omittedCommand},
		{"zsh -lc curl -H private-bearer", "curl " + omittedCommand},
		{"/bin/zsh -lc pwd $(private-cmd)", "zsh " + omittedCommand},
		{"/bin/zsh -lc /private/secret-executable", omittedCommand},
	} {
		if got := safeCommandSummary(tc.raw); got != tc.want {
			t.Errorf("summary for %q = %q, want %q", tc.raw, got, tc.want)
		}
	}
}
