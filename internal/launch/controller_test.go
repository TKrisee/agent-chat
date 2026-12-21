package launch

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/TKrisee/agent-chat/internal/store"
)

func launchFixture(t *testing.T, files map[string]string) store.LaunchTarget {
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
	run := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("/usr/bin/git", append([]string{"-C", root, "-c", "core.hooksPath=/dev/null", "-c", "user.name=Launch Fixture",
			"-c", "user.email=fixture@example.invalid", "-c", "commit.gpgSign=false"}, args...)...)
		cmd.Env = []string{"PATH=/usr/bin:/bin", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null"}
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("fixture git failed: %v: %s", err, out)
		}
		return strings.TrimSpace(string(out))
	}
	run("init", "--quiet")
	run("add", "--all")
	run("commit", "--quiet", "-m", "Checked fixture")
	return store.LaunchTarget{ProjectID: "fixture", Folder: root, Commit: run("rev-parse", "HEAD")}
}

func TestStaticLaunchOpensOnlyCleanVerifiedHTML(t *testing.T) {
	target := launchFixture(t, map[string]string{"site/index.html": "<!doctype html><p>fixture</p>", "launch.command": "exit 0"})
	target.LegacyStaticPath = "site/index.html"
	c := New()
	defer c.Close()
	opened := ""
	c.open = func(_ context.Context, file string) error { opened = file; return nil }
	if !c.CanLaunchLegacy(t.Context(), target) {
		_, err := staticFile(t.Context(), target, target.LegacyStaticPath)
		t.Fatalf("verified legacy HTML was not offered: %v", err)
	}
	if _, err := c.Launch(t.Context(), target); err != nil || opened != filepath.Join(target.Folder, "site/index.html") {
		t.Fatalf("static fixture not opened: %v, %q", err, opened)
	}
	target.Spec = &store.LaunchSpec{Kind: "open", Path: "launch.command"}
	if _, err := c.Launch(t.Context(), target); err == nil {
		t.Fatal("tracked shell file accepted as static HTML")
	}
	target.Spec = &store.LaunchSpec{Kind: "open", Path: "site/index.html"}
	if err := os.WriteFile(opened, []byte("dirty"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Launch(t.Context(), target); err == nil {
		t.Fatal("dirty checkout accepted for launch")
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

func TestInstalledLauncherRuntime(t *testing.T) {
	if os.Getenv("AGENTCHAT_LAUNCH_LIVE") != "1" {
		t.Skip("requires explicit opt-in to a local socket and installed macOS sandbox")
	}
	port := freePort(t)
	for _, kind := range []string{"static", "node"} {
		t.Run(kind, func(t *testing.T) {
			outside := filepath.Join(t.TempDir(), "forbidden")
			target := launchFixture(t, map[string]string{
				"site/index.html": "<!doctype html><p>fixture</p>",
				"server.js": `const http = require("node:http");
const fs = require("node:fs");
const net = require("node:net");
const outside = require("node:child_process");
const denied = e => ["EPERM","EACCES","ERR_ACCESS_DENIED"].includes(e?.code);
if (!process.permission || process.permission.has("child") || process.permission.has("worker")) process.exit(46);
for (const name of ["/private/etc/hosts", "/System/Library/CoreServices/SystemVersion.plist"]) {
  try { fs.readFileSync(name); process.exit(47); } catch (e) { if (!denied(e)) process.exit(48); }
}
const forbidden = net.connect(9, "127.0.0.1");
forbidden.on("error", err => {
  if (!["EPERM","EACCES"].includes(err.code)) process.exit(41);
  try { fs.writeFileSync(` + strconv.Quote(outside) + `, "unsafe"); process.exit(42); } catch (e) {
    if (!denied(e)) process.exit(43);
  }
  try { if (!denied(outside.spawnSync("/usr/bin/true").error)) process.exit(44); }
  catch (e) { if (!denied(e)) process.exit(44); }
  http.createServer((_, res) => res.end("fixture")).listen(Number(process.env.PORT), process.env.HOST);
});
forbidden.on("connect", () => process.exit(45));`,
			})
			c := New()
			defer c.Close()
			c.open = func(context.Context, string) error { t.Fatal("run must not open browser"); return nil }
			addr := fmt.Sprintf("http://127.0.0.1:%d", port)
			if kind == "node" {
				target.Spec = &store.LaunchSpec{Kind: "run", Command: []string{"node", "server.js"}, URL: addr}
			} else {
				target.Spec = &store.LaunchSpec{Kind: "run", Command: []string{"python3", "-m", "http.server", fmt.Sprint(port), "--bind", "127.0.0.1", "--directory", "site"}, URL: addr}
			}
			started, err := c.Launch(t.Context(), target)
			if err != nil || !started.Running || started.URL != addr {
				t.Fatalf("runtime failed: %+v %v", started, err)
			}
			client := &http.Client{Timeout: time.Second}
			response, err := client.Get(addr)
			if err != nil || response.StatusCode != http.StatusOK {
				t.Fatalf("fixture URL did not answer: %v", err)
			}
			_ = response.Body.Close()
			if state, err := c.Stop(t.Context(), target); err != nil || state.Running || c.Status(target.ProjectID).Running {
				t.Fatalf("fixture failed to stop: %+v %v", state, err)
			}
		})
	}
}
