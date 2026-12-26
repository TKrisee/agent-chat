package runner

import (
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestClaudeWorkerNetworkRequiresFailClosedSandbox(t *testing.T) {
	work, reference, gitData, private := t.TempDir(), t.TempDir(), t.TempDir(), t.TempDir()
	for _, test := range []struct {
		name     string
		options  SessionOptions
		wantBash bool
	}{
		{"worker", SessionOptions{Role: "worker", WritableRoot: work, ReadRoots: []string{reference}, GitData: []string{gitData}, AllowWorkerNetwork: true}, true},
		{"offline worker", SessionOptions{Role: "worker", WritableRoot: work}, false},
		{"read only worker", SessionOptions{Role: "worker", AllowWorkerNetwork: true}, false},
		{"nonworker", SessionOptions{Role: "lead", WritableRoot: work, AllowWorkerNetwork: true}, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			channel := claudeChannel{parent: &Claude{}, private: privateConfig{dir: private, closed: private}, opts: test.options}
			args, err := channel.args([]byte(echoSchema))
			if err != nil {
				t.Fatal(err)
			}
			index := slices.Index(args, "--settings")
			var settings struct {
				Sandbox *struct {
					Enabled, FailIfUnavailable, AutoAllowBashIfSandboxed bool
					AllowUnsandboxedCommands                             *bool
					Network                                              struct {
						AllowedDomains    []string
						AllowLocalBinding bool
					}
					Filesystem struct{ DenyWrite []string }
				}
				Permissions struct{ Allow, Deny []string }
			}
			if index < 0 || json.Unmarshal([]byte(args[index+1]), &settings) != nil {
				t.Fatal("missing Claude settings")
			}
			tools := args[slices.Index(args, "--tools")+1]
			if strings.Contains(tools, "Bash") != test.wantBash || (settings.Sandbox != nil) != test.wantBash {
				t.Fatal("Bash admission and native sandbox must follow the worker network gate")
			}
			if !slices.Contains(args, "--restricted") || slices.Contains(args, "--dangerously-skip-permissions") {
				t.Fatal("Claude must retain restricted permissions")
			}
			if test.wantBash {
				sandbox := settings.Sandbox
				if tools != "Read,Glob,Grep,Edit,Write,Bash,TaskStop" || !sandbox.Enabled || !sandbox.FailIfUnavailable ||
					!sandbox.AutoAllowBashIfSandboxed || sandbox.AllowUnsandboxedCommands == nil || *sandbox.AllowUnsandboxedCommands ||
					!slices.Equal(sandbox.Network.AllowedDomains, []string{"*"}) || !sandbox.Network.AllowLocalBinding ||
					!slices.Equal(sandbox.Filesystem.DenyWrite, []string{filepath.Join(work, ".git"), filepath.Join(work, ".claude"), gitData, reference, private}) {
					t.Fatal("Bash requires the verified fail-closed profile with protected writes")
				}
				if !slices.Contains(settings.Permissions.Allow, "Bash") || !slices.Contains(settings.Permissions.Deny, "Bash(git:*)") || !slices.Contains(settings.Permissions.Deny, "Bash(gh:*)") {
					t.Fatal("a sandboxed command needs no permission, except git and gh")
				}
			}
		})
	}
}

// An agent looks at the pictures its commands make, and those go to $TMPDIR.
func TestClaudeOpensFilesInItsOwnTemporaryFolder(t *testing.T) {
	work := t.TempDir()
	scratch, err := newTurnScratch("", "", "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = scratch.close() })
	channel := claudeChannel{parent: &Claude{}, shellScratch: scratch, opts: SessionOptions{Role: "worker", WritableRoot: work, AllowWorkerNetwork: true}}
	args, err := channel.args([]byte(echoSchema))
	if err != nil {
		t.Fatal(err)
	}
	var opened []string
	for i, arg := range args {
		if arg == "--add-dir" {
			opened = append(opened, args[i+1])
		}
	}
	if !slices.Equal(opened, []string{scratch.tmp()}) { // not the home beside it, nor the file with the shell's settings
		t.Fatalf("Claude can open %v besides the copy, want only %s", opened, scratch.tmp())
	}
}
