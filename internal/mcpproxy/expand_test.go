package mcpproxy

import (
	"slices"
	"strings"
	"testing"
)

func TestExpandCommandFillsInVariablesFromTheEnvironment(t *testing.T) {
	env := map[string]string{"HOME": "/Users/op", "PATH": "/opt/tools/bin", "LANG": "", "GH_TOKEN": "secret-value"}
	lookup := func(name string) (string, bool) { value, ok := env[name]; return value, ok }
	saved := []string{"--directory", "$HOME/blender_mcp/mcp", "--path=$PATH", "${LANG}", "cost $5", "a$", "$$", "${", "regex ^a$|b", "${1}"}
	command, args, err := expandCommand("${HOME}/bin/uv", saved, lookup)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"--directory", "/Users/op/blender_mcp/mcp", "--path=/opt/tools/bin", "", "cost $5", "a$", "$$", "${", "regex ^a$|b", "${1}"}
	if command != "/Users/op/bin/uv" || !slices.Equal(args, want) {
		t.Fatalf("expanded %q %q", command, args)
	}
	if saved[1] != "$HOME/blender_mcp/mcp" {
		t.Fatal("the saved definition was changed")
	}
	// Other variables and unset ones stop the start, naming only the variable.
	for _, arg := range []string{"--token=$GH_TOKEN", "${GH_TOKEN}", "$TMPDIR/x"} {
		_, _, err := expandCommand("uv", []string{arg}, lookup)
		if err == nil || strings.Contains(err.Error(), "secret-value") {
			t.Fatalf("%q was expanded or leaked: %v", arg, err)
		}
	}
	// There is no default syntax: such text is passed on as written, exactly
	// as saved and checked.
	for _, arg := range []string{"${GH_TOKEN:-x}", "${MISSING:---token=x}"} {
		if _, got, err := expandCommand("uv", []string{arg}, lookup); err != nil || got[0] != arg {
			t.Fatalf("%q became %q: %v", arg, got, err)
		}
	}
}
