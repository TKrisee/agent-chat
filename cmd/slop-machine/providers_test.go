package main

import (
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/TKrisee/slop-machine/internal/runner"
	"github.com/TKrisee/slop-machine/internal/store"
)

// fakeCLI writes a shell script that stands in for a provider's CLI.
func fakeCLI(t *testing.T, script string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the fake CLI is a shell script")
	}
	path := filepath.Join(t.TempDir(), "cli")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+script), 0o700); err != nil {
		t.Fatal(err)
	}
	return path
}

// readFakeClaude reads a Claude Code that gives these answers to initialize
// and get_usage.
func readFakeClaude(t *testing.T, about, usage string) account {
	t.Helper()
	answer := func(id, response string) string {
		return `{"type":"control_response","response":{"subtype":"success","request_id":"` + id + `","response":` + strings.ReplaceAll(response, "\n", "") + `}}` + "\n"
	}
	path := fakeCLI(t, "[ \"$1\" = --version ] && echo '2.1.353 (Claude Code)' && exit\ncat >/dev/null\ncat <<'EOF'\n"+
		answer("account", about)+answer("usage", usage)+"EOF\n")
	claude, err := runner.NewClaude(t.Context(), runner.Config{Executable: path})
	if err != nil {
		t.Fatal(err)
	}
	var got account
	readClaude(t.Context(), claude, &got)
	return got
}

const claudeModels = `{"models":[
 {"value":"default","resolvedModel":"claude-opus-5-6","displayName":"Default (recommended)","supportedEffortLevels":["low","high"]},
 {"value":"opus","resolvedModel":"claude-opus-5-6","displayName":"Opus 5.6","supportedEffortLevels":["low","high"]},
 {"value":"claude-opus-4-8","resolvedModel":"claude-opus-4-8","displayName":"Opus 4.8","supportedEffortLevels":["low","high"]}],
 "account":{"subscriptionType":"Claude Pro"}}`

func TestClaudeReportsItsModelsAndUsage(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	reset, measured := now.Add(time.Hour).Format(time.RFC3339), now.Add(-time.Minute).Format(time.RFC3339)
	limits := func(five, extra string) string {
		return `{"rate_limits":{"five_hour":{"utilization":` + five + `,"resets_at":"` + reset + `"},"seven_day":{"utilization":39,"resets_at":null},
 "seven_day_opus":null,"extra_usage":{"is_enabled":` + extra + `},"seven_day_breakdown":{"as_of":"` + measured + `"}}}`
	}
	got := readFakeClaude(t, claudeModels, limits("43", "false"))
	if len(got.status.Models) != 1 || got.status.Models[0].ID != "opus" || got.status.Models[0].Label != "Opus 5.6" ||
		len(got.status.Models[0].Efforts) != 2 || got.status.SignInState != "signed_in" {
		t.Fatalf("account: %+v", got.status)
	}
	if len(got.windows) != 2 || got.windows[0] != (store.UsageWindow{Name: "5 h", UsedPct: 43, ResetsAt: reset}) ||
		got.windows[1] != (store.UsageWindow{Name: "week", UsedPct: 39}) || got.blocked || !got.at.Equal(now.Add(-time.Minute)) {
		t.Fatalf("usage: %+v", got)
	}
	// A full window stops the account, unless it may use paid extra usage.
	if got := readFakeClaude(t, claudeModels, limits("100", "false")); !got.blocked {
		t.Fatal("a used-up account isn't blocked")
	}
	if got := readFakeClaude(t, claudeModels, limits("100", "true")); got.blocked {
		t.Fatal("an account with extra usage is blocked")
	}
}

func TestClaudeWithoutASubscription(t *testing.T) {
	out := readFakeClaude(t, `{"models":[],"account":{"tokenSource":"none"}}`, `{"rate_limits":null}`)
	if out.status.SignInState != "signed_out" || out.windows != nil || !out.at.IsZero() {
		t.Fatalf("signed out: %+v", out)
	}
	key := readFakeClaude(t, `{"models":[],"account":{"tokenSource":"none","apiKeySource":"ANTHROPIC_API_KEY"}}`, `{"rate_limits":null}`)
	if key.status.SignInState != "signed_in" || key.fresh() {
		t.Fatalf("API key: %+v", key)
	}
}

func TestCodexReportsItsModelsAndUsage(t *testing.T) {
	reset := time.Now().Add(time.Hour).Unix()
	path := fakeCLI(t, `[ "$1" = --version ] && echo 'codex-cli 0.177.1' && exit
while read -r line; do
 id=$(printf '%s' "$line" | sed -n 's/.*"id":\([0-9]*\).*/\1/p')
 case "$line" in
 *'"account/read"'*) result='{"account":null,"requiresOpenaiAuth":true}' ;;
 *'"model/list"'*) result='{"data":[{"model":"new","displayName":"New","isDefault":true,"supportedReasoningEfforts":[{"reasoningEffort":"low"},{"reasoningEffort":"high"}]},{"model":"secret","hidden":true}]}' ;;
 *'"account/rateLimits/read"'*) result='{"ordinaryUsageAllowed":false,"rateLimits":{"primary":{"usedPercent":27,"windowDurationMins":300},"secondary":{"usedPercent":100,"windowDurationMins":10080,"resetsAt":`+strconv.FormatInt(reset, 10)+`}}}' ;;
 *) result='{}' ;;
 esac
 [ -n "$id" ] && printf '{"id":%s,"result":%s}\n' "$id" "$result"
done
`)
	codex, err := runner.NewCodex(t.Context(), runner.Config{Executable: path})
	if err != nil {
		t.Fatal(err)
	}
	defer codex.Close()
	var got account
	readCodex(t.Context(), codex, &got)
	if len(got.status.Models) != 1 || got.status.Models[0].ID != "new" || !got.status.Models[0].IsDefault || len(got.status.Models[0].Efforts) != 2 ||
		got.status.SignInState != "signed_out" {
		t.Fatalf("account: %+v", got.status)
	}
	if len(got.windows) != 2 || got.windows[0] != (store.UsageWindow{Name: "5 h", UsedPct: 27}) || got.windows[1].Name != "week" ||
		got.windows[1].ResetsAt != time.Unix(reset, 0).UTC().Format(time.RFC3339) || !got.blocked || !got.fresh() {
		t.Fatalf("usage: %+v", got)
	}
}

func TestRuntimeWithoutAgentRunsReportsStorageButNoProviders(t *testing.T) {
	p := runtimeWith(t, nil)
	if err := os.WriteFile(filepath.Join(p.data, "blob"), make([]byte, 1<<20), 0o600); err != nil {
		t.Fatal(err)
	}
	p.measureStorage(t.Context())
	view := p.view(t.Context())
	if view.Providers != nil || view.Usage == nil || len(view.Usage) != 0 || view.Storage.AppDataGB < 0.001 {
		t.Fatalf("view before provider discovery: %+v", view)
	}
}
