package runner

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

// TestFixtureProcess is invoked only by the stand-in executable wrapper.
func TestFixtureProcess(t *testing.T) {
	if os.Getenv("AGENTCHAT_FIXTURE_PROCESS") != "1" {
		return
	}
	if dir := os.Getenv("AGENTCHAT_FIXTURE_SCHEMA"); dir != "" {
		fixtureSchema(dir)
		os.Exit(0)
	}
	scanner := bufio.NewScanner(os.Stdin)
	writer := json.NewEncoder(os.Stdout)
	threadSeq, turnSeq := 0, 0
	var rejectedThread string
	for scanner.Scan() {
		var req struct {
			ID     json.RawMessage
			Method string
			Params struct {
				ThreadID, TurnID, ExpectedTurnID, ApprovalPolicy, Sandbox, Cursor, DeveloperInstructions string
				Ephemeral                                                                                bool
				Config                                                                                   struct {
					Features   map[string]bool
					MCPServers map[string]map[string]any `json:"mcp_servers"`
					WebSearch  string                    `json:"web_search"`
					Shell      struct {
						Inherit string
						Set     map[string]string
					} `json:"shell_environment_policy"`
				}

				OutputSchema struct {
					Properties map[string]struct{ Type string }
				}
				Input         []struct{ Text string }
				SandboxPolicy struct {
					Type                                                string
					NetworkAccess, ExcludeSlashTmp, ExcludeTmpdirEnvVar bool
					WritableRoots                                       []string
				}
			}
		}
		if json.Unmarshal(scanner.Bytes(), &req) != nil {
			os.Exit(90)
		}
		reply := func(result any) {
			if writer.Encode(map[string]any{"id": req.ID, "result": result}) != nil {
				os.Exit(91)
			}
		}
		thread := req.Params.ThreadID
		turn := req.Params.TurnID
		notify := func(method string, extra map[string]any) {
			extra["threadId"], extra["turnId"] = thread, turn
			if writer.Encode(map[string]any{"method": method, "params": extra}) != nil {
				os.Exit(92)
			}
		}
		complete := func(status string, detail any) {
			notify("turn/completed", map[string]any{"turn": map[string]any{"id": turn, "status": status, "error": detail}})
		}
		final := func(input string) {
			answer, _ := json.Marshal(map[string]string{"echo": input})
			notify("item/completed", map[string]any{"item": map[string]string{"id": "final", "type": "agentMessage", "phase": "final_answer", "text": string(answer)}})
			complete("completed", nil)
		}
		p := req.Params
		switch req.Method {
		case "initialize":
			reply(struct{}{})
		case "initialized":
		case "config/read":
			reply(map[string]any{"config": map[string]any{"mcp_servers": map[string]any{"synthetic": map[string]bool{"enabled": true}}}})
		case "thread/start":
			if p.Config.MCPServers["synthetic"]["enabled"] != false {
				os.Exit(97)
			}
			if p.DeveloperInstructions == "proxy fixture" {
				config := p.Config.MCPServers["agentchat"]
				headers, _ := config["http_headers"].(map[string]any)
				if len(p.Config.MCPServers) != 2 || config["enabled"] != true ||
					config["default_tools_approval_mode"] != "approve" ||
					headers["Authorization"] != "Bearer syntheticOnlyFixtureKey" {
					os.Exit(98)
				}
			}
			if p.DeveloperInstructions == "tool-free fixture" {
				shell, shellSet := p.Config.Features["shell_tool"]
				enabled, mcpSet := p.Config.MCPServers["synthetic"]["enabled"]
				if !shellSet || shell || !mcpSet || enabled != false || p.Config.WebSearch != "disabled" {
					os.Exit(87)
				}
			}
			if p.Config.Shell.Inherit != "" && (p.Config.Shell.Inherit != "none" || !filepath.IsAbs(p.Config.Shell.Set["HOME"]) || !filepath.IsAbs(p.Config.Shell.Set["TMPDIR"])) {
				os.Exit(89)
			}
			if !p.Ephemeral || p.ApprovalPolicy != "never" || p.Sandbox != "read-only" {
				os.Exit(93)
			}
			threadSeq++
			threadID := fmt.Sprintf("thread-%d-%d", os.Getpid(), threadSeq)
			if p.DeveloperInstructions == "reject unsubscribe" {
				rejectedThread = threadID
			}
			reply(map[string]any{"thread": map[string]string{"id": threadID}})
		case "thread/unsubscribe":
			if thread == rejectedThread {
				if writer.Encode(map[string]any{"id": req.ID, "error": map[string]any{"code": -32601, "message": "synthetic unsubscribe rejection"}}) != nil {
					os.Exit(96)
				}
			} else {
				reply(map[string]string{"status": "unsubscribed"})
			}
		case "turn/start":
			policy := p.SandboxPolicy
			if p.ApprovalPolicy != "never" || policy.NetworkAccess || len(p.Input) != 1 || p.OutputSchema.Properties["echo"].Type != "string" ||
				(policy.Type != "readOnly" && (policy.Type != "workspaceWrite" || !policy.ExcludeSlashTmp || !policy.ExcludeTmpdirEnvVar || len(policy.WritableRoots) != 1)) {
				os.Exit(94)
			}
			turnSeq++
			turn = fmt.Sprintf("turn-%d", turnSeq)
			switch input := p.Input[0].Text; input {
			case "progress":
				notify("item/completed", map[string]any{"item": map[string]string{"id": "reasoning", "type": "reasoning", "text": "private reasoning"}})
				notify("item/completed", map[string]any{"item": map[string]string{"id": "untyped", "type": "agentMessage", "text": "ambiguous phase"}})
				notify("item/completed", map[string]any{"item": map[string]string{"id": "commentary", "type": "agentMessage", "phase": "commentary", "text": "I found the cause."}})
				final("done")
			case "metered":
				notify("item/started", map[string]any{"item": map[string]any{"id": "command-1", "type": "commandExecution", "command": "private fixture command", "status": "inProgress"}})
				notify("error", map[string]any{"willRetry": true, "error": map[string]string{"message": "private fixture error"}})
				notify("item/completed", map[string]any{"item": map[string]any{"id": "command-1", "type": "commandExecution", "command": "private fixture command", "status": "completed", "exitCode": 0, "durationMs": 123}})
				final("done")
			case "pending":
			case "retry-limit":
				notify("error", map[string]any{"willRetry": true, "error": map[string]string{"codexErrorInfo": "rateLimitExceeded"}})
				final("recovered")
			case "limit":
				complete("failed", map[string]string{"codexErrorInfo": "usageLimitExceeded"})
			case "malformed":
				complete("completed", nil)
			default:
				final(input)
			}
			reply(map[string]any{"turn": map[string]string{"id": turn}})
		case "turn/steer":
			turn = p.ExpectedTurnID
			reply(map[string]string{"turnId": turn})
			final(p.Input[0].Text)
		case "turn/interrupt":
			reply(struct{}{})
			complete("interrupted", nil)
		case "model/list":
			if p.Cursor == "second" {
				reply(map[string]any{"data": []map[string]string{{"id": "second"}}, "nextCursor": nil})
			} else {
				reply(map[string]any{"data": []map[string]string{{"id": "first"}}, "nextCursor": "second"})
			}
		case "account/rateLimits/read":
			reply(map[string]any{"rateLimits": nil})
		case "account/read":
			reply(map[string]any{"account": nil})
		default:
			os.Exit(99)
		}
	}
	os.Exit(0)
}

