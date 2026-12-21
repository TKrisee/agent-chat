package runner

import (
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

type workerScratch struct{ path string }

func reserveWorkerScratch(work string) (workerScratch, error) {
	path, err := os.MkdirTemp(work, ".agentchat-worker-")
	if err != nil {
		return workerScratch{}, err
	}
	if err := os.Remove(path); err != nil {
		return workerScratch{}, err
	}
	return workerScratch{path: path}, nil
}

func (s workerScratch) policy(home string) map[string]any {
	dirs := []string{"/usr/bin", "/bin", "/usr/sbin", "/sbin"}
	for _, name := range []string{"go", "node"} {
		if binary, err := exec.LookPath(name); err == nil && filepath.IsAbs(binary) {
			dirs = append([]string{filepath.Dir(binary)}, dirs...)
		}
	}
	env := map[string]string{
		"PATH": strings.Join(dirs, ":"), "HOME": filepath.Join(s.path, "home"), "TMPDIR": filepath.Join(s.path, "tmp"),
		"TMP": filepath.Join(s.path, "tmp"), "TEMP": filepath.Join(s.path, "tmp"),
		"XDG_CACHE_HOME": filepath.Join(s.path, "cache"), "XDG_CONFIG_HOME": filepath.Join(s.path, "home"),
		"GOCACHE": filepath.Join(s.path, "go-build"), "GOMODCACHE": filepath.Join(s.path, "go-mod"),
		"npm_config_cache": filepath.Join(s.path, "npm"), "GOPROXY": "off", "GOTOOLCHAIN": "local", "GOWORK": "off", "GOENV": "off",
		"npm_config_offline": "true",
	}
	if home != "" {
		env["HOME"] = home
	}
	return map[string]any{"inherit": "none", "set": env}
}

func (s workerScratch) create() error {
	if s.path == "" {
		return nil
	}
	if err := os.Mkdir(s.path, 0700); err != nil {
		return err
	}
	for _, name := range []string{"home", "tmp", "cache", "go-build", "go-mod", "npm"} {
		if err := os.Mkdir(filepath.Join(s.path, name), 0700); err != nil {
			return errors.Join(err, s.remove())
		}
	} // Seed the mode written by "go telemetry off" in the disposable home.
	// No Go subprocess or user configuration is needed on the turn path.
	telemetry := s.telemetryDirectory()
	if err := os.MkdirAll(telemetry, 0700); err != nil {
		return errors.Join(err, s.remove())
	}
	mode := []byte("off " + time.Now().UTC().Format(time.DateOnly))
	if err := os.WriteFile(filepath.Join(telemetry, "mode"), mode, 0600); err != nil {
		return errors.Join(err, s.remove())
	}

	return nil
}

func (s workerScratch) telemetryDirectory() string {
	config := filepath.Join(s.path, "home")
	if runtime.GOOS == "darwin" {
		config = filepath.Join(config, "Library", "Application Support")
	}
	// Outside macOS this scratch policy sets XDG_CONFIG_HOME to the same home.
	return filepath.Join(config, "go", "telemetry")
}

func (s workerScratch) remove() error {
	if s.path == "" {
		return nil
	}
	err := filepath.WalkDir(s.path, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		return os.Chmod(path, info.Mode().Perm()|0700)
	})
	if errors.Is(err, os.ErrNotExist) {
		err = nil
	}
	return errors.Join(err, os.RemoveAll(s.path))
}
