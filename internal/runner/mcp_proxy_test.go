package runner

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestCodexScopesOnlyAppMCPProxy(t *testing.T) {
	c := startCodex(t)
	dir := t.TempDir()
	proxy := &MCPProxy{URL: "http://127.0.0.1:12345/api/mcp/proxy", Token: "syntheticOnlyFixtureKey"}
	if _, err := c.Open(t.Context(), SessionOptions{CWD: dir, Role: "intake", MCPProxy: proxy}); err == nil {
		t.Fatal("intake obtained MCP")
	}
	channel := openChannel(t, c, SessionOptions{CWD: dir, Role: "lead", MCPProxy: proxy, DeveloperInstructions: "proxy fixture"})
	defer channel.Close(t.Context())
}

func TestClaudeProxyUsesPrivateConfigAndScopedTools(t *testing.T) {
	c := startClaude(t, fakeClaude)
	proxy := &MCPProxy{URL: "http://127.0.0.1:12345/api/mcp/proxy", Token: "syntheticOnlyFixtureKey"}
	channel := openChannel(t, c, SessionOptions{CWD: t.TempDir(), Role: "lead", MCPProxy: proxy})
	concrete := channel.(*claudeChannel)
	defer channel.Close(t.Context())
	args, err := concrete.args([]byte(echoSchema))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(strings.Join(args, " "), proxy.Token) {
		t.Fatal("MCP token exposed in argv")
	}
	config := args[slices.Index(args, "--mcp-config")+1]
	data, err := os.ReadFile(config)
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(config)
	if err != nil || !filepath.IsAbs(config) || runtime.GOOS != "windows" && info.Mode().Perm() != 0600 || !strings.Contains(string(data), proxy.Token) {
		t.Fatal("missing private proxy config")
	}
	var settings struct {
		Permissions struct{ Allow, Deny []string }
	}
	if err := json.Unmarshal([]byte(args[slices.Index(args, "--settings")+1]), &settings); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(settings.Permissions.Allow, "mcp__agentchat__*") || !slices.Contains(args, "--strict-mcp-config") {
		t.Fatal("Claude proxy tool scope is incorrect")
	}
	// Claude matches its rules against real paths, so the rule that keeps it
	// out of the token's folder names that folder's real path.
	dir := filepath.Dir(config)
	if real, err := filepath.EvalSymlinks(dir); err != nil || real != dir || !slices.Contains(settings.Permissions.Deny, "Read(/"+claudeRulePath(dir)+"/**)") {
		t.Fatalf("token folder %s is not denied by its real path: %v", dir, settings.Permissions.Deny)
	}
	if err := channel.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(config); !os.IsNotExist(err) {
		t.Fatal("private proxy config survived channel teardown")
	}
}

func TestTheCLIWaitsForTheLongestAppTool(t *testing.T) {
	dir := t.TempDir()
	proxy := &MCPProxy{URL: "http://127.0.0.1:12345/api/mcp/proxy", Token: "syntheticOnlyFixtureKey"}
	opts := SessionOptions{
		CWD: dir, WritableRoot: dir, ProjectID: "test-project", Role: "worker", MCPProxy: proxy,
		ToolTimeout: 12*time.Minute + 30*time.Second, DeveloperInstructions: "run_check proxy fixture",
	}
	if err := opts.validateMCPProxy(); err != nil {
		t.Fatal(err)
	}
	c := startCodex(t)
	ch := openChannel(t, c, opts)
	defer ch.Close(t.Context())
	config, err := writePrivateConfig("", opts)
	if err != nil {
		t.Fatal(err)
	}
	defer config.remove()
	data, err := os.ReadFile(config.mcp())
	if err != nil {
		t.Fatal(err)
	}
	var parsed struct {
		Servers map[string]struct{ Timeout int64 } `json:"mcpServers"`
	}
	if err := json.Unmarshal(data, &parsed); err != nil || len(parsed.Servers) != 1 ||
		parsed.Servers[mcpProxyName].Timeout != opts.ToolTimeout.Milliseconds() {
		t.Fatalf("Claude check timeout is not scoped to the proxy: %v", err)
	}
}
