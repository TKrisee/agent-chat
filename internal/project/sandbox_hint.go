package project

import (
	"context"
	"errors"
	"strings"

	"github.com/TKrisee/agent-chat/internal/checks"
)

var errRecordedSandboxDenial = errors.New("recorded check reported an access denial")

func sandboxDenial(result checks.Result) error {
	if result.OutsideSandbox || result.Passed || result.ExitCode == nil || *result.ExitCode == 0 || result.TreeID == "" {
		return nil
	}
	output := strings.ToLower(result.Stdout + "\n" + result.Stderr)
	for _, line := range strings.Split(output, "\n") {
		if strings.Contains(line, "sandbox") && (strings.Contains(line, "denied") || strings.Contains(line, "operation not permitted")) ||
			strings.Contains(line, "read-only file system") ||
			strings.Contains(line, "attempt to write a readonly database") ||
			strings.Contains(line, "attempt to write a read-only database") ||
			strings.Contains(line, "eperm") && (strings.Contains(line, "listen") || strings.Contains(line, "open") || strings.Contains(line, "mkdir") || strings.Contains(line, "write") || strings.Contains(line, "bind")) {
			return errRecordedSandboxDenial
		}
	}
	return nil
}

func (e *Engine) sandboxSettingsHint(ctx context.Context, s *projectState, cause error) string {
	if !errors.Is(cause, errRecordedSandboxDenial) {
		return ""
	}
	settings, err := e.cfg.Store.ProjectWorkspace(ctx, s.RequesterID, s.ProjectID)
	if err != nil || settings.ChecksOutsideSandbox {
		return ""
	}
	return "This check may need Run checks outside the sandbox in Project settings. Only you can enable it."
}
