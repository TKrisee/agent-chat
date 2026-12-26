package shell

import (
	"os/exec"
	"strings"
	"testing"
)

// The test binary is also the shell, as the app is.
func TestShOptions(t *testing.T) {
	for line, want := range map[string]string{
		`bash -lc 'echo login'`:                                    "login",
		`sh -ec 'false; echo on' || echo stopped`:                  "stopped",
		`bash -euo pipefail -c 'false | true; echo on'; :`:         "",
		`sh -c 'echo "$0 $1"' name first`:                          "sh first",
		`echo 'echo piped' | sh`:                                   "piped",
		`echo found; ! cat missing`:                                "found",
		`printf 'echo "$1"\n' > "$TMP/s.sh"; sh "$TMP/s.sh" given`: "given",
	} {
		argv, err := Argv(line)
		if err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command(argv[0], argv[1:]...)
		cmd.Env = append(cmd.Environ(), "TMP="+t.TempDir())
		if out, err := cmd.Output(); err != nil || strings.TrimSpace(string(out)) != want {
			t.Errorf("%s: %q %v", line, out, err)
		}
	}
}
