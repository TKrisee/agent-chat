package runner

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/TKrisee/slop-machine/internal/shell/shelltest"
)

// TEMP often holds the 8.3 short form, such as C:\Users\KRISTO~1\AppData\Local\Temp.
// Claude's rules match the long form, so the private folder comes back in it.
func TestClaudePrivateFolderIsInLongForm(t *testing.T) {
	long := canonicalTempDir(t)
	from, err := syscall.UTF16PtrFromString(long)
	if err != nil {
		t.Fatal(err)
	}
	buf := make([]uint16, syscall.MAX_PATH)
	n, err := syscall.GetShortPathName(from, &buf[0], uint32(len(buf)))
	if err != nil || n == 0 || int(n) > len(buf) {
		t.Skipf("no short path for %s: %v", long, err)
	}
	short := syscall.UTF16ToString(buf[:n])
	if short == long {
		t.Skip("this volume has no 8.3 names")
	}
	t.Setenv("TMP", short)
	t.Setenv("TEMP", short)
	config, err := writePrivateConfig("", SessionOptions{})
	if err != nil {
		t.Fatalf("TEMP=%s: %v", short, err)
	}
	defer config.remove()
	if filepath.Dir(config.dir) != long {
		t.Fatalf("folder = %s, want it in the long form %s", config.dir, long)
	}
}

func TestClaudeFromNPMIsRefused(t *testing.T) {
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "claude.cmd"), []byte("@echo "+MinimumClaudeVersion+" (Claude Code)\r\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	t.Setenv("USERPROFILE", home)
	t.Setenv("PATH", bin+";"+os.Getenv("PATH"))
	if _, err := NewClaude(t.Context(), Config{}); !errors.Is(err, ErrClaudeFromNPM) {
		t.Fatalf("started Claude Code from a command file: %v", err)
	}
	// Claude's own installer leaves the one from npm and the PATH as they are.
	native := filepath.Join(home, ".local", "bin")
	if err := os.MkdirAll(native, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := shelltest.Program(filepath.Join(native, "claude"), "echo '"+MinimumClaudeVersion+" (Claude Code)'\n"); err != nil {
		t.Fatal(err)
	}
	if _, err := NewClaude(t.Context(), Config{}); err != nil {
		t.Fatalf("didn't find Claude Code where its own installer puts it: %v", err)
	}
}
