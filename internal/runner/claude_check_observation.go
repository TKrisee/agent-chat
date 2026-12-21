package runner

import (
	"encoding/json"
	"strconv"
	"strings"
)

type claudeBashObservation struct {
	command    string
	background bool
	completed  bool
}

func (s *claudeChannel) observeClaudeCheckStart(r *claudeRun, id string, raw json.RawMessage) {
	if id == "" || !s.opts.workerNetworkEnabled() {
		return
	}
	var args struct {
		Command                   string
		DangerouslyDisableSandbox bool
		Background                bool `json:"run_in_background"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		// Still track the provider item as unconfirmed mutation activity.
		args.Background = true
	}
	cwd := s.opts.WritableRoot
	command := ""
	if check := s.plannedScript; check != nil && !check.revoked && !args.Background && !args.DangerouslyDisableSandbox &&
		args.Command == check.invocation {
		command = check.command
	}
	if r.bashObservations == nil {
		r.bashObservations = make(map[string]claudeBashObservation)
	}
	if _, seen := r.bashObservations[id]; seen {
		return
	}
	r.bashObservations[id] = claudeBashObservation{command: command, background: args.Background}
	observed := &CommandObservation{Phase: "started", CWD: cwd, Command: command}
	if r.check.observe(id, false, observed) {
		s.resetLocked(r)
	}
	s.emitLocked(r, Event{Kind: EventCommand, ItemID: id, Command: observed})
}

func (s *claudeChannel) observeClaudeCheckResult(r *claudeRun, f claudeFrame) {
	if len(r.bashObservations) == 0 {
		return
	}
	var message struct {
		Content []struct {
			Type    string
			ID      string `json:"tool_use_id"`
			IsError *bool  `json:"is_error"`
		}
	}
	if json.Unmarshal(f.Message, &message) != nil || len(message.Content) != 1 {
		return
	}
	block := message.Content[0]
	bash, found := r.bashObservations[block.ID]
	if block.Type != "tool_result" || !found || bash.completed || bash.background {
		return
	}
	var result struct {
		Stdout                                                      *string
		Interrupted                                                 *bool
		BackgroundTaskID, BackgroundedByUser, AssistantBackgrounded json.RawMessage
	}
	structured := json.Unmarshal(f.ToolResult, &result) == nil && result.Stdout != nil
	var failure string
	failed := block.IsError != nil && *block.IsError && json.Unmarshal(f.ToolResult, &failure) == nil && claudeExitedFailure(failure)
	if !failed && (!structured || result.Interrupted == nil || *result.Interrupted ||
		nonemptyClaudeBackground(result.BackgroundTaskID) || nonemptyClaudeBackground(result.BackgroundedByUser) ||
		nonemptyClaudeBackground(result.AssistantBackgrounded)) {
		return // Still outstanding, so delivery cannot rely on stale proof.
	}
	bash.completed = true
	r.bashObservations[block.ID] = bash
	if r.check.observe(block.ID, true, nil) {
		s.resetLocked(r)
	}
	observed := &CommandObservation{Phase: "completed", CWD: s.opts.WritableRoot, Command: bash.command}
	if bash.command != "" {
		if failed {
			observed.Output = boundedCommandOutput(failure)
		} else {
			observed.Output = boundedCommandOutput(*result.Stdout)
			if block.IsError != nil && !*block.IsError {
				zero := 0
				observed.ExitCode = &zero
			}
		}
	}
	s.emitLocked(r, Event{Kind: EventCommand, ItemID: block.ID, Command: observed})
}

func claudeExitedFailure(failure string) bool {
	// Native Bash error results start with this line only when a process
	// exited. Treat denials, timeouts and unrecognized results as pending.
	line, _, _ := strings.Cut(failure, "\n")
	code, ok := strings.CutPrefix(strings.ToLower(strings.TrimSpace(line)), "exit code ")
	if !ok {
		return false
	}
	value, err := strconv.Atoi(code)
	return err == nil && value != 0
}

func nonemptyClaudeBackground(raw json.RawMessage) bool {
	switch string(raw) {
	case "", "null", "false", `""`:
		return false
	default:
		return true
	}
}
