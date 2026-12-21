package runner

import (
	"bytes"
	"encoding/json"
	"errors"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// MCPProxy is the sole, session-scoped MCP transport visible to either CLI.
type MCPProxy struct {
	URL   string
	Token string `json:"-"`
}

const mcpProxyName = "agentchat"

func (opts SessionOptions) validateMCPProxy() error {
	proxy := opts.MCPProxy
	if proxy == nil {
		return nil
	}
	if opts.NoTools || (opts.Role != "lead" && opts.Role != "worker") || (opts.Role == "worker" && opts.ReplyOnly) {
		return errors.New("MCP proxy is outside the channel role scope")
	}
	endpoint, err := url.Parse(proxy.URL)
	if err != nil || endpoint.Scheme != "http" || endpoint.User != nil || endpoint.Port() == "" ||
		endpoint.Path != "/api/mcp/proxy" || endpoint.RawPath != "" || endpoint.RawQuery != "" || endpoint.ForceQuery || endpoint.Fragment != "" {
		return errors.New("invalid loopback MCP proxy URL")
	}
	ip := net.ParseIP(endpoint.Hostname())
	if ip == nil || !ip.IsLoopback() || len(proxy.Token) < 16 || len(proxy.Token) > 128 {
		return errors.New("invalid loopback MCP proxy authorization")
	}
	for _, r := range proxy.Token {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_') {
			return errors.New("invalid loopback MCP proxy authorization")
		}
	}
	return nil
}

func (p *MCPProxy) contains(text string) bool {
	return p != nil && p.Token != "" && strings.Contains(text, p.Token)
}

func (p *MCPProxy) safeError(err error) error {
	if err != nil && p.contains(err.Error()) {
		return errors.New("MCP proxy provider request failed")
	}
	return err
}

func (p *MCPProxy) safeEvent(event Event) Event {
	if p == nil {
		return event
	}
	if p.contains(event.Text) {
		event.Text = "MCP session authorization hidden"
	}
	if bytes.Contains(event.Data, []byte(p.Token)) {
		event.Data = nil
	}
	if event.Command != nil && (p.contains(event.Command.Output) || p.contains(event.Command.Command)) {
		command := *event.Command
		command.Output = ""
		if p.contains(command.Command) {
			command.Command = ""
			command.ExitCode = nil
		}
		event.Command = &command
	}
	if event.Activity != nil && (p.contains(event.Activity.Path) || p.contains(event.Activity.Label)) {
		activity := *event.Activity
		activity.Path = ""
		activity.Label = "Using a tool"
		event.Activity = &activity
	}
	return event
}

type privateMCPConfig struct {
	dir, path string
	once      sync.Once
	err       error
}

func writePrivateMCPConfig(proxy *MCPProxy) (*privateMCPConfig, error) {
	if proxy == nil {
		return nil, nil
	}
	root, err := claudeCheckTempRoot()
	if err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp(root, "agentchat-claude-mcp-")
	if err != nil {
		return nil, errors.New("cannot allocate private Claude MCP configuration")
	}
	config := &privateMCPConfig{dir: dir, path: filepath.Join(dir, "mcp.json")}
	data, err := json.Marshal(map[string]any{"mcpServers": map[string]any{mcpProxyName: map[string]any{
		"type": "http", "url": proxy.URL, "headers": map[string]string{"Authorization": "Bearer " + proxy.Token},
	}}})
	if err != nil || os.WriteFile(config.path, data, 0600) != nil {
		return nil, errors.Join(errors.New("cannot write private Claude MCP configuration"), config.remove())
	}
	return config, nil
}

func (c *privateMCPConfig) remove() error {
	if c == nil {
		return nil
	}
	c.once.Do(func() {
		if os.RemoveAll(c.dir) != nil {
			c.err = errors.New("cannot clean private Claude MCP configuration")
		}
	})
	return c.err
}

func unwrapRunnerChannel(channel Channel) Channel {
	if wrapped, ok := channel.(interface{ Unwrap() Channel }); ok {
		return wrapped.Unwrap()
	}
	return channel
}
