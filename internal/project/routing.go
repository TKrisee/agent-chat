package project

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/TKrisee/agent-chat/internal/runner"
	"github.com/TKrisee/agent-chat/internal/store"
)

type workerTargetKey struct{}

type privateTurnKey struct{}

func workerTarget(message store.Message) string {
	if strings.HasPrefix(message.TargetMemberID, "worker:") {
		return strings.TrimPrefix(message.TargetMemberID, "worker:")
	}
	return message.ThreadOf
}

func (e *Engine) routeProjectMessage(ctx context.Context, s *projectState, message store.Message) error {

	if isStatus(message) {
		return e.projectStatus(ctx, s, message)
	}
	if isPstackExplanation(message) {
		return e.pstackExplanation(ctx, s, message)
	}
	if s.Done {
		if err := e.syncMembers(ctx, s); err != nil {
			return e.inputError(ctx, message, err)
		}
	}
	if isPstackCorrect(message) {
		// Corrections request normal project work even when tagged.
		return e.followUp(ctx, s, message)
	}
	target := workerTarget(message)
	if target == "" {
		return e.followUp(ctx, s, message)
	}
	if message.TargetMemberID != "" {
		active, err := e.cfg.Store.WorkerMentionActive(ctx, s.RequesterID, s.ProjectID, message.TargetMemberID)
		if err != nil {
			return err
		}
		if !active {
			if message.Skill != "" {
				return e.followUp(context.WithValue(ctx, skillHandoffKey{}, true), s, message)
			}
			return e.finishUnavailableWorker(ctx, s, message)
		}
	}

	for _, part := range s.Plan.Parts {
		if target == store.ProjectPartID(s.ProjectID, s.Plan.Milestone.Number, part.ID) {
			_, completed := s.Completed[part.ID]
			if s.Done || completed {
				if message.Skill != "" {
					return e.followUp(context.WithValue(ctx, skillHandoffKey{}, true), s, message)
				}
				break
			}
			if message.Skill != "" && s.Parked && s.Hold != "input" {
				return e.followUp(context.WithValue(ctx, skillHandoffKey{}, true), s, message)
			}
			return e.workerMessage(ctx, s, part, target, message)
		}
	}
	if message.Skill != "" {
		return e.followUp(context.WithValue(ctx, skillHandoffKey{}, true), s, message)
	}

	return e.finishUnavailableWorker(ctx, s, message)
}

func (e *Engine) finishUnavailableWorker(ctx context.Context, s *projectState, message store.Message) error {
	if err := e.post(ctx, s, "That worker’s part is no longer active. Send the lead any new work."); err != nil {
		return err
	}
	if s.Delivery == nil && s.Hold == "input" && !hasOpenQuestion(s) {
		s.Hold = ""
		s.Parked = false
	}
	return e.save(ctx, s, message.ID)
}

func (e *Engine) workerMessage(ctx context.Context, s *projectState, part partSpec, target string, message store.Message) error {
	actor := partRole(part)
	ctx, clear := e.activity(ctx, actor, actor+" responding to a message", s.ChannelID, "thread:"+target)
	defer clear()
	tip, err := e.cfg.Workspaces.InternalTip(ctx, s.Repository)
	if err != nil {
		return err
	}
	packet, err := e.contextPacket(ctx, s, tip)
	if err != nil {
		return err
	}
	model := ""
	if part.Model != nil {
		model = *part.Model
	}
	provider, name := modelChoice(model)
	picks, operatorInput, invocationErr := e.invocation(ctx, message)
	if invocationErr != nil {
		return e.rejectSkillCommand(ctx, message, invocationErr)
	}
	opts := runner.SessionOptions{
		CWD: filepath.Dir(packet), Model: name, Provider: provider, ProjectID: s.ProjectID, Role: "worker", Narrow: part.Narrow,
		DeveloperInstructions: "Reply as the selected project's worker. This is a read-only chat turn. Briefly answer the operator about the assigned part using the supplied project packet. Do not edit files or claim to have edited them. Put your answer in summary, status done, prepare null, blocker null. If the operator requests changes, explain what should change so the lead can revise the plan. If they ask for an image, say to ask in the main project chat so a writable Codex worker can help. Do not generate or claim an image in a private or read-only reply.",
	}
	if len(picks) > 0 {
		if err := e.addSkillContext(ctx, &opts, "worker", turnScope{Picks: picks}); err != nil {
			return err
		}
	}
	channel, err := e.cfg.Runner.Open(ctx, opts)
	if err != nil {
		return err
	}
	provider, name = actualChoice(channel, model)
	actor, err = e.cfg.Store.StartPartWorker(ctx, s.RequesterID, s.ProjectID, target, provider, name)
	if err != nil {
		closeChannel(channel)
		return err
	}
	defer e.finishPartWorker(ctx, s, target)
	defer closeChannel(channel)
	if activity, ok := ctx.Value(activityKey{}).(*activityScope); ok {
		activity.actor = actor
		setActivity(ctx, actor+" responding to a message")
	}

	var report workerReport
	prompt := fmt.Sprintf("Project context: %s\nPart: %s (%s)\nOriginal goal: %s\nOperator message: %s", packet, part.ID, part.Title, part.Goal, operatorInput)
	ctx = context.WithValue(ctx, receiptKey{}, inputReceipt{message: message, recipient: "worker:" + target})

	if err := e.askValid(ctx, channel, s, "WorkerReport", prompt, &report, func() error { return validateReport(report) }); err != nil {
		return err
	}
	provider, name = actualChoice(channel, model)
	author := store.Author{ID: "worker:" + target, Name: actor, Kind: "worker", Provider: provider, Model: name}
	if message.TargetMemberID != "" {
		err = e.cfg.Store.SendTargetedMessage(ctx, s.RequesterID, store.TargetedMessageInput{
			ProjectID: s.ProjectID, SourceMessageID: message.ID, Text: report.Summary, Author: author,
		})
	} else {
		err = e.cfg.Store.SendPartMessage(ctx, s.RequesterID, store.PartMessageInput{
			ProjectID: s.ProjectID, PartID: target, ClientID: "answer:" + message.ID, Text: report.Summary, Author: author,
		})
	}
	if err != nil {
		return err
	}
	if !s.Done && message.TargetMemberID == "" {
		// Target attribution is retained in the lead request; only a validated
		// revision can change accepted project scope or unblock a held candidate.
		message.Text = "For part " + part.ID + ": " + message.Text + "\nThe assigned worker replied: " + report.Summary
		return e.followUp(ctx, s, message)
	}
	if s.Delivery == nil && s.Hold == "input" && !hasOpenQuestion(s) {
		s.Hold = ""
		s.Parked = false
	}
	return e.save(ctx, s, message.ID)
}
