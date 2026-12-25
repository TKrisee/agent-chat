package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/TKrisee/slop-machine/internal/runner"
	"github.com/TKrisee/slop-machine/internal/store"
)

func TestStartupReportsMissingAndOldProviderVersions(t *testing.T) {
	for _, test := range []struct {
		name, codex, claude   string
		wantCodex, wantClaude string
	}{
		{"missing Codex and old Claude", "", "2.1.247 (Claude Code)", "missing from PATH", "2.1.247 is too old"},
		{"old Codex and missing Claude", "codex-cli 0.177.0", "", "0.177.0 is too old", "missing from PATH"},
	} {
		t.Run(test.name, func(t *testing.T) {
			root, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			bin := filepath.Join(root, "bin")
			if err := os.Mkdir(bin, 0700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", bin)
			for name, version := range map[string]string{"codex": test.codex, "claude": test.claude} {
				if version == "" {
					continue
				}
				script := "#!/bin/sh\n[ \"$#\" = 1 ] && [ \"$1\" = --version ] || exit 99\nprintf '%s\\n' '" + version + "'\n"
				if err := os.WriteFile(filepath.Join(bin, name), []byte(script), 0700); err != nil {
					t.Fatal(err)
				}
			}
			db, err := store.Open(filepath.Join(root, "state.sqlite3"), nil)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			providers := &providerRuntime{database: db, data: root}
			if _, err := openAgentRuns(t.Context(), providers, nil, nil, mcpBinding{}); err == nil {
				t.Fatal("startup passed without a usable provider")
			}
			for name, want := range map[string]string{"codex": test.wantCodex, "claude": test.wantClaude} {
				value := providers.account(name).status
				if !strings.Contains(value.Note, want) ||
					(name == "codex" && !strings.Contains(value.Note, "0.177.1")) ||
					(name == "claude" && !strings.Contains(value.Note, runner.MinimumClaudeVersion)) {
					t.Fatalf("unexpected %s startup note: %q", name, value.Note)
				}
				if value.Installed != strings.Contains(want, "too old") {
					t.Fatalf("unexpected %s installed flag: %v", name, value.Installed)
				}
			}
			if test.codex != "" && providers.account("codex").status.Version != "0.177.0" {
				t.Fatal("Codex version was lost")
			}
			if test.claude != "" && providers.account("claude").status.Version != "2.1.247" {
				t.Fatal("Claude version was lost")
			}
		})
	}
}
