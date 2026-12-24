package runner

import (
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// claudeShellEnv is the file Claude's Bash sources before every command
// (CLAUDE_ENV_FILE). It sits in the scratch root, outside the folders the
// sandbox lets commands write, and is written again before each turn.
func claudeShellEnv(s *turnScratch) string { return filepath.Join(s.temp.Path, "env.sh") }

// endLeftovers ends what a command left running in its process group, as the
// app does with its own commands. Claude would lose track of it. A background
// task of Claude's keeps its shell, and ends with Claude.
const endLeftovers = `trap 'trap "" TERM; kill -- -$$ 2>/dev/null' EXIT` + "\n"

func writeClaudeShellEnv(s *turnScratch) error {
	env := s.env()
	exports := ""
	for _, name := range slices.Sorted(maps.Keys(env)) {
		exports += "export " + name + "=" + shellQuote(env[name]) + "\n"
	}
	exports += endLeftovers
	path := claudeShellEnv(s)
	_ = os.Remove(path)
	return os.WriteFile(path, []byte(exports), 0400)
}

func shellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "'\\''") + "'"
}
