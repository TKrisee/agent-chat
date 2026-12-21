package runner

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestCodexScopesOnlyAppMCPProxy(t *testing.T) {
	c, _ := startFixture(t, time.Second)
	dir := t.TempDir()
	proxy := &MCPProxy{URL: "http://127.0.0.1:12345/api/mcp/proxy", Token: "syntheticOnlyFixtureKey"}
	if _, err := c.Open(t.Context(), SessionOptions{CWD: dir, Role: "intake", MCPProxy: proxy}); err == nil {
		t.Fatal("intake obtained MCP")
	}
	if _, err := c.Open(t.Context(), SessionOptions{CWD: dir, Role: "lead", NoTools: true, MCPProxy: proxy}); err == nil {
		t.Fatal("tool-free role obtained MCP")
	}
	channel := openFixture(t, c, SessionOptions{CWD: dir, Role: "lead", MCPProxy: proxy, DeveloperInstructions: "proxy fixture"})
	defer channel.Close(t.Context())
	// Fixture requires inherited servers disabled even for a normal no-proxy thread.
	off := openFixture(t, c, SessionOptions{CWD: dir, Role: "worker"})
	defer off.Close(t.Context())
}

func TestClaudeProxyUsesPrivateConfigAndScopedTools(t *testing.T) {
	c := newClaudeFixture(t, time.Second)
	proxy := &MCPProxy{URL: "http://127.0.0.1:12345/api/mcp/proxy", Token: "syntheticOnlyFixtureKey"}
	channel, err := c.Open(t.Context(), SessionOptions{CWD: t.TempDir(), Role: "lead", MCPProxy: proxy})
	if err != nil {
		t.Fatal(err)
	}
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
	if err != nil || !filepath.IsAbs(config) || info.Mode().Perm() != 0600 || !strings.Contains(string(data), proxy.Token) {
		t.Fatal("missing private proxy config")
	}
	var settings struct{ Permissions struct{ Allow []string } }
	if err := json.Unmarshal([]byte(args[slices.Index(args, "--settings")+1]), &settings); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(settings.Permissions.Allow, "mcp__agentchat__*") || !concrete.allowedTool("mcp__agentchat__remote__check") || concrete.allowedTool("mcp__inherited__check") {
		t.Fatal("Claude proxy tool scope is incorrect")
	}
	if err := channel.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(config); !os.IsNotExist(err) {
		t.Fatal("private proxy config survived channel teardown")
	}
}
