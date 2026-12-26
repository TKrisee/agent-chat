package runner

import (
	"context"
	"encoding/json"
	"errors"
	"time"
)

func (c *Codex) threadMCPConfig(ctx context.Context, opts SessionOptions) (map[string]any, error) {
	proxy := opts.MCPProxy
	// Empty tables do not replace inherited layered settings.
	raw, err := c.w.request(ctx, "config/read", map[string]any{"includeLayers": false, "cwd": opts.CWD})
	if err != nil {
		return nil, errors.New("cannot establish Codex MCP scope")
	}
	var response struct {
		Config *struct {
			MCPServers map[string]struct{} `json:"mcp_servers"`
		} `json:"config"`
	}
	if json.Unmarshal([]byte(raw), &response) != nil || response.Config == nil {
		return nil, errors.New("cannot verify Codex MCP scope")
	}
	servers := make(map[string]any, len(response.Config.MCPServers)+1)
	for name := range response.Config.MCPServers {
		servers[name] = map[string]bool{"enabled": false}
	}
	if proxy != nil {
		if _, collision := servers[mcpProxyName]; collision {
			return nil, errors.New("app MCP name overlaps inherited Codex configuration")
		}
		servers[mcpProxyName] = map[string]any{"enabled": true, "url": proxy.URL,
			"http_headers":                map[string]string{"Authorization": "Bearer " + proxy.Token},
			"default_tools_approval_mode": "approve",
			// The app gives a project's MCP servers 15 of them to start.
			"startup_timeout_sec": 30,
			// A project's own MCP servers get 200 seconds.
			"tool_timeout_sec": max(200, int(opts.ToolTimeout/time.Second)),
		}
	}
	return servers, nil
}
