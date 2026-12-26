package fence

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
)

const (
	sandboxExec = "/usr/bin/sandbox-exec"
	sharedTemp  = "/private/tmp"
)

// The profile allows everything but writing. Settings are written by a
// daemon, and Apple events and opened apps act outside the fence, so those
// are refused too, as are signals to programs outside it. In .NET's global
// folders, programs of different runs find each other. A compiler server
// started inside one fence would serve other copies and the operator's own
// builds, and be refused their files. Without its locks, which end in .server
// and .client, each run compiles alone. Other programs need theirs to start,
// such as the licence service of Unity's editor.
// The run's folders themselves can't be removed or moved: a link put in the
// place of one would open what it points to for the next run.
const profile = `(version 1)
(allow default)
(deny file-write*)
(allow file-write* (subpath "/dev") (subpath "` + sharedTemp + `"))
(deny file-write* (regex #"^` + sharedTemp + `/\.dotnet/(shm|lockfiles)/global/.*\.(server|client)$"))
%s(allow file-write* file-write-unlink%s)
(deny file-write-unlink%s)
(deny user-preference-write appleevent-send lsopen signal)
(allow signal (target same-sandbox))
`

// accountTemp is the account's own temporary folder. Whatever TMPDIR says,
// macOS apps write a file in its TemporaryItems before moving it into place,
// and mktemp makes its files and folders there.
var accountTemp = sync.OnceValues(func() (string, error) {
	out, err := exec.Command("/usr/bin/getconf", "DARWIN_USER_TEMP_DIR").Output()
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(strings.TrimSpace(string(out)))
})

func apply(cmd *exec.Cmd, roots []string) error {
	temp, err := accountTemp()
	if err != nil {
		return err
	}
	entries, err := os.ReadDir(sharedTemp)
	if err != nil {
		return err
	}
	open, err := openSockets()
	if err != nil {
		return err
	}
	var kept, own, fixed strings.Builder
	for _, entry := range entries {
		// A tool that uses a fixed name must remove its old socket before it
		// can start again.
		if abandoned := entry.Type()&os.ModeSocket != 0 && !open[entry.Name()]; !abandoned {
			kept.WriteString("(deny file-write-unlink" + subpath(filepath.Join(sharedTemp, entry.Name())) + ")\n")
		}
	}
	fmt.Fprintf(&own, ` (regex #"^%s/[^/]+\.%s(/|$)")`, regexp.QuoteMeta(temp), strings.Repeat("[A-Za-z0-9]", 10)) // mktemp's names
	for _, root := range append(roots, filepath.Join(temp, "TemporaryItems")) {
		own.WriteString(subpath(root))
		fixed.WriteString(strings.Replace(subpath(root), "subpath", "literal", 1))
	}
	cmd.Args = append([]string{sandboxExec, "-p", fmt.Sprintf(profile, kept.String(), own.String(), fixed.String()), "--", cmd.Path}, cmd.Args[1:]...)
	cmd.Path = sandboxExec
	return nil
}

var quoted = strings.NewReplacer(`\`, `\\`, `"`, `\"`)

// subpath names a folder in the profile. Commands choose names in /tmp, so
// no name may end the string.
func subpath(path string) string { return ` (subpath "` + quoted.Replace(path) + `")` }

// openSockets are the names of the sockets programs have open, whichever
// folder they are in. Asking the system leaves those programs alone, while a
// connection to find out would reach every one of them.
func openSockets() (map[string]bool, error) {
	out, err := exec.Command("/usr/sbin/netstat", "-anf", "unix").Output()
	if err != nil {
		return nil, fmt.Errorf("list open sockets: %w", err)
	}
	open := map[string]bool{}
	for line := range strings.Lines(string(out)) {
		// A socket opened by a relative name is listed without a folder.
		line = strings.TrimSpace(line)
		open[filepath.Base(line)], open[line[strings.LastIndex(line, " ")+1:]] = true, true
	}
	return open, nil
}
