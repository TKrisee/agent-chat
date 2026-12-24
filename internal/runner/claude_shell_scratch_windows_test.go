package runner

import (
	"path/filepath"
	"syscall"
	"testing"
)

// TEMP often holds the 8.3 short form, such as C:\Users\KRISTO~1\AppData\Local\Temp.
// Claude's rules match the long form, so the private MCP folder comes back in it.
func TestClaudePrivateMCPFolderIsInLongForm(t *testing.T) {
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
	config, err := writePrivateMCPConfig(&MCPProxy{URL: "http://127.0.0.1:1/", Token: "synthetic"}, 0)
	if err != nil {
		t.Fatalf("TEMP=%s: %v", short, err)
	}
	defer config.remove()
	if filepath.Dir(config.dir) != long {
		t.Fatalf("folder = %s, want it in the long form %s", config.dir, long)
	}
}
