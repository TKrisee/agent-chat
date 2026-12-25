package mcpproxy

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// expandable are the variables a command-line server already receives.
var expandable = []string{"HOME", "PATH", "TMPDIR", "LANG", "LC_ALL"}

var variable = regexp.MustCompile(`\$(?:[A-Za-z_][A-Za-z0-9_]*|\{[A-Za-z_][A-Za-z0-9_]*\})`)

// expandCommand fills in $NAME and ${NAME} in a command-line server's command
// and args from the app's environment, as a shell would for "$HOME/server".
// Only the variables the server already receives can be used, so no other
// app variable, such as a token, can reach its arguments or the process list.
// Env values are never expanded: they often hold secrets, which may
// contain a "$". A "$" not followed by a variable name stays as it is. Any
// other variable, or an unset one, stops the server from starting.
func expandCommand(command string, args []string, lookup func(string) (string, bool)) (string, []string, error) {
	var problem error
	expand := func(text string) string {
		return variable.ReplaceAllStringFunc(text, func(use string) string {
			name := strings.Trim(use, "${}")
			value, ok := lookup(name)
			if !slices.Contains(expandable, name) {
				problem = fmt.Errorf("MCP server uses $%s; a server's command and args can use only %s", name, strings.Join(expandable, ", "))
			} else if !ok {
				problem = fmt.Errorf("MCP server uses $%s, which is not set in Slop Machine's environment", name)
			}
			return value
		})
	}
	command = expand(command)
	expanded := make([]string, len(args))
	for i, arg := range args {
		expanded[i] = expand(arg)
	}
	if problem != nil {
		return "", nil, problem
	}
	return command, expanded, nil
}
