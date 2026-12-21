package project

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"
	"unicode"

	"github.com/TKrisee/agent-chat/internal/runner"
	"github.com/TKrisee/agent-chat/internal/store"
)

type liveCorrection struct {
	Image       *imageRequest              `json:"image,omitempty"`
	Route       string                     `json:"route"`
	Assignments []liveCorrectionAssignment `json:"assignments"`
}

type liveCorrectionAssignment struct {
	PartID      string     `json:"part_id"`
	Instruction string     `json:"instruction"`
	Check       *checkSpec `json:"check"`
	KeepEdits   bool       `json:"keep_edits"`
}

func (e *Engine) routeLiveCorrection(ctx context.Context, state *projectState, message store.Message, live []partSpec) (liveCorrection, error) {
	out := liveCorrection{Route: "no_live_part"}
	if len(live) == 0 {
		return out, nil
	}
	prompt, schema := e.prompts["live-correction"], e.schemas["LiveCorrection"]
	if prompt == "" || len(schema) == 0 || len(message.Text) > 1600 || len(message.Attachments) != 0 {
		return out, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	recent, err := e.cfg.Store.Messages(ctx, state.RequesterID, state.ChannelID, 0, 10)
	if err != nil {
		return out, err
	}
	type activePart struct {
		ID, Title, Goal, Check string
		Image                  bool
	}
	packet := struct {
		Message string
		Active  []activePart
		Recent  []string
	}{Message: message.Text}
	for _, part := range live {
		packet.Active = append(packet.Active, activePart{
			ID: part.ID, Title: correctionLine(part.Title, 100), Goal: correctionLine(part.Goal, 220),
			Check: correctionLine(part.Check.Command, 140), Image: part.Image,
		})
	}
	for _, item := range recent {
		if item.ID != message.ID && item.Author.Kind == "operator" && item.TargetMemberID == "" &&
			item.ThreadOf == "" && item.Skill == "" && item.Action == nil {
			if text := correctionLine(item.Text, 240); text != "" {
				packet.Recent = append(packet.Recent, text)
			}
		}
	}
	encoded, err := json.Marshal(packet)
	if err != nil || len(encoded) > 8192 {
		return out, err
	}
	dir, err := os.MkdirTemp(e.cfg.ContextDir, "live-correction-")
	if err != nil {
		return out, err
	}
	defer os.Remove(dir)
	channel, err := e.cfg.Runner.Open(ctx, runner.SessionOptions{
		CWD: dir, ProjectID: state.ProjectID, Role: "routing", Effort: "low", NoTools: true, DeveloperInstructions: prompt,
	})
	if err != nil {
		logLiveCorrectionFailure("channel-open")
		return out, err
	}
	defer closeChannel(channel)
	if err := e.ask(ctx, channel, state, "LiveCorrection", string(encoded), &out); err != nil {
		logLiveCorrectionFailure(liveCorrectionFailure(err))
		return liveCorrection{}, err
	}
	if err := validateLiveCorrection(out, live); err != nil {
		logLiveCorrectionFailure("assignment-rejected")
		return liveCorrection{}, err
	}
	return out, nil
}

func logLiveCorrectionFailure(reason string) {
	if os.Getenv("AGENTCHAT_BENCHMARK_TIMINGS") == "1" {
		fmt.Fprintf(os.Stderr, "agentchat-benchmark stage=correction-route-detail reason=%s elapsed_ms=0\n", reason)
	}
}

func liveCorrectionFailure(err error) string {
	switch {
	case errors.Is(err, errInvalidResult):
		return "invalid-result"
	case errors.Is(err, runner.ErrTurnNotDispatched):
		return "not-dispatched"
	case errors.Is(err, context.DeadlineExceeded):
		return "deadline"
	}
	var outcome *modelOutcomeError
	if errors.As(err, &outcome) {
		if outcome.Detail == "turn attempted a tool outside its assigned scope" {
			return "prohibited-tool"
		}
		switch outcome.Outcome {
		case runner.OutcomeQuarantined:
			return "unconfirmed"
		case runner.OutcomeLimited:
			return "provider-limited"
		default:
			return "provider-terminal"
		}
	}
	return "engine-error"
}

func correctionLine(value string, limit int) string {
	value = strings.Join(strings.Fields(value), " ")
	runes := []rune(value)
	if len(runes) > limit {
		return string(runes[:limit])
	}
	return value
}

func validateLiveCorrection(result liveCorrection, live []partSpec) error {
	if result.Route == "image" {
		if len(result.Assignments) == 0 && validImageRequest(result.Image) {
			return nil
		}
		return errors.New("an attachment-only image needs a description and no revised assignments")
	}
	if result.Image != nil {
		return errors.New("image is only for the attachment-only route")
	}
	switch result.Route {
	case "new_scope", "question", "no_live_part":
		if len(result.Assignments) == 0 {
			return nil
		}
	case "steer":
		if len(result.Assignments) == 0 || len(result.Assignments) > len(live) {
			return errors.New("expected at least one unique live assignment")
		}
		allowed := make(map[string]bool, len(live))
		for _, part := range live {
			allowed[part.ID] = true
		}
		for _, item := range result.Assignments {
			if !allowed[item.PartID] || strings.TrimSpace(item.Instruction) == "" || len(item.Instruction) > 1000 ||
				strings.ContainsFunc(item.Instruction, unicode.IsControl) {
				return errors.New("correction has an unknown, duplicate or unsafe live assignment")
			}
			delete(allowed, item.PartID)
			if item.Check != nil {
				if err := validateCheck(*item.Check); err != nil {
					return err
				}
				if !directCorrectionCheck(item.Check.Command) {
					return fmt.Errorf("correction check must be a direct test command")
				}
			}
		}
		return nil
	}
	return errors.New("invalid live correction route or assignments")
}

func directCorrectionCheck(command string) bool {
	command = strings.TrimSpace(command)
	if len(command) > 256 || strings.ContainsAny(command, "|;&`$><\\\n\r") {
		return false
	}
	fields := strings.Fields(command)
	return len(fields) >= 2 && (fields[0] == "go" && fields[1] == "test" ||
		fields[0] == "node" && fields[1] == "--test" || fields[0] == "npm" && fields[1] == "test")
}
