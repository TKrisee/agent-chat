package runner

import (
	"encoding/json"
	"path/filepath"
	"strings"
)

// CommandObservation is bound to the containing event's provider item and
// turn. It can contain private text and is intended for worker proof only.
type CommandObservation struct {
	Phase, Command, CWD string
	ExitCode            *int
	Output              string
}

func observeCodexCommand(f frame, root string) *CommandObservation {
	if f.item == "" || root == "" {
		return nil
	}
	var params struct {
		Item struct {
			CWD, Status, AggregatedOutput string
			ExitCode                      *int
		}
	}
	if json.Unmarshal([]byte(f.params), &params) != nil {
		return nil
	}
	// Require a provider-reported absolute directory that resolves to the
	// runner's verified checkout. Session CWD alone is not command evidence.
	if !filepath.IsAbs(params.Item.CWD) {
		return nil
	}
	cwd, err := filepath.EvalSymlinks(params.Item.CWD)
	if err != nil || cwd != root {
		return nil
	}
	command := exactCodexCommand(f.command)
	if command == "" {
		return nil
	}
	observed := &CommandObservation{Command: command, CWD: cwd}
	switch {
	case f.method == "item/started" && params.Item.Status == "inProgress":
		observed.Phase = "started"
	case f.method == "item/completed" && (params.Item.Status == "completed" || params.Item.Status == "failed") && params.Item.ExitCode != nil:
		observed.Phase, observed.ExitCode = "completed", params.Item.ExitCode
		// A contradictory failure frame never proves success.
		if params.Item.Status == "failed" && *observed.ExitCode == 0 {
			return nil
		}
		observed.Output = boundedCommandOutput(params.Item.AggregatedOutput)
	default:
		return nil
	}
	return observed
}

func boundedCommandOutput(output string) string {
	if len(output) > 4096 {
		return output[len(output)-4096:]
	}
	return output
}

func exactCodexCommand(command string) string {
	for _, prefix := range []string{"/bin/zsh -lc ", "/bin/bash -lc ", "/bin/sh -lc ", "/bin/sh -c "} {
		if !strings.HasPrefix(command, prefix) {
			continue
		}
		quoted := strings.TrimPrefix(command, prefix)
		// Codex renders shell argv, quoting a literal single argv element.
		// Decode single-quoted arguments and the standard '\'' escape only.
		if len(quoted) >= 2 && quoted[0] == '\'' && quoted[len(quoted)-1] == '\'' {
			inner := quoted[1 : len(quoted)-1]
			if strings.ContainsRune(strings.ReplaceAll(inner, "'\\''", ""), '\'') {
				return ""
			}
			return strings.ReplaceAll(inner, "'\\''", "'")
		}
		if len(quoted) >= 2 && quoted[0] == '"' && quoted[len(quoted)-1] == '"' {
			inner := quoted[1 : len(quoted)-1]
			if !strings.ContainsAny(inner, "\\\"$`!") {
				return inner
			}
		}
		return ""
	}
	// Refuse unknown shell renderings instead of equating them with the
	// check. A plain provider command is preserved byte-for-byte.
	for _, prefix := range []string{"/bin/zsh ", "/bin/bash ", "/bin/sh "} {
		if strings.HasPrefix(command, prefix) {
			return ""
		}
	}
	return command
}
