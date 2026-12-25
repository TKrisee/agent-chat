package checkscratch

import (
	"path/filepath"
	"strconv"
)

// Env is what an agent's commands and the checks share of their environment.
//
// Package managers keep what they download in cache, the project's own
// folder for that: a run's home is private or read-only, so it holds none.
//
// Git sends a push to a server nowhere: only the app pushes. Fetching works,
// and so does a push to a folder, which a project's own tests may do.
func Env(cache string) map[string]string {
	servers := []string{"https://", "http://", "ssh://", "git@"}
	env := map[string]string{"GIT_CONFIG_COUNT": strconv.Itoa(len(servers))}
	for i, server := range servers {
		env["GIT_CONFIG_KEY_"+strconv.Itoa(i)] = "url./only-slop-machine-pushes/.pushInsteadOf"
		env["GIT_CONFIG_VALUE_"+strconv.Itoa(i)] = server
	}
	if cache != "" {
		env["XDG_CACHE_HOME"] = cache
		env["GOCACHE"], env["GOMODCACHE"] = filepath.Join(cache, "go-build"), filepath.Join(cache, "go-mod")
		env["npm_config_cache"], env["PIP_CACHE_DIR"] = filepath.Join(cache, "npm"), filepath.Join(cache, "pip")
	}
	return env
}
