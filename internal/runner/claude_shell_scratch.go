package runner

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

type claudeShellScratch struct {
	root, private, writable, envFile string
	once                             sync.Once
	err                              error
}

func newClaudeShellScratch(home string) (*claudeShellScratch, error) {
	temp, err := claudeCheckTempRoot()
	if err != nil {
		return nil, err
	}
	root, err := os.MkdirTemp(temp, "agentchat-claude-shell-")
	if err != nil {
		return nil, err
	}
	s := &claudeShellScratch{root: root, private: filepath.Join(root, "private"), writable: filepath.Join(root, "scratch")}
	s.envFile = filepath.Join(s.private, "env.sh")
	for _, dir := range []string{s.private, filepath.Join(s.writable, "home"), filepath.Join(s.writable, "tmp"), filepath.Join(s.writable, "cache")} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			return nil, errors.Join(err, s.remove())
		}
	}
	if err := os.WriteFile(s.envFile, []byte(claudeShellExports(s.writable, home)), 0400); err != nil {
		return nil, errors.Join(err, s.remove())
	}
	return s, nil
}

func (s *claudeShellScratch) remove() error {
	if s == nil {
		return nil
	}
	s.once.Do(func() { s.err = (workerScratch{path: s.root}).remove() })
	return s.err
}

func claudeShellExports(scratch, home string) string {
	privateHome := filepath.Join(scratch, "home")
	if home == "" {
		home = privateHome
	}
	tmp, cache := filepath.Join(scratch, "tmp"), filepath.Join(scratch, "cache")
	var out strings.Builder
	for _, value := range [][2]string{
		{"HOME", home}, {"TMPDIR", tmp}, {"TMP", tmp}, {"TEMP", tmp},
		{"XDG_CONFIG_HOME", privateHome}, {"XDG_CACHE_HOME", cache},
		{"GOCACHE", filepath.Join(cache, "go-build")}, {"GOMODCACHE", filepath.Join(cache, "go-mod")},
		{"npm_config_cache", filepath.Join(cache, "npm")},
	} {
		out.WriteString("export " + value[0] + "=" + quoteCheckArgument(value[1]) + "\n")
	}
	return out.String()
}