func fixtureSchema(dir string) {
	write := func(name string, v any) {
		data, err := json.Marshal(v)
		if err != nil || os.WriteFile(filepath.Join(dir, name), data, 0600) != nil {
			os.Exit(97)
		}
	}
	schema := func(names ...string) map[string]any {
		fields := map[string]any{}
		for _, name := range names {
			fields[name] = struct{}{}
		}
		return map[string]any{"properties": fields}
	}
	methods := []any{}
	for _, name := range []string{"initialize", "thread/start", "thread/unsubscribe", "turn/start", "turn/steer", "turn/interrupt", "account/read", "account/rateLimits/read", "model/list"} {
		methods = append(methods, map[string]any{"properties": map[string]any{"method": map[string]any{"enum": []string{name}}}})
	}
	if os.Mkdir(filepath.Join(dir, "v2"), 0700) != nil {
		os.Exit(98)
	}
	write("ClientRequest.json", map[string]any{"oneOf": methods})
	write("v2/ThreadStartParams.json", schema("ephemeral", "cwd", "approvalPolicy", "sandbox", "config", "developerInstructions", "model"))
	turn := schema("threadId", "input", "cwd", "approvalPolicy", "sandboxPolicy", "outputSchema", "model", "effort")
	policy := func(name string, fields ...string) map[string]any {
		variant := schema(fields...)
		variant["properties"].(map[string]any)["type"] = map[string]any{"enum": []string{name}}
		return variant
	}
	writePolicies := map[string]any{"oneOf": []any{
		policy("readOnly", "networkAccess"), policy("workspaceWrite", "networkAccess", "writableRoots", "excludeSlashTmp", "excludeTmpdirEnvVar"),
	}}
	turn["definitions"] = map[string]any{"SandboxPolicy": writePolicies}
	write("v2/TurnStartParams.json", turn)
}
