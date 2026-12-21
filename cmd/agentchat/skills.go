package main

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/TKrisee/agent-chat/internal/server"
	"github.com/TKrisee/agent-chat/internal/skills"
	"github.com/TKrisee/agent-chat/internal/store"
	"github.com/TKrisee/agent-chat/seed"
)

func openSkillLibrary(ctx context.Context, dataDirectory string, database *store.Store, handler *server.Server) (*skills.Manager, error) {
	embedded, err := fs.Sub(seed.Files, "skills")
	if err != nil {
		return nil, err
	}
	manager, err := skills.Open(ctx, dataDirectory, database, embedded)
	if err != nil {
		return nil, err
	}
	manager.SetLocalDiscovery(macSkillRoots)
	handler.SetSkillBridge(manager)
	go manager.RunRefresh(ctx)
	return manager, nil
}

// macSkillRoots is evaluated only by the explicit import scan endpoint.
func macSkillRoots() []skills.LocalRoot {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil
	}
	roots := []skills.LocalRoot{
		{Path: filepath.Join(home, ".claude", "skills"), Label: "Claude Code"},
		{Path: filepath.Join(home, ".codex", "skills"), Label: "Codex"},
	}
	for _, provider := range []string{".claude", ".codex"} {
		pattern := filepath.Join(home, provider, "plugins", "cache", "*", "*", "*", "skills")
		dirs, _ := filepath.Glob(pattern)
		for _, dir := range dirs {
			if len(roots) >= 100 {
				return roots
			}
			roots = append(roots, skills.LocalRoot{Path: dir, Label: "Installed plugin"})
		}
	}
	return roots
}
