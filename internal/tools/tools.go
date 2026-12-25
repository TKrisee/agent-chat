// Package tools installs developer programs that aren't on the computer, such
// as Node.js or Godot. mise does the work: the app gives it one folder, the
// only one it can write to, and puts what it installed on the app's PATH.
package tools

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/TKrisee/slop-machine/internal/debug"
	"github.com/TKrisee/slop-machine/internal/fence"
	"github.com/TKrisee/slop-machine/internal/platform"
)

// The mise release the app downloads when the first program is asked for,
// with the checksums its maker publishes in SHASUMS256.txt.
const release = "https://github.com/jdx/mise/releases/download/v2026.12.16/mise-v2026.12.16-"

var assets = map[string][2]string{
	"darwin/arm64":  {"macos-arm64.tar.gz", "3ec9e272d3ece7deaa1170ffd962bea577cd5ed48ee26dcc1b7f7e821549824b"},
	"darwin/amd64":  {"macos-x64.tar.gz", "934b31d4a875680fc4e1c5fb18b7328912c37f96e91473371e51a1f7bf0a9494"},
	"linux/arm64":   {"linux-arm64.tar.gz", "884853a17131ca2ea2de6c418d5ac1c7307ac298203d18cb2e3444226ea297fc"},
	"linux/amd64":   {"linux-x64.tar.gz", "93ceecf987ea3d09a4fc609ffca05e1d9ec2e368f2e6615c85003d9cb1bdc041"},
	"windows/arm64": {"windows-arm64.zip", "a6321c458612991f5dd799633f2f2c9b7f962a5a1fde0800c99ff71213cbe3ea"},
	"windows/amd64": {"windows-x64.zip", "ae81de5ebda7814c01562091dddf047068d65a78d4dc3517445b7ada71172619"},
}

