package runner

import (
	"cmp"
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/TKrisee/slop-machine/internal/checkscratch"
)

// turnScratch is a run's own folder outside the project copy. It holds the
// run's TMPDIR and a private home, which commands use unless the project's
// home-folder switch is on. It is emptied after every turn and removed with
// the channel, so nothing a turn wrote there outlives it. What package
// managers download goes to cache, which the project keeps.
type turnScratch struct {
	temp                *checkscratch.Temp
	operatorHome, cache string
}

func newTurnScratch(owner, operatorHome, cache string) (*turnScratch, error) {
	temp, err := checkscratch.NewTemp(owner)
	if err != nil {
		return nil, err
	}
	return &turnScratch{temp: temp, operatorHome: operatorHome, cache: cache}, nil
}

func (s *turnScratch) privateHome() string { return filepath.Join(s.temp.Path, "home") }

func (s *turnScratch) tmp() string { return filepath.Join(s.temp.Path, "tmp") }

// writable lists the folders a sandboxed command may write besides the copy.
func (s *turnScratch) writable() []string {
	folders := []string{s.privateHome(), s.tmp()}
	if s.cache != "" {
		folders = append(folders, s.cache)
	}
	return folders
}

// env is the one environment the app gives a run's commands.
func (s *turnScratch) env() map[string]string {
	tmp, env := s.tmp(), checkscratch.Env(cmp.Or(s.operatorHome, s.privateHome()), s.cache)
	maps.Copy(env, map[string]string{
		"PATH":   launchExecutablePath(),
		"TMPDIR": tmp, "TMP": tmp, "TEMP": tmp,
		"TMPPREFIX": filepath.Join(tmp, "zsh"), // zsh keeps the text of a << there, and otherwise in /tmp
	})
	return env
}

// prepare makes the run's folders before a turn.
func (s *turnScratch) prepare() error {
	if s == nil {
		return nil
	}
	for _, dir := range s.writable() {
		if err := os.MkdirAll(dir, 0700); err != nil {
			return err
		}
	}
	return checkscratch.MakeHome(s.privateHome())
}

// clear empties the scratch after a turn.
func (s *turnScratch) clear() error {
	if s == nil {
		return nil
	}
	return s.temp.Clear()
}

func (s *turnScratch) close() error {
	if s == nil {
		return nil
	}
	err := s.clear()
	if errors.Is(err, fs.ErrNotExist) {
		err = nil // already removed
	}
	return errors.Join(err, s.temp.Close())
}

// Keep only absolute launch paths. Empty or relative entries can resolve
// against the disposable repository rather than the operator's installation.
func launchExecutablePath() string {
	var dirs []string
	for _, dir := range filepath.SplitList(os.Getenv("PATH")) {
		if filepath.IsAbs(dir) && !slices.Contains(dirs, dir) {
			dirs = append(dirs, dir)
		}
	}
	for _, path := range []string{"/usr/bin", "/bin", "/usr/sbin", "/sbin"} {
		if filepath.IsAbs(path) && !slices.Contains(dirs, path) {
			dirs = append(dirs, path)
		}
	}
	return strings.Join(dirs, string(os.PathListSeparator))
}
