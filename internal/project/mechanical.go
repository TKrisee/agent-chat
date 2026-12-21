package project

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"

	"github.com/TKrisee/agent-chat/internal/store"
)

type mechanicalFailure struct {
	part, phase string
	cause       error
}

func (f *mechanicalFailure) Error() string { return f.phase + ": " + f.cause.Error() }
func (f *mechanicalFailure) Unwrap() error { return f.cause }

func partExecutionError(part string, cause error) error {
	var failure *mechanicalFailure
	if errors.As(cause, &failure) {
		return &mechanicalFailure{part: part, phase: failure.phase, cause: cause}
	}
	return fmt.Errorf("%s: %w", part, cause)
}

func (e *Engine) repairMechanicalFailure(ctx context.Context, s *projectState, cause error) (bool, error) {
	var failure *mechanicalFailure
	if !errors.As(cause, &failure) || s.MechanicalRepairs >= 2 || s.Quarantine != "" ||
		s.Control != "" || s.Delivery != nil || s.Advance != nil || s.WaveUpdate != nil {
		return false, nil
	}
	inputs, err := e.cfg.Store.PendingProjectInputs(ctx)
	if err != nil {
		return true, err
	}
	for _, input := range inputs {
		if input.ChannelID == s.ChannelID && !isStatus(input) {
			s.Hold = "input"
			return true, e.save(ctx, s, "")
		}
	}
	tip, err := e.cfg.Workspaces.InternalTip(ctx, s.Repository)
	if err != nil {
		return true, err
	}
	packet, err := e.contextPacket(ctx, s, tip)
	if err != nil {
		return true, err
	}
	channel, err := e.lead(ctx, s, filepath.Dir(packet))
	if err != nil {
		return true, err
	}
	s.MechanicalRepairs++
	if err := e.save(ctx, s, ""); err != nil {
		return true, err
	}
	prompt := fmt.Sprintf("The app paused the current milestone after a %s failure (part %q). Current project context: %s. Actual failure: %s. Return a revised plan for the same milestone. Retry with a corrected recipe, replace or drop the dependency, or replace a broken check with a test that executes the required behavior. Preserve all requirements and unaffected parts. Replace the failed part if one is identified, and any dependents whose assumptions changed. Static or simple apps should prefer zero dependencies and node --test on plain modules. Do not use source grep as a check. Ask a blocking question only for a genuine user decision such as paid access, credentials or changing requirements. Do not review or approve delivery here.",
		failure.phase, failure.part, packet, learningTail(cause.Error()))
	ticket, _ := e.cfg.Store.HomeCheckFailure(ctx, s.RequesterID, s.ProjectID, s.Plan.Revision)
	if ticket != "" {
		prompt += " If this recorded check failed because a licence or CLI sign-in needs the operator’s home, return no plan and one blocking question with request_home_folder=true and the concrete reason. The app supplies Allow and Keep private. Do not promise access. Otherwise use request_home_folder=false."
	}
	var output leadTurn
	err = e.askLead(ctx, channel, s, "Adapting after a failed check", prompt, &output, func() error {
		for _, question := range output.Questions {
			if question.RequestHome && (ticket == "" || output.Plan != nil || !question.Blocking || len(output.Questions) != 1) {
				return errors.New("request home access only as the single blocking question for a recorded failed check")
			}
		}
		if output.Review != nil || output.Done {
			return errors.New("repair cannot review or complete an unchecked change")
		}
		if output.Plan == nil {
			for _, question := range output.Questions {
				if question.Blocking {
					return nil
				}
			}
			return errors.New("return a corrected plan, or a genuine blocking question")
		}
		if failure.part != "" && !slices.Contains(output.Plan.Changes.Cancel, failure.part) {
			return fmt.Errorf("the failed part %q must be canceled and replaced or its work redistributed", failure.part)
		}
		return validatePlan(*output.Plan, &s.Plan, s.Roadmap[s.Plan.Milestone.Number-1])
	})
	if err != nil {
		return true, err
	}
	source := fmt.Sprintf("mechanical:%d:%d", s.Plan.Revision, s.MechanicalRepairs)
	if hint := e.sandboxSettingsHint(ctx, s, cause); hint != "" {
		for i := range output.Questions {
			if output.Questions[i].Blocking {
				output.Questions[i].Text += " " + hint
			}
		}
	}
	if err := e.saveQuestions(ctx, s, output.Questions, source); err != nil {
		return true, err
	}
	if err := e.replies(ctx, s, output, source, store.Message{}); err != nil {
		return true, err
	}
	if output.Plan != nil {
		if err := e.stageRevision(ctx, s, *output.Plan); err != nil {
			return true, err
		}
		applyRevision(s, *output.Plan)
	}
	s.Assumptions = append(s.Assumptions, output.Assumptions...)
	s.Parked = hasOpenQuestion(s)
	if err := e.save(ctx, s, ""); err != nil {
		return true, err
	}
	if output.Plan != nil {
		return true, e.projectPlan(ctx, s)
	}
	return true, nil
}
