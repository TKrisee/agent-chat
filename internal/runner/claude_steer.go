package runner

import (
	"context"
	"strings"
)

// steerCallback names the one PostToolUse hook the runner registers
// on every Claude channel with tools. It is how Turn.Steer reaches a running
// Claude turn: queued input arrives at the turn's next tool call.
const steerCallback = "slop-machine-steer"

// finalTool is the tool a turn hands its answer in with. Claude does nothing
// after it, so input given there would be lost.
const finalTool = "StructuredOutput"

func steerHooks(id string) map[string]any {
	return map[string]any{"type": "control_request", "request_id": id, "request": map[string]any{
		"subtype": "initialize",
		"hooks":   map[string]any{"PostToolUse": []any{map[string]any{"matcher": "", "hookCallbackIds": []string{steerCallback}}}},
	}}
}

// answerSteering replies to one hook callback with the turn's queued
// steering input as additional context, or with nothing. The input counts as
// delivered once the reply is sent.
func (s *claudeChannel) answerSteering(ctx context.Context, steered []*claudeSteer, requestID string) {
	response := map[string]any{}
	if len(steered) != 0 {
		inputs := make([]string, len(steered))
		for i, steer := range steered {
			inputs[i] = steer.input
		}
		response["hookSpecificOutput"] = map[string]string{"hookEventName": "PostToolUse", "additionalContext": strings.Join(inputs, "\n")}
	}
	err := s.proc.writeLine(ctx, map[string]any{"type": "control_response", "response": map[string]any{
		"request_id": requestID, "subtype": "success", "response": response,
	}})
	if err != nil {
		err = ErrTurnEnded
	}
	for _, steer := range steered {
		steer.delivered <- err
	}
}
