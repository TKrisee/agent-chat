package runner

import (
	"encoding/json"
	"path/filepath"

	"strings"
	"testing"
)

func TestCodexCommandObservationRequiresCWDAndExactWrapper(t *testing.T) {
	root, other := t.TempDir(), t.TempDir()
	root, _ = filepath.EvalSymlinks(root)

	const wrapped = "/bin/zsh -lc 'go test -run '\\''^TestIt$'\\'' ./...'"
	const check = "go test -run '^TestIt$' ./..."
	for _, test := range []struct {
		name, cwd, command, status string
		exit                       int
		want                       bool
	}{
		{"exact", root, wrapped, "completed", 0, true},
		{"failed actual nonzero", root, wrapped, "failed", 1, true},
		{"foreign cwd", other, wrapped, "completed", 0, false},
		{"relative cwd", ".", wrapped, "completed", 0, false},
		{"ambiguous wrapper", root, `/bin/zsh -lc "go test $EXPANDED"`, "completed", 0, false},
		{"contradictory status", root, wrapped, "failed", 0, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			raw, err := json.Marshal(map[string]any{"item": map[string]any{"cwd": test.cwd, "status": test.status, "exitCode": test.exit, "aggregatedOutput": strings.Repeat("x", 8192)}})
			if err != nil {
				t.Fatal(err)
			}
			got := observeCodexCommand(frame{item: "shell", method: "item/completed", command: test.command, params: string(raw)}, root)
			if (got != nil) != test.want {
				t.Fatalf("observed = %t", got != nil)
			}
			if got != nil && (got.CWD != root || got.Command != check || *got.ExitCode != test.exit || len(got.Output) != 4096) {
				t.Fatal("wrong structured proof")
			}
		})
	}
}

func TestClaudeCheckObservationExactForegroundAndTerminalOnly(t *testing.T) {
	const root = "/private/tmp/work"
	const command = "printf '%s' 'two words' && test -s ./fixture"
	const wrapped = "/bin/sh /private/tmp/agentchat-check/private/check.sh"
	for _, item := range []struct {
		name, tool, result                string
		err, background                   bool
		wantExact, wantComplete, wantExit bool
	}{
		{"success", wrapped, `{"stdout":"","interrupted":false}`, false, false, true, true, true},
		{"hard failure", wrapped, `"exit code 97"`, true, false, true, true, false},
		{"interrupted", wrapped, `{"stdout":"","interrupted":true}`, false, false, true, false, false},
		{"background result", wrapped, `{"stdout":"","interrupted":false,"backgroundTaskId":"job"}`, false, false, true, false, false},
		{"background call", wrapped, `{"stdout":"","interrupted":false}`, false, true, false, false, false},
		{"ordinary shell structured failure", command, `{"stdout":"private failure","interrupted":false}`, true, false, false, true, false},
		{"ordinary shell without exposed text", command, `{"stdout":"private output","interrupted":false}`, false, false, false, true, false},
		{"different worktree", "/bin/sh /private/tmp/elsewhere/check.sh", `{"stdout":"","interrupted":false}`, false, false, false, true, false},
		{"unstructured success", wrapped, `"done"`, false, false, true, false, false},
	} {
		t.Run(item.name, func(t *testing.T) {
			run := &claudeRun{events: make(chan Event, 8)}
			channel := &claudeChannel{active: run, plannedScript: &claudeCheckScript{command: command, invocation: wrapped}, opts: SessionOptions{Role: "worker", WritableRoot: root, AllowWorkerNetwork: true}}
			input, _ := json.Marshal(map[string]any{"command": item.tool, "run_in_background": item.background})
			channel.observeClaudeCheckStart(run, "check", input)
			channel.observeClaudeCheckStart(run, "check", input)
			data, _ := json.Marshal(map[string]any{"content": []map[string]any{{"type": "tool_result", "tool_use_id": "check", "is_error": item.err}}})
			frame := claudeFrame{Message: data, ToolResult: json.RawMessage(item.result)}
			channel.observeClaudeCheckResult(run, frame)
			channel.observeClaudeCheckResult(run, frame)
			channel.observeClaudeCheckStart(run, "check", input)
			wantEvents, wantCommand := 1, ""
			if item.wantComplete {
				wantEvents++
			}
			if item.wantExact {
				wantCommand = command
			}
			if len(run.events) != wantEvents {
				t.Fatalf("events=%d, want %d", len(run.events), wantEvents)
			}
			start := <-run.events
			if start.ItemID != "check" || start.Command.Phase != "started" ||
				start.Command.Command != wantCommand || start.Command.CWD != root || start.Text != "" || len(start.Data) != 0 {
				t.Fatal("incorrect command start evidence")
			}
			if item.wantComplete {
				end := <-run.events
				if end.ItemID != start.ItemID || end.Command.Phase != "completed" ||
					end.Command.Command != wantCommand || (end.Command.ExitCode != nil) != item.wantExit ||
					(end.Command.ExitCode != nil && *end.Command.ExitCode != 0) || end.Text != "" || len(end.Data) != 0 ||
					(!item.wantExact && end.Command.Output != "") {
					t.Fatal("incorrect command completion evidence")
				}
			}
		})
	}
}
