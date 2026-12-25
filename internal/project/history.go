package project

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/TKrisee/slop-machine/internal/mcpproxy"
)

// historyTool lets an agent look into the project's history. Only the app
// runs Git, so without it a question about an earlier version stays open.
func (e *Engine) historyTool(s *projectState) mcpproxy.Internal {
	return mcpproxy.Internal{
		Name: "read_history", Description: "Look into the project's history, read-only: without a commit the latest commits, with one what it changed, and with two what differs between them. What the project's current work has finished is in it, and your own unfinished work isn't.",
		InputSchema: map[string]any{
			"type": "object", "additionalProperties": false,
			"properties": map[string]any{
				"commit": text("A commit, branch or tag."),
				"other":  text("The commit to compare it with."),
				"path":   text("Only this file or folder, by its path in the project folder. Long output is cut off, so name one."),
				"folder": text("The name of the project's folder to look in, when it has several."),
			},
		},
		Handle: func(ctx context.Context, args json.RawMessage) (string, error) {
			var in struct{ Commit, Other, Path, Folder string }
			if err := json.Unmarshal(args, &in); err != nil {
				return "", errors.New("commit, other, path and folder are texts")
			}
			member, err := s.member(in.Folder)
			if err != nil {
				return "", err
			}
			out, err := e.cfg.Workspaces.History(ctx, member.Repository, in.Commit, in.Other, in.Path)
			if err == nil && strings.TrimSpace(out) == "" {
				out = "Nothing."
			}
			return out, err
		},
	}
}
