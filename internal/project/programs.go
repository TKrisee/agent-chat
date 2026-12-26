package project

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/TKrisee/slop-machine/internal/mcpproxy"
)

// Programs installs what a project needs and the computer doesn't have, such
// as Node.js or a game engine. The Lead names it on the part that needs it.
// The start card says so and Start allows it; later the access card asks. The
// app then installs it, never an agent, just before the part starts.
type Programs interface {
	Find(ctx context.Context, name string) (string, error) // the error says why the app can't install it
	Missing(ctx context.Context, name string) bool
	Allow(names ...string)
	Install(ctx context.Context, name string) error
}

func (e *Engine) programTool() mcpproxy.Internal {
	return mcpproxy.Internal{
		Name: "find_programs", Description: "Look which programs are on this computer, in which version, and which the app can install. One that is too old, or that only says it isn't really installed, counts as missing.",
		InputSchema: map[string]any{
			"type": "object", "additionalProperties": false, "required": []string{"names"},
			"properties": map[string]any{"names": map[string]any{"type": "array", "minItems": 1, "maxItems": 10, "items": map[string]any{"type": "string"},
				"description": "Their command names, such as node, php or godot, with a version when only that one will do: node@22."}},
		},
		Handle: func(ctx context.Context, args json.RawMessage) (string, error) {
			var in struct{ Names []string }
			if err := json.Unmarshal(args, &in); err != nil {
				return "", errors.New("give names as a list of texts")
			}
			var out strings.Builder
			for _, name := range in.Names {
				found, err := e.cfg.Programs.Find(ctx, name)
				fmt.Fprintln(&out, found)
				if err != nil {
					fmt.Fprintln(&out, err)
				}
			}
			return out.String(), nil
		},
	}
}

// validatePrograms refuses a plan with a program the app can't install.
func (e *Engine) validatePrograms(ctx context.Context, next *plan) error {
	if next == nil {
		return nil
	}
	var asked []string // many parts can need the same program
	for _, part := range next.Parts {
		for _, need := range part.AccessNeeds {
			if (need.Access == "program") != (need.Program != "") || strings.TrimSpace(need.What) == "" {
				return fmt.Errorf("part %s: an access need says in what for the customer, and access program goes with the program's name", part.ID)
			}
			if need.Program == "" || slices.Contains(asked, need.Program) {
				continue
			}
			asked = append(asked, need.Program)
			if !e.cfg.Programs.Missing(ctx, need.Program) {
				continue
			}
			if _, err := e.cfg.Programs.Find(ctx, need.Program); err != nil {
				return fmt.Errorf("part %s: %w", part.ID, err)
			}
		}
	}
	return nil
}

// missingPrograms are the programs the unfinished parts need that the
// customer has yet to allow: their names, and what they are in plain words.
func (e *Engine) missingPrograms(ctx context.Context, s *projectState) (names []string, what string) {
	var needs []accessRequest
	s.mu.Lock()
	for _, part := range s.Plan.Parts {
		if _, done := s.Completed[part.ID]; !done {
			needs = append(needs, part.AccessNeeds...)
		}
	}
	s.mu.Unlock()
	var each, asked []string
	for _, need := range needs {
		if need.Program == "" || slices.Contains(asked, need.Program) {
			continue
		}
		asked = append(asked, need.Program)
		if e.cfg.Programs.Missing(ctx, need.Program) {
			names, each = append(names, need.Program), append(each, need.What+" ("+need.Program+")")
		}
	}
	return names, strings.Join(each, ", and ")
}

// installPrograms installs what a part needs, once the customer allowed it.
func (e *Engine) installPrograms(ctx context.Context, s *projectState, part partSpec) error {
	for _, need := range part.AccessNeeds {
		if need.Program == "" {
			continue
		}
		doing, clear := e.activity(ctx, "", "Installing "+need.What, s.ChannelID, "thread:"+s.partID(part.ID))
		err := e.cfg.Programs.Install(doing, need.Program)
		clear()
		if err != nil {
			return fmt.Errorf("the app couldn't install %s: %w", need.Program, err)
		}
	}
	return nil
}
