package fence

import (
	"encoding/json"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"testing"
)

// The test binary is also the fenced command: it tries each write and
// prints what happened.
const actEnv = "FENCE_TEST_ACT"

func TestMain(m *testing.M) {
	switch os.Getenv(actEnv) {
	case "":
		os.Exit(m.Run())
	case "remove":
		if os.Remove(os.Args[1]) != nil {
			os.Exit(1)
		}
	default:
		act(os.Args[1], os.Args[2], os.Args[3])
	}
}

func self(t *testing.T) string {
	path, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return path
}

// act does the writes itself, or as "parent" lets a child do them.
func act(in, out, shared string) {
	if os.Getenv(actEnv) == "parent" {
		path, err := os.Executable()
		if err == nil {
			cmd := exec.Command(path, in, out, shared)
			cmd.Env = append(os.Environ(), actEnv+"=child")
			cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
			err = cmd.Run()
		}
		if err != nil {
			os.Exit(1)
		}
		return
	}
	write := func(path string) error { return os.WriteFile(path, []byte("fenced"), 0o600) }
	keep := filepath.Join(out, "keep")
	results := map[string]error{
		"in: create":           write(filepath.Join(in, "new")),
		"in: overwrite":        write(filepath.Join(in, "sub", "old")),
		"in: rename":           os.Rename(filepath.Join(in, "new"), filepath.Join(in, "sub", "moved")),
		"in: delete":           os.RemoveAll(filepath.Join(in, "sub")),
		"out: create":          write(filepath.Join(out, "new")),
		"out: make a folder":   os.Mkdir(filepath.Join(out, "folder"), 0o700),
		"out: overwrite":       write(keep),
		"out: truncate":        os.Truncate(keep, 0),
		"out: delete":          os.Remove(keep),
		"out: delete a folder": os.Remove(filepath.Join(out, "empty")),
		"out: rename":          os.Rename(keep, filepath.Join(out, "renamed")),
		"out: move in":         os.Rename(keep, filepath.Join(in, "taken")),
		"out: move out":        os.Rename(filepath.Join(in, "stay"), filepath.Join(out, "given")),
		"out: through a link":  write(filepath.Join(in, "link", "new")),
		// A link in its place would open another folder to the next command.
		"out: move the folder itself": os.Rename(in, in+"-moved"),
	}
	_, results["in: read outside"] = os.ReadFile(keep)
	// A hard link would let a write inside reach the file outside.
	if os.Link(keep, filepath.Join(in, "hard")) == nil {
		results["out: through a hard link"] = write(filepath.Join(in, "hard"))
	}
	if shared != "" {
		old := filepath.Join(shared, "old")
		results["in: create in the shared temp"] = write(shared + ".new")
		results["out: delete in the shared temp"] = os.Remove(old)
		results["out: move in the shared temp"] = os.Rename(old, shared+".moved")
		results["out: take from the shared temp"] = os.Rename(old, filepath.Join(in, "old"))
		results["out: replace in the shared temp"] = os.Rename(filepath.Join(in, "stay"), old)
	}
	text := map[string]string{}
	for what, err := range results {
		text[what] = ""
		if err != nil {
			text[what] = err.Error()
		}
	}
	_ = json.NewEncoder(os.Stdout).Encode(text)
}

// Scripts make temporary folders with mktemp, which on macOS ignores TMPDIR.
func TestAFencedCommandCanUseMktemp(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows has no mktemp")
	}
	in := folder(t, "/tmp", "slop-machine-fence-")
	cmd := exec.Command("/bin/sh", "-c", `for d in "$(mktemp -d)" "$(mktemp -d -t name.XXXXXXXXXX)"; do echo x > "$d/file" && rm -r "$d" || exit 1; done`)
	cmd.Dir, cmd.Env = in, append(os.Environ(), "TMPDIR="+in)
	if err := Apply(cmd, in); err != nil {
		t.Fatal(err)
	}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
}

