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

// privateConfig is the folder with what a session's Claude process reads as
// it starts. Its connection to the app has a secret, and the instructions
// are longer than a command line may be on Windows. No agent may read what
// is in closed: every session's folder, if the app gave them one place.
type privateConfig struct{ dir, closed string }

func (c privateConfig) mcp() string          { return filepath.Join(c.dir, "mcp.json") }
func (c privateConfig) instructions() string { return filepath.Join(c.dir, "instructions.md") }

// PrivatePrefix starts the name of every session's folder.
const PrivatePrefix = "slop-machine-claude-"

// writePrivateConfig makes the folder in root, or as a temporary one.
func writePrivateConfig(root string, opts SessionOptions) (privateConfig, error) {
	dir, err := os.MkdirTemp(root, PrivatePrefix)
	if err != nil {
		return privateConfig{}, errors.New("cannot allocate private Claude configuration")
	}
	// Claude's Read and Edit rules and its sandbox lists keep Claude out of
	// this folder; they match its real, long-form path.
	config := privateConfig{dir: dir}
	if config.dir, err = filepath.EvalSymlinks(dir); err != nil {
		return privateConfig{}, errors.Join(errors.New("cannot allocate private Claude configuration"), os.Remove(dir))
	}
	config.closed = config.dir
	if root != "" {
		config.closed = filepath.Dir(config.dir)
	}
	servers := map[string]any{}
	if opts.MCPProxy != nil {
		server := map[string]any{"type": "http", "url": opts.MCPProxy.URL, "headers": map[string]string{"Authorization": "Bearer " + opts.MCPProxy.Token}}
		if opts.ToolTimeout > 0 {
			// Claude applies this per-server timeout to both HTTP requests
			// and the minimum idle window. The proxy still times each tool.
			server["timeout"] = max(time.Minute, opts.ToolTimeout).Milliseconds()
		}
		servers[mcpProxyName] = server
	}
	data, err := json.Marshal(map[string]any{"mcpServers": servers})
	if err = errors.Join(err, os.WriteFile(config.mcp(), data, 0600), os.WriteFile(config.instructions(), []byte(opts.DeveloperInstructions), 0600)); err != nil {
		return privateConfig{}, errors.Join(errors.New("cannot write private Claude configuration"), config.remove())
	}
	return config, nil
}

func (c privateConfig) remove() error {
	if os.RemoveAll(c.dir) != nil {
		return errors.New("cannot clean private Claude configuration")
	}
	return nil
}

func unwrapRunnerChannel(channel Channel) Channel {
	if wrapped, ok := channel.(interface{ Unwrap() Channel }); ok {
		return wrapped.Unwrap()
	}
	return channel
}
