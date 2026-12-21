package mcpproxy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type toolRoute struct {
	server, name string
	tool         *mcp.Tool
}

func (s *Session) receive(next mcp.MethodHandler) mcp.MethodHandler {
	return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
		if s.ctx.Err() != nil {
			return nil, errors.New("MCP session closed")
		}
		switch method {
		case "initialize", "notifications/initialized", "ping", "notifications/cancelled", "subscriptions/listen":
		case "tools/list":
			if err := s.refresh(ctx); err != nil {
				return nil, err
			}
		case "tools/call":
		default:
			return nil, errors.New("MCP proxy only exposes approved tools")
		}
		return next(ctx, method, req)
	}
}

func (s *Session) refreshChanged() {
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-s.changed:
			ctx, cancel := context.WithTimeout(s.ctx, 15*time.Second)
			_ = s.refresh(ctx)
			cancel()
		}
	}
}

func (s *Session) refresh(ctx context.Context) error {
	s.refreshMu.Lock()
	defer s.refreshMu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if ctx.Err() != nil || s.ctx.Err() != nil {
		return errors.New("MCP session closed")
	}

	routes := make(map[string]toolRoute)
	for name, tool := range s.internal {
		routes[name] = toolRoute{name: name, tool: &mcp.Tool{Name: name, Description: tool.Description, InputSchema: tool.InputSchema}}
	}
	var unavailable bool
	for name, u := range s.upstreams {
		tools, err := u.list(ctx, s)
		if err != nil {
			unavailable = true
			continue
		}
		for _, tool := range tools {
			if tool == nil || !validName(tool.Name) || tool.InputSchema == nil {
				continue
			}
			advertised := name + "__" + tool.Name
			if _, duplicate := routes[advertised]; duplicate {
				s.replaceTools(nil)
				return errors.New("MCP tool namespace collision")
			}
			// Do not forward upstream metadata or prompt/resource registrations.
			public := &mcp.Tool{Name: advertised, Description: tool.Description, Title: tool.Title, InputSchema: tool.InputSchema, OutputSchema: tool.OutputSchema}
			if u.containsKnownSecret(public) {
				continue
			}
			routes[advertised] = toolRoute{server: name, name: tool.Name, tool: public}
		}
	}
	if ctx.Err() != nil || s.ctx.Err() != nil {
		return errors.New("MCP tool discovery timed out")
	}
	s.replaceTools(routes)
	if unavailable && len(routes) == 0 {
		return errors.New("approved MCP tools are unavailable")
	}
	return nil
}

func (s *Session) replaceTools(routes map[string]toolRoute) {
	s.registryMu.Lock()
	defer s.registryMu.Unlock()
	if s.ctx.Err() != nil {
		return
	}
	for name := range s.tools {
		if _, exists := routes[name]; !exists {
			s.downstream.RemoveTools(name)
		}
	}
	for name, route := range routes {
		if old, exists := s.tools[name]; exists && reflect.DeepEqual(old, route) {
			continue
		}
		s.downstream.AddTool(route.tool, func(ctx context.Context, request *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return s.call(ctx, name, route, request)
		})
	}
	s.tools = routes
}

func (u *upstreamSession) list(ctx context.Context, s *Session) ([]*mcp.Tool, error) {
	client, err := u.connect(ctx, s)
	if err != nil {
		return nil, err
	}
	var tools []*mcp.Tool
	var cursor string
	for page := 0; page < 16; page++ {
		result, err := client.ListTools(ctx, &mcp.ListToolsParams{Cursor: cursor})
		if err != nil || result == nil {
			return nil, errors.New("MCP tool discovery failed")
		}
		tools = append(tools, result.Tools...)
		if len(tools) > 2048 {
			break
		}
		if result.NextCursor == "" {
			return tools, nil
		}
		if result.NextCursor == cursor {
			break
		}
		cursor = result.NextCursor
	}
	return nil, errors.New("MCP tool catalog exceeded its scope")
}

func (s *Session) call(ctx context.Context, name string, expected toolRoute, request *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	if request == nil || request.Params == nil || request.Params.Name != name || request.Params.RequestState != "" || len(request.Params.InputResponses) != 0 {
		return nil, errors.New("invalid or interactive MCP tool input")
	}
	s.registryMu.Lock()
	current, registered := s.tools[name]
	s.registryMu.Unlock()
	if !registered || current.server != expected.server || current.name != expected.name || s.ctx.Err() != nil {
		return nil, errors.New("MCP tool is not in the approved session")
	}
	if current.server == "" {
		return s.callInternal(ctx, current.name, request)
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	stop := context.AfterFunc(s.ctx, cancel)
	defer stop()
	upstream := s.upstreams[current.server]
	client, err := upstream.connect(ctx, s)
	if err != nil {
		return nil, err
	}
	if ctx.Err() != nil || s.ctx.Err() != nil || !s.sameCWD() {
		return nil, errors.New("MCP call scope is no longer available")
	}
	if activity := s.scope.Activity; activity != nil {
		activity(current.server, current.name, true)
		defer activity(current.server, current.name, false)
	}
	result, err := client.CallTool(ctx, &mcp.CallToolParams{Name: current.name, Arguments: request.Params.Arguments})
	if err != nil || result == nil {
		return nil, errors.New("MCP upstream call failed")
	}
	if result.NeedsInput() {
		return nil, errors.New("MCP tool requires unsupported interactive input")
	}
	if upstream.containsKnownSecret(result) {
		return nil, errors.New("MCP upstream response contains a protected value")
	}
	return result, nil
}

func (u *upstreamSession) containsKnownSecret(value any) bool {
	if len(u.spec.Env) == 0 && len(u.spec.Headers) == 0 && u.secrets.empty() {
		return false
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		return true
	}
	if u.secrets.contains(encoded) {
		return true
	}
	for name, secret := range u.spec.Headers {
		if containsValue(encoded, secret) {
			return true
		}
		if strings.EqualFold(name, "authorization") {
			_, value, ok := strings.Cut(secret, " ")
			if ok && containsValue(encoded, value) {
				return true
			}
		}
	}
	for _, secret := range u.spec.Env {
		if containsValue(encoded, secret) {
			return true
		}
	}
	return false
}

func containsValue(encoded []byte, secret string) bool {
	if secret == "" {
		return false
	}
	quoted, _ := json.Marshal(secret)
	if len(secret) >= 4 {
		quoted = quoted[1 : len(quoted)-1]
	}
	return bytes.Contains(encoded, quoted)
}

func (s *Session) callInternal(ctx context.Context, name string, request *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	tool, ok := s.internal[name]
	if !ok {
		return nil, errors.New("MCP tool is not in the approved session")
	}
	timeout := tool.Timeout
	if timeout <= 0 {
		timeout = 2 * time.Minute
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	stop := context.AfterFunc(s.ctx, cancel)
	defer stop()
	if !s.sameCWD() {
		return nil, errors.New("MCP call scope is no longer available")
	}
	if activity := s.scope.Activity; activity != nil {
		activity(InternalServer, name, true)
		defer activity(InternalServer, name, false)
	}
	arguments := request.Params.Arguments
	if arguments == nil {
		arguments = json.RawMessage("{}")
	}
	text, err := tool.Handle(ctx, arguments)
	if err != nil {
		return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: err.Error()}}}, nil
	}
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: text}}}, nil
}
