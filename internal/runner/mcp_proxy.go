package runner

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"time"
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
	if (opts.Role != "lead" && opts.Role != "worker") || (opts.Role == "worker" && opts.ReplyOnly) {
		return errors.New("MCP proxy is outside the channel role scope")
	}
	return nil
}

type privateMCPConfig struct{ dir, path string }

func writePrivateMCPConfig(proxy *MCPProxy, toolTimeout time.Duration) (*privateMCPConfig, error) {
	if proxy == nil {
		return nil, nil
	}
	dir, err := os.MkdirTemp("", "slop-machine-claude-mcp-")
	if err != nil {
		return nil, errors.New("cannot allocate private Claude MCP configuration")
	}
	// Claude's Read and Edit rules and its sandbox lists keep Claude out of
	// this folder; they match its real, long-form path.
	config := &privateMCPConfig{dir: dir}
	if config.dir, err = filepath.EvalSymlinks(dir); err != nil {
		return nil, errors.Join(errors.New("cannot allocate private Claude MCP configuration"), os.Remove(dir))
	}
	config.path = filepath.Join(config.dir, "mcp.json")
	server := map[string]any{"type": "http", "url": proxy.URL, "headers": map[string]string{"Authorization": "Bearer " + proxy.Token}}
	if toolTimeout > 0 {
		// Claude applies this per-server timeout to both HTTP requests
		// and the minimum idle window. The proxy still times each tool.
		server["timeout"] = max(time.Minute, toolTimeout).Milliseconds()
	}
	data, err := json.Marshal(map[string]any{"mcpServers": map[string]any{mcpProxyName: server}})
	if err != nil || os.WriteFile(config.path, data, 0600) != nil {
		return nil, errors.Join(errors.New("cannot write private Claude MCP configuration"), config.remove())
	}
	return config, nil
}

func (c *privateMCPConfig) remove() error {
	if c == nil {
		return nil
	}
	if os.RemoveAll(c.dir) != nil {
		return errors.New("cannot clean private Claude MCP configuration")
	}
	return nil
}

func unwrapRunnerChannel(channel Channel) Channel {
	if wrapped, ok := channel.(interface{ Unwrap() Channel }); ok {
		return wrapped.Unwrap()
	}
	return channel
}
