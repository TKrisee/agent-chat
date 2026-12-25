package launch

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/TKrisee/slop-machine/internal/store"
)

func launchFolder(t *testing.T, files map[string]string) store.LaunchTarget {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for name, content := range files {
		file := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	return store.LaunchTarget{ProjectID: "fixture", Folder: root}
}

func TestOpenLaunchOpensTheNamedFile(t *testing.T) {
	target := launchFolder(t, map[string]string{"site/index.html": "<p>fixture</p>"})
	target.Spec = &store.LaunchSpec{Kind: "open", Path: "site/index.html"}
	c := New()
	defer c.Close()
	opened := ""
	c.open = func(_ context.Context, file string) error { opened = file; return nil }
	if _, err := c.Launch(t.Context(), target); err != nil || opened != filepath.Join(target.Folder, "site/index.html") {
		t.Fatalf("file not opened: %v, %q", err, opened)
	}
	target.Spec = &store.LaunchSpec{Kind: "open", Path: "missing.html"}
	if _, err := c.Launch(t.Context(), target); err == nil {
		t.Fatal("a missing file was reported as opened")
	}
}

// A program with a window of its own has no URL: it just starts, and one that
// can't says why.
func TestRunLaunchWithoutAURLStartsTheProgram(t *testing.T) {
	target := launchFolder(t, nil)
	target.Spec = &store.LaunchSpec{Kind: "run", Command: []string{"sh", "-c", "echo played > played.txt; echo no display >&2; exit 3"}}
	c := New()
	defer c.Close()
	if _, err := c.Launch(t.Context(), target); err == nil || !strings.Contains(err.Error(), "no display") {
		t.Fatalf("a program that failed at once: %v", err)
	}
	if _, err := os.Stat(filepath.Join(target.Folder, "played.txt")); err != nil {
		t.Fatal("the program didn't run in the project folder")
	}
}

func freePort(t *testing.T) int {
	t.Helper()
	probe, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := probe.Addr().(*net.TCPAddr).Port
	_ = probe.Close()
	return port
}

// The server listens only where HOST and PORT say and serves the folder it
// runs in, so an answer proves the command ran in the project folder with them.
func TestRunLaunchStartsTheLeadsCommandAndStopsIt(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 is not installed")
	}
	target := launchFolder(t, map[string]string{"index.html": "<p>fixture</p>"})
	addr := fmt.Sprintf("http://127.0.0.1:%d/", freePort(t))
	server := "import http.server, os\nhttp.server.HTTPServer((os.environ['HOST'], int(os.environ['PORT'])), http.server.SimpleHTTPRequestHandler).serve_forever()"
	target.Spec = &store.LaunchSpec{Kind: "run", Command: []string{python, "-c", server}, URL: addr}
	c := New()
	defer c.Close()
	started, err := c.Launch(t.Context(), target)
	if err != nil || !started.Running || started.URL != addr {
		t.Fatalf("launch failed: %+v %v", started, err)
	}
	client := &http.Client{Timeout: time.Second}
	response, err := client.Get(addr + "index.html")
	if err != nil || response.StatusCode != http.StatusOK {
		t.Fatalf("project URL did not answer: %v", err)
	}
	_ = response.Body.Close()
	if !c.Status(target.ProjectID).Running {
		t.Fatal("running launch not reported")
	}
	if state, err := c.Stop(t.Context(), target); err != nil || state.Running || c.Status(target.ProjectID).Running {
		t.Fatalf("launch did not stop: %+v %v", state, err)
	}
	if response, err := client.Get(addr); err == nil {
		_ = response.Body.Close()
		t.Fatal("project server still answers after stop")
	}
}

func TestRunLaunchReportsACommandThatExits(t *testing.T) {
	target := launchFolder(t, nil)
	target.Spec = &store.LaunchSpec{Kind: "run", Command: []string{"/bin/sh", "-c", "echo port already in use >&2; exit 3"},
		URL: fmt.Sprintf("http://127.0.0.1:%d/", freePort(t))}
	c := New()
	defer c.Close()
	if _, err := c.Launch(t.Context(), target); err == nil || !strings.Contains(err.Error(), "port already in use") {
		t.Fatalf("exit was not reported with the command's own output: %v", err)
	}
	if c.Status(target.ProjectID).Running {
		t.Fatal("exited command reported as running")
	}
}
