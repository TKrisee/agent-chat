package runner

import (
	"encoding/json"
	"path/filepath"
	"slices"
	"testing"
)

func TestClaudeWorkerNetworkRequiresFailClosedSandbox(t *testing.T) {
	work, reference := t.TempDir(), t.TempDir()
	for _, test := range []struct {
		name     string
		options  SessionOptions
		wantBash bool
	}{
		{"worker", SessionOptions{Role: "worker", WritableRoot: work, ReadRoots: []string{reference}, AllowWorkerNetwork: true}, true},
		{"offline worker", SessionOptions{Role: "worker", WritableRoot: work}, false},
		{"read only worker", SessionOptions{Role: "worker", AllowWorkerNetwork: true}, false},
		{"nonworker", SessionOptions{Role: "lead", WritableRoot: work, AllowWorkerNetwork: true}, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			channel := claudeChannel{parent: &Claude{}, opts: test.options}
			args, err := channel.args([]byte(echoSchema))
			if err != nil {
				t.Fatal(err)
			}
			index := slices.Index(args, "--settings")
			var settings struct {
				Sandbox *struct {
					Enabled, FailIfUnavailable, AutoAllowBashIfSandboxed bool
					AllowUnsandboxedCommands                             *bool
					Network                                              struct{ AllowedDomains []string }
					Filesystem                                           struct{ DenyWrite []string }
				}
			}
			if index < 0 || json.Unmarshal([]byte(args[index+1]), &settings) != nil {
				t.Fatal("missing Claude settings")
			}
			tools := args[slices.Index(args, "--tools")+1]
			if channel.allowedTool("Bash") != test.wantBash || (settings.Sandbox != nil) != test.wantBash {
				t.Fatal("Bash admission and native sandbox must follow the worker network gate")
			}
			if !slices.Contains(args, "--restricted") || slices.Contains(args, "--dangerously-skip-permissions") {
				t.Fatal("Claude must retain restricted permissions")
			}
			if test.wantBash {
				sandbox := settings.Sandbox
				if tools != "Read,Glob,Grep,Edit,Write,Bash" || !sandbox.Enabled || !sandbox.FailIfUnavailable ||
					!sandbox.AutoAllowBashIfSandboxed || sandbox.AllowUnsandboxedCommands == nil || *sandbox.AllowUnsandboxedCommands ||
					!slices.Equal(sandbox.Network.AllowedDomains, []string{"*"}) ||
					!slices.Equal(sandbox.Filesystem.DenyWrite, []string{filepath.Join(work, ".git"), filepath.Join(work, ".claude"), reference}) {
					t.Fatal("Bash requires the verified fail-closed profile with protected writes")
				}
			}
		})
	}
}
