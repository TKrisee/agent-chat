package runner

import (
	"context"
	"encoding/json"
	"errors"
)

func (c *Codex) threadMCPConfig(ctx context.Context, cwd string, proxy *MCPProxy) (map[string]any, error) {
	// Empty tables do not replace inherited layered settings.
	raw, err := c.w.request(ctx, "config/read", map[string]any{"includeLayers": false, "cwd": cwd})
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
			// App tools may wait up to three minutes for a consultation.
			"tool_timeout_sec": 200,
		}
	}
	return servers, nil
}

func toolFreeFeatures() map[string]bool {
	return map[string]bool{"shell_tool": false, "unified_exec": false, "multi_agent": false,
		"multi_agent_v2": false, "sleep_tool": false, "tool_suggest": false}
}