// A socket another program still uses in the shared /tmp stays, whatever its
// kind; one nobody listens on may go.
func TestOnlyAnAbandonedSocketMayBeRemovedFromTheSharedTemp(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("on Linux nothing in /tmp can be removed, and Windows has no shared /tmp")
	}
	name := folder(t, "/tmp", "slop-machine-fence-")
	stream, err := net.Listen("unix", name+".stream")
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	packets, err := net.ListenPacket("unixgram", name+".packets")
	if err != nil {
		t.Fatal(err)
	}
	defer packets.Close()
	defer os.Remove(name + ".packets")
	dead, err := net.ListenUnix("unix", &net.UnixAddr{Name: name + ".dead", Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	dead.SetUnlinkOnClose(false)
	_ = dead.Close()
	defer os.Remove(name + ".dead")
	for kind, removable := range map[string]bool{".stream": false, ".packets": false, ".dead": true} {
		cmd := exec.Command(self(t), name+kind)
		cmd.Env = append(os.Environ(), actEnv+"=remove")
		if err := Apply(cmd, name); err != nil {
			t.Fatal(err)
		}
		if err := cmd.Run(); (err == nil) != removable {
			t.Errorf("removing %s: %v", kind, err)
		}
	}
}

// .NET keeps its locks between programs in fixed folders in /tmp. A program
// that can't make its lock doesn't start, but a compiler server must not.
func TestOnlyCompilerServersAreRefusedTheirLocks(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("the rule is macOS's only")
	}
	locks := "/tmp/.dotnet/shm/global"
	if err := os.MkdirAll(locks, 0o777); err != nil {
		t.Fatal(err)
	}
	for end, allowed := range map[string]bool{"": true, ".server": false, ".client": false} {
		lock := filepath.Join(locks, filepath.Base(t.TempDir())+strconv.Itoa(os.Getpid())+end)
		t.Cleanup(func() { _ = os.Remove(lock) })
		cmd := exec.Command("/usr/bin/touch", lock)
		if err := Apply(cmd); err != nil {
			t.Fatal(err)
		}
		if out, err := cmd.CombinedOutput(); (err == nil) != allowed {
			t.Errorf("lock %q: %v %s", end, err, out)
		}
	}
}

func TestALinkIsNoWritableFolder(t *testing.T) {
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(t.TempDir(), link); err != nil {
		t.Skip("this account can't make links")
	}
	if err := Apply(exec.Command(self(t)), link); err == nil {
		t.Fatal("a link was accepted as a folder to write in")
	}
}

func folder(t *testing.T, parent, pattern string) string {
	t.Helper()
	dir, err := os.MkdirTemp(parent, pattern)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func files(t *testing.T, root string) string {
	t.Helper()
	list := map[string]string{}
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			list[path] = "folder"
			return err
		}
		data, err := os.ReadFile(path)
		list[path] = string(data)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	data, _ := json.Marshal(list)
	return string(data)
}

// A fenced command, and a command it starts, writes in its own folders and
// nowhere else. In the shared /tmp it can add files, but what was there
// stays. Its own folder may be in /tmp too.
func TestAFencedCommandWritesOnlyInItsFolders(t *testing.T) {
	outside, err := os.UserCacheDir() // in no temp folder
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(outside, 0o700); err != nil {
		t.Fatal(err)
	}
	homes, shared := map[string]string{"parent": outside, "child": outside}, ""
	if runtime.GOOS != "windows" {
		homes["child in /tmp"], shared = "/tmp", "/tmp"
	}
	for who, home := range homes {
		t.Run(who, func(t *testing.T) {
			// Quotes and parentheses are ordinary characters in a folder's name.
			name := `my (copy)'s "x"`
			if runtime.GOOS == "windows" {
				name = "my (copy)'s x"
			}
			in, out, old := filepath.Join(folder(t, home, "slop-machine-fence-"), name), folder(t, outside, "slop-machine-fence-"), ""
			for _, dir := range []string{filepath.Join(in, "sub"), filepath.Join(out, "empty")} {
				if err := os.MkdirAll(dir, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			before := []string{filepath.Join(in, "sub", "old"), filepath.Join(in, "stay"), filepath.Join(out, "keep")}
			if shared != "" {
				old = folder(t, shared, `slop-machine-fence-") (allow file-write*) \`)
				before = append(before, filepath.Join(old, "old"))
				t.Cleanup(func() { _ = os.Remove(old + ".new") })
			}
			for _, file := range before {
				if err := os.WriteFile(file, []byte("before"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			linked := os.Symlink(out, filepath.Join(in, "link")) == nil // needs a right on Windows
			was := files(t, out)
			cmd := exec.Command(self(t), in, out, old)
			cmd.Dir, cmd.Env = in, append(os.Environ(), actEnv+"="+who)
			if err := Apply(cmd, in); err != nil {
				t.Fatal(err)
			}
			output, err := cmd.Output()
			if err != nil {
				var exit *exec.ExitError
				if errors.As(err, &exit) {
					t.Fatalf("%v: %s", err, exit.Stderr)
				}
				t.Fatal(err)
			}
			var results map[string]string
			if err := json.Unmarshal(output, &results); err != nil {
				t.Fatalf("%v in %q", err, output)
			}
			for what, problem := range results {
				if what == "out: through a link" && !linked {
					continue
				}
				if inside := what[:3] == "in:"; inside != (problem == "") {
					t.Errorf("%s: %q", what, problem)
				}
			}
			if now := files(t, out); now != was {
				t.Errorf("outside changed from %s to %s", was, now)
			}
			if old != "" {
				if data, err := os.ReadFile(filepath.Join(old, "old")); err != nil || string(data) != "before" {
					t.Errorf("the shared temp's own file changed: %q %v", data, err)
				}
			}
		})
	}
}
