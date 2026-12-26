package checkscratch

import (
	"os"
	"path/filepath"
	"runtime"
	"strconv"
)

// Env is what an agent's commands and the checks share of their environment.
//
// Package managers keep what they download in cache, the project's own
// folder for that: a run's home is private or read-only, so it holds none.
//
// Git sends a push to a server nowhere: only the app pushes. Fetching works,
// and so does a push to a folder, which a project's own tests may do. On
// Windows it needs to be told that paths may be long.
//
// Programs on Windows also look up the home's folders and the system's by
// name.
func Env(home, cache string) map[string]string {
	const push = "url./only-slop-machine-pushes/.pushInsteadOf"
	config := [][2]string{{push, "https://"}, {push, "http://"}, {push, "ssh://"}, {push, "git@"}, {"core.longpaths", "true"}}
	env := map[string]string{"GIT_CONFIG_COUNT": strconv.Itoa(len(config)), "HOME": home, "USERPROFILE": home}
	for i, setting := range config {
		env["GIT_CONFIG_KEY_"+strconv.Itoa(i)], env["GIT_CONFIG_VALUE_"+strconv.Itoa(i)] = setting[0], setting[1]
	}
	if cache != "" {
		env["XDG_CACHE_HOME"] = cache
		env["GOCACHE"], env["GOMODCACHE"] = filepath.Join(cache, "go-build"), filepath.Join(cache, "go-mod")
		env["npm_config_cache"], env["PIP_CACHE_DIR"] = filepath.Join(cache, "npm"), filepath.Join(cache, "pip")
	}
	if runtime.GOOS == "windows" {
		env["APPDATA"], env["LOCALAPPDATA"] = appData(home)
		for _, name := range []string{"SystemRoot", "ComSpec", "PATHEXT", "OS", "SystemDrive", "ProgramData", "ProgramFiles", "ProgramFiles(x86)"} {
			env[name] = os.Getenv(name)
		}
	}
	return env
}

func appData(home string) (roaming, local string) {
	return filepath.Join(home, "AppData", "Roaming"), filepath.Join(home, "AppData", "Local")
}

// MakeHome makes a private home and the folders that programs expect in it.
func MakeHome(home string) error {
	if runtime.GOOS != "windows" {
		return os.MkdirAll(home, 0o700)
	}
	roaming, local := appData(home)
	if err := os.MkdirAll(roaming, 0o700); err != nil {
		return err
	}
	return os.MkdirAll(local, 0o700)
}