// A name is one of mise's own list, maybe with a version, such as node@22. A
// name with a source in it, such as github:someone/something, could be
// anybody's program.
var plain = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*(@[A-Za-z0-9._+-]+)?$`)

// Tools is the folder with the programs the app installed.
type Tools struct {
	dir     string
	busy    chan struct{} // one change to the folder at a time
	mu      sync.Mutex
	allowed map[string]bool // by the customer, since the app started
}

// Open puts what the app installed before on its PATH.
func Open(ctx context.Context, dir string) (*Tools, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	dir, err := fence.Folder(dir)
	if err != nil {
		return nil, err
	}
	_ = os.RemoveAll(filepath.Join(dir, "tmp"))
	t := &Tools{dir: dir, busy: make(chan struct{}, 1), allowed: map[string]bool{}}
	if _, err := os.Stat(t.mise()); err != nil {
		return t, nil // nothing was installed yet
	}
	if err := t.usePath(ctx); err != nil {
		slog.Warn("the programs the app installed can't be used", "error", err)
	}
	return t, nil
}

// Find says whether a program is on this computer, and what it answers to
// --version. The error says why the app can't install it.
func (t *Tools) Find(ctx context.Context, name string) (string, error) {
	if !plain.MatchString(name) { // a path would run a file of an agent's below
		return "", fmt.Errorf("%q isn't a name the app can install; give a program's plain name, such as godot or node@22", name)
	}
	command, _, _ := strings.Cut(name, "@")
	found := command + " isn't on this computer."
	if path, err := exec.LookPath(command); err == nil {
		found = fmt.Sprintf("%s is on this computer: %s, version: %s.", command, path, t.version(ctx, path))
	}
	if err := t.ready(ctx); err != nil {
		return found, err
	}
	if _, err := t.run(ctx, "install", "--dry-run", name); err != nil {
		return found, fmt.Errorf("the app can't install %s: %w", name, err)
	}
	return found + " The app can install it.", nil
}

// Missing reports whether the app may not use a program yet: it hasn't
// installed it, and the customer hasn't allowed that.
func (t *Tools) Missing(ctx context.Context, name string) bool {
	t.mu.Lock()
	allowed := t.allowed[name]
	t.mu.Unlock()
	return !allowed && !t.installed(ctx, name)
}

// Allow notes the customer's yes. After a restart before the program is
// installed, the app asks again.
func (t *Tools) Allow(names ...string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, name := range names {
		t.allowed[name] = true
	}
}

// Install installs a program, or goes back to a version it installed before.
func (t *Tools) Install(ctx context.Context, name string) error {
	if err := t.ready(ctx); err != nil {
		return err
	}
	free, err := t.lock(ctx)
	if err != nil {
		return err
	}
	defer free()
	where, err := t.run(ctx, "where", name)
	if err == nil && slices.ContainsFunc(filepath.SplitList(os.Getenv("PATH")), func(dir string) bool { return platform.Inside(where, dir) }) {
		return nil
	}
	if _, err = t.run(ctx, "use", "--global", "--pin", name); err != nil {
		return err
	}
	return t.usePath(ctx)
}

func (t *Tools) lock(ctx context.Context) (func(), error) {
	select {
	case t.busy <- struct{}{}:
		return func() { <-t.busy }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (t *Tools) installed(ctx context.Context, name string) bool {
	if !plain.MatchString(name) {
		return false
	}
	_, err := t.run(ctx, "where", name)
	return err == nil
}

// version is the first line a program of the customer's answers to --version.
// It can't write anything.
func (t *Tools) version(ctx context.Context, path string) string {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, "--version")
	cmd.Dir, cmd.WaitDelay = t.dir, time.Second
	if err := fence.Apply(cmd); err != nil {
		return "unknown"
	}
	out, _ := cmd.CombinedOutput()
	line, _, _ := strings.Cut(strings.TrimSpace(string(out)), "\n")
	return cmp.Or(line[:min(len(line), 200)], "unknown")
}

// usePath puts the installed programs first on the app's PATH, which agents,
// commands and checks get from it: the customer wanted them because what was
// there is missing or too old.
func (t *Tools) usePath(ctx context.Context) error {
	out, err := t.run(ctx, "bin-paths")
	if err != nil {
		return err
	}
	// Start on login saves the PATH with the folders of an earlier start.
	own := slices.DeleteFunc(filepath.SplitList(os.Getenv("PATH")), func(dir string) bool { return platform.Inside(t.dir, dir) })
	installed := strings.FieldsFunc(out, func(r rune) bool { return r == '\r' || r == '\n' })
	return os.Setenv("PATH", strings.Join(append(installed, own...), string(os.PathListSeparator)))
}

func (t *Tools) mise() string {
	name := "mise"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	return filepath.Join(t.dir, "mise", "bin", name)
}

// run runs mise. It sees nothing of the customer's own settings, takes only
// ready-made programs from sources that publish checksums, and never a
// recipe that runs scripts.
func (t *Tools) run(ctx context.Context, args ...string) (out string, err error) {
	defer debug.Took("mise", "args", args)(&err)
	temp := filepath.Join(t.dir, "tmp")
	if err := os.MkdirAll(temp, 0o700); err != nil {
		return "", err
	}
	cmd := exec.CommandContext(ctx, t.mise(), args...)
	cmd.Dir = t.dir
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"), "HOME=" + temp, "USERPROFILE=" + temp, "TMPDIR=" + temp, "TMP=" + temp, "TEMP=" + temp,
		"SystemRoot=" + os.Getenv("SystemRoot"),
		"MISE_DATA_DIR=" + t.dir, "MISE_CONFIG_DIR=" + filepath.Join(t.dir, "config"), "MISE_CACHE_DIR=" + filepath.Join(t.dir, "cache"),
		"MISE_STATE_DIR=" + filepath.Join(t.dir, "state"), "MISE_TMP_DIR=" + temp, "MISE_CEILING_PATHS=" + t.dir,
		"MISE_SYSTEM_CONFIG_DIR=" + filepath.Join(t.dir, "none"), "MISE_SYSTEM_DATA_DIR=" + filepath.Join(t.dir, "none"),
		"MISE_ENABLE_BACKENDS=core,aqua,github,packslip,conda,npm",
		"MISE_BACKENDS_PHP=conda:php", // mise's own PHP is compiled on the computer
		"MISE_YES=1", "MISE_QUIET=1", "MISE_COLOR=0", "MISE_DISABLE_UPDATE_WARNING=1", "MISE_DOWNLOAD_CACHE=0",
	}
	group := platform.NewGroup(cmd)
	cmd.Cancel = group.End
	if err := fence.Apply(cmd, t.dir); err != nil {
		return "", err
	}
	var stdout strings.Builder
	stderr := platform.Tail{}
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := group.Start(); err != nil {
		return "", err
	}
	err = cmd.Wait()
	_ = group.End()
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	if err != nil {
		text, _ := stderr.Text()
		return "", errors.New(cmp.Or(strings.TrimSpace(text), err.Error()))
	}
	return strings.TrimSpace(stdout.String()), nil
}

// ready downloads mise, about 80 MB, unless it is there.
func (t *Tools) ready(ctx context.Context) error {
	if _, err := os.Stat(t.mise()); err == nil {
		return nil
	}
	free, err := t.lock(ctx)
	if err != nil {
		return err
	}
	defer free()
	if _, err := os.Stat(t.mise()); err == nil {
		return nil
	}
	asset, ok := assets[runtime.GOOS+"/"+runtime.GOARCH]
	if !ok {
		return errors.New("the app can't install programs on this kind of computer")
	}
	archive := filepath.Join(t.dir, "mise.download")
	defer os.Remove(archive)
	if err := download(ctx, release+asset[0], asset[1], archive); err != nil {
		return fmt.Errorf("download the installer: %w", err)
	}
	// Unpacked beside its place, so an interrupted run leaves no half of it.
	unpacked := filepath.Join(t.dir, "mise.new")
	if err := errors.Join(os.RemoveAll(unpacked), os.Mkdir(unpacked, 0o700)); err != nil {
		return err
	}
	tar := "tar"
	if runtime.GOOS == "windows" { // the one of Git for Windows can't read a zip
		tar = filepath.Join(os.Getenv("SystemRoot"), "System32", "tar.exe")
	}
	if out, err := exec.CommandContext(ctx, tar, "-xf", archive, "-C", unpacked).CombinedOutput(); err != nil {
		return fmt.Errorf("unpack the installer: %w: %s", err, out)
	}
	return errors.Join(os.Rename(filepath.Join(unpacked, "mise"), filepath.Join(t.dir, "mise")), os.RemoveAll(unpacked))
}

// download saves what is at url in a file, if it is what sum says.
func download(ctx context.Context, url, sum, file string) error {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("%s answered %s", url, response.Status)
	}
	out, err := os.OpenFile(file, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	hash := sha256.New()
	_, err = io.Copy(io.MultiWriter(out, hash), response.Body)
	if err = errors.Join(err, out.Close()); err != nil {
		return err
	}
	if got := hex.EncodeToString(hash.Sum(nil)); got != sum {
		return fmt.Errorf("%s isn't the file the app expects", url)
	}
	return nil
}
