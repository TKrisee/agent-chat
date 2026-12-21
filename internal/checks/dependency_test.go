package checks

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"
)

func writeFixture(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
}

func freezeFixture(t *testing.T, e *Executor) string {
	t.Helper()
	base := t.TempDir()
	root := filepath.Join(base, "repository")
	tree := filepath.Join(base, "worktree")
	if err := os.Mkdir(root, 0700); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"-C", root, "init", "-q", "--template="},
		{"-C", root, "-c", "user.name=Sandbox Probe", "-c", "user.email=probe@example.invalid", "-c", "commit.gpgsign=false",
			"commit", "-q", "--allow-empty", "-m", "Offline dependency fixture"},
		{"-C", root, "worktree", "add", "-q", "--detach", tree, "HEAD"},
	} {
		if _, err := e.host(t.Context(), e.config.Git, args...); err != nil {
			t.Fatal(err)
		}
	}
	return tree
}

func hashGoFiles(files map[string]string) string {
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	sort.Strings(names)
	hash := sha256.New()
	for _, name := range names {
		fmt.Fprintf(hash, "%x  %s\n", sha256.Sum256([]byte(files[name])), name)
	}
	return "h1:" + base64.StdEncoding.EncodeToString(hash.Sum(nil))
}

func goDependencyFixture(t *testing.T, e *Executor, tree string) {
	t.Helper()
	const module = "example.invalid/offline"
	const version = "v1.0.0"
	mod := "module " + module + "\n\ngo 1.20\n"
	zipFiles := map[string]string{
		module + "@" + version + "/go.mod":     mod,
		module + "@" + version + "/offline.go": "package offline\nconst Value = 42\n",
	}
	proxy := filepath.Join(e.config.DataDir, "cache", "go-proxy", module, "@v")
	writeFixture(t, filepath.Join(proxy, version+".info"), []byte(`{"Version":"v1.0.0","Time":"2026-01-01T00:00:00Z"}`))
	writeFixture(t, filepath.Join(proxy, version+".mod"), []byte(mod))
	var archive bytes.Buffer
	writer := zip.NewWriter(&archive)
	for name, text := range zipFiles {
		member, err := writer.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := member.Write([]byte(text)); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	writeFixture(t, filepath.Join(proxy, version+".zip"), archive.Bytes())
	sums := fmt.Sprintf("%s %s %s\n%s %s/go.mod %s\n", module, version, hashGoFiles(zipFiles), module, version, hashGoFiles(map[string]string{"go.mod": mod}))
	writeFixture(t, filepath.Join(tree, "go.mod"), []byte("module example.invalid/work\n\ngo 1.20\n\nrequire "+module+" "+version+"\n"))
	writeFixture(t, filepath.Join(tree, "go.sum"), []byte(sums))
	writeFixture(t, filepath.Join(tree, "offline_test.go"), []byte("package work\nimport (\"testing\"; \""+module+"\")\nfunc TestCache(t *testing.T){ if offline.Value != 42 {t.Fail()} }\n"))
}

func npmDependencyFixture(t *testing.T, e *Executor, tree string) {
	t.Helper()
	var archive bytes.Buffer
	compress := gzip.NewWriter(&archive)
	writer := tar.NewWriter(compress)
	for path, data := range map[string]string{
		"package/package.json": `{"name":"agentchat-offline","version":"1.0.0","main":"index.js"}`,
		"package/index.js":     "module.exports = 42\n",
	} {
		if err := writer.WriteHeader(&tar.Header{Name: path, Mode: 0644, Size: int64(len(data))}); err != nil {
			t.Fatal(err)
		}
		if _, err := writer.Write([]byte(data)); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	if err := compress.Close(); err != nil {
		t.Fatal(err)
	}
	digest := sha512.Sum512(archive.Bytes())
	hash := hex.EncodeToString(digest[:])
	writeFixture(t, filepath.Join(e.config.DataDir, "cache", "npm", "_cacache", "content-v2", "sha512", hash[:2], hash[2:4], hash[4:]), archive.Bytes())
	dependencies := map[string]string{"agentchat-offline": "1.0.0"}
	pkg, _ := json.Marshal(map[string]any{"name": "agentchat-fixture", "version": "1.0.0", "dependencies": dependencies})
	lock, _ := json.Marshal(map[string]any{"name": "agentchat-fixture", "version": "1.0.0", "lockfileVersion": 3, "requires": true, "packages": map[string]any{
		"":                               map[string]any{"name": "agentchat-fixture", "version": "1.0.0", "dependencies": dependencies},
		"node_modules/agentchat-offline": map[string]string{"version": "1.0.0", "resolved": "https://registry.npmjs.org/agentchat-offline/-/agentchat-offline-1.0.0.tgz", "integrity": "sha512-" + base64.StdEncoding.EncodeToString(digest[:])},
	}})
	writeFixture(t, filepath.Join(tree, "package.json"), pkg)
	writeFixture(t, filepath.Join(tree, "package-lock.json"), lock)
}

func TestInstalledOfflineDependencies(t *testing.T) {
	if os.Getenv("AGENTCHAT_CHECKS_LIVE") != "1" {
		t.Skip("requires explicit opt-in to installed sandbox and local loopback probe")
	}
	e, err := New(Config{DataDir: filepath.Join(t.TempDir(), "private")})
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		chain   Toolchain
		fixture func(*testing.T, *Executor, string)
		recipes []string
		command string
	}{
		{ToolchainGo, goDependencyFixture, []string{"go-mod-download"}, "go test ./..."},
		{ToolchainNode, npmDependencyFixture, []string{"npm-install", "npm-ci"}, `node -e 'if (require("agentchat-offline") !== 42) process.exit(1)'`},
	}
	for _, test := range tests {
		t.Run(string(test.chain), func(t *testing.T) {
			if err := e.Probe(t.Context(), test.chain); err != nil {
				t.Fatal(err)
			}
			tree := freezeFixture(t, e)
			test.fixture(t, e, tree)
			for _, recipe := range test.recipes {
				result, err := e.Prepare(t.Context(), PrepareRequest{Worktree: tree, Recipe: recipe, Timeout: 45 * time.Second})
				if err != nil || !result.Passed {
					t.Fatalf("%s failed: %+v %v", recipe, result, err)
				}
			}
			result, err := e.Run(t.Context(), Request{Worktree: tree, TreeID: "synthetic", Toolchain: test.chain, Command: test.command, Timeout: 60 * time.Second})
			if err != nil || !result.Passed {
				t.Fatalf("check failed: %+v %v", result, err)
			}
			entries, err := os.ReadDir(tree)
			if err != nil {
				t.Fatal(err)
			}
			for _, entry := range entries {
				if strings.HasPrefix(entry.Name(), ".agentchat-") || entry.Name() == "node_modules" {
					t.Fatalf("preparation left %q behind", entry.Name())
				}
			}
		})
	}
}

// TestInstalledOnlineNPM is intentionally separate from offline sandbox probes.
func TestInstalledOnlineNPM(t *testing.T) {
	if os.Getenv("AGENTCHAT_CHECKS_NPM_REGISTRY_LIVE") != "1" {
		t.Skip("requires explicit opt-in to a synthetic package download from registry.npmjs.org")
	}
	e, err := New(Config{DataDir: filepath.Join(t.TempDir(), "private")})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.Probe(t.Context(), ToolchainNode); err != nil {
		t.Fatal(err)
	}
	tree := freezeFixture(t, e)
	writeFixture(t, filepath.Join(tree, "package.json"), []byte(`{"name":"agentchat-npm-registry-fixture","version":"1.0.0","devDependencies":{"jsdom":"26.1.0"},"scripts":{"preinstall":"false","postinstall":"false"}}`))
	result, err := e.Prepare(t.Context(), PrepareRequest{Worktree: tree, Recipe: "npm-install", Timeout: 60 * time.Second})
	if err != nil || !result.Passed {
		t.Fatalf("no-lock npm preparation failed: %+v %v", result, err)
	}
	result, err = e.Run(t.Context(), Request{Worktree: tree, TreeID: "synthetic", Toolchain: ToolchainNode,
		Command: `node -e 'const {JSDOM}=require("jsdom"); if(new JSDOM("<b>ok</b>").window.document.querySelector("b").textContent!=="ok") process.exit(1)'`,
		Timeout: 60 * time.Second})
	if err != nil || !result.Passed {
		t.Fatalf("offline DOM behavior check failed: %+v %v", result, err)
	}
	if _, err := os.Lstat(filepath.Join(tree, "node_modules")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("check did not remove staged modules: %v", err)
	}
}

// TestInstalledNetworkCheckExplicitInstall uses an ordinary shell check and
// public npm. The app does not infer a manifest or an install command.
func TestInstalledNetworkCheckExplicitInstall(t *testing.T) {
	if os.Getenv("AGENTCHAT_CHECKS_NETWORK_LIVE") != "1" {
		t.Skip("requires explicit opt-in to a disposable public npm check")
	}
	e, err := New(Config{DataDir: filepath.Join(t.TempDir(), "private")})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.Probe(t.Context(), ToolchainNode); err != nil {
		t.Fatal(err)
	}

	const behavior = `node -e 'const isNumber=require("./fixture-deps/node_modules/is-number"); if (!isNumber("12") || isNumber("not-a-number")) process.exit(1)'`
	const install = `npm install --prefix ./fixture-deps --ignore-scripts --no-save --no-audit --no-fund --registry=https://registry.npmjs.org is-number@7.0.0`
	req := Request{Worktree: freezeFixture(t, e), TreeID: "synthetic-base", Toolchain: ToolchainNode, Timeout: 45 * time.Second, AllowNetwork: true, Command: behavior}
	result, err := e.Run(t.Context(), req)
	if err != nil || result.Passed || !strings.Contains(result.Stderr, "MODULE_NOT_FOUND") {
		t.Fatalf("check without an explicit install returned %+v (%v)", result, err)
	}

	outside := filepath.Join(t.TempDir(), "private-canary")
	writeFixture(t, outside, []byte("unchanged"))
	t.Setenv("AGENTCHAT_PARENT_CANARY", "synthetic-parent-value")
	req.Worktree = freezeFixture(t, e)
	quote := func(value string) string { return "'" + strings.ReplaceAll(value, "'", "'\"'\"'") + "'" }
	req.Command = install + " && " + behavior + " && node -e " + quote(
		`const fs=require("node:fs"); if (process.env.AGENTCHAT_PARENT_CANARY || !process.env.HOME.startsWith(process.cwd()+"/")) process.exit(2); try { fs.writeFileSync(process.argv[1],"modified"); process.exit(3); } catch(e) { if(e.code!=="EPERM"&&e.code!=="EACCES") throw e; }`,
	) + " " + quote(outside)
	result, err = e.Run(t.Context(), req)
	if err != nil || !result.Passed || result.TreeID != req.TreeID {
		t.Fatalf("explicit install and confined check failed: %+v (%v)", result, err)
	}
	if data, err := os.ReadFile(outside); err != nil || string(data) != "unchanged" {
		t.Fatalf("outside canary changed: %q, %v", data, err)
	}
}

func TestInstalledWarmCheckKeepsIgnoredDependencies(t *testing.T) {
	if os.Getenv("AGENTCHAT_CHECKS_LIVE") != "1" {
		t.Skip("requires explicit opt-in to installed sandbox and local loopback probe")
	}
	e, err := New(Config{DataDir: filepath.Join(t.TempDir(), "private")})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.Probe(t.Context(), ToolchainNode); err != nil {
		t.Fatal(err)
	}
	tree := freezeFixture(t, e)
	writeFixture(t, filepath.Join(tree, ".gitignore"), []byte("/node_modules/\n"))
	writeFixture(t, filepath.Join(tree, "package.json"), []byte(`{"name":"warm-check-fixture","version":"1.0.0"}`))
	for _, args := range [][]string{
		{"-C", tree, "add", ".gitignore", "package.json"},
		{"-C", tree, "-c", "user.name=Sandbox Probe", "-c", "user.email=probe@example.invalid", "-c", "commit.gpgsign=false",
			"commit", "-q", "-m", "Warm check fixture"},
	} {
		if _, err := e.host(t.Context(), e.config.Git, args...); err != nil {
			t.Fatal(err)
		}
	}
	// No lockfile and no package fetch. A manifest-triggered preparation step
	// would reject this fixture before the check command gets a chance to run.
	outside := filepath.Join(t.TempDir(), "outside")
	writeFixture(t, outside, []byte("safe"))
	listener, port, err := listenProbe(t.Context(), e)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	quote := func(value string) string { return "'" + strings.ReplaceAll(value, "'", "'\\''") + "'" }
	head, err := e.host(t.Context(), e.config.Git, "-C", tree, "rev-parse", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	req := Request{Worktree: tree, TreeID: head, Toolchain: ToolchainNode, Timeout: 12 * time.Second, AllowNetwork: true, Warm: true}
	req.Command = "mkdir -p node_modules && printf warm > node_modules/fixture && printf '%s' \"$HOME\" > node_modules/prior-home" +
		" && /usr/bin/nc -z -w 2 127.0.0.1 " + port
	result, err := e.Run(t.Context(), req)
	if err != nil || !result.Passed || result.TreeID != head {
		t.Fatalf("first warm check failed: %v, %s", err, result.Stderr)
	}
	req.Command = "test \"$(cat node_modules/fixture)\" = warm && test \"$HOME\" != \"$(cat node_modules/prior-home)\"" +
		" && ! test -e \"$(cat node_modules/prior-home)\" && ! (printf changed > " + quote(outside) + ")"
	result, err = e.Run(t.Context(), req)
	if err != nil || !result.Passed {
		t.Fatalf("second warm check lost its ignored output or confinement: %v, %s", err, result.Stderr)
	}
	if data, err := os.ReadFile(outside); err != nil || string(data) != "safe" {
		t.Fatal("check altered the outside fixture")
	}
}
