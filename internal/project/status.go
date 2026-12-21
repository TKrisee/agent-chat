package project

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/TKrisee/agent-chat/internal/store"
)

func isStatus(message store.Message) bool { return store.IsStatusSkill(message) }

type statusPart struct {
	Title, Goal, State, Check, Folder string
}

type statusPacket struct {
	Milestone, State string
	Parts            []statusPart
	OpenQuestions    []string
	LatestDelivery   string
	Quarantined      bool
}

func (e *Engine) statusContext(ctx context.Context, s *projectState, view store.ProjectStatusEvidence) (statusPacket, error) {
	out := statusPacket{Milestone: s.Plan.Milestone.Title, State: view.State, LatestDelivery: view.LatestDelivery, Quarantined: s.Quarantine != ""}
	goals := make(map[string]string, len(s.Plan.Parts))
	folders := make(map[string]string, len(s.Plan.Parts))
	for _, spec := range s.Plan.Parts {
		id := store.ProjectPartID(s.ProjectID, s.Plan.Milestone.Number, spec.ID)
		goals[id] = spec.Goal
		if len(s.Members) > 1 {
			if member, err := s.member(spec.Folder); err == nil {
				folders[id] = member.Name
			}
		}
	}
	for _, part := range view.Parts {
		out.Parts = append(out.Parts, statusPart{Title: part.Title, Goal: goals[part.ID], State: part.State, Check: part.Check, Folder: folders[part.ID]})
	}
	questions, err := e.cfg.Store.OpenQuestions(ctx, s.RequesterID, s.ChannelID)
	if err != nil {
		return out, err
	}
	for _, message := range questions {
		if message.Card != nil && message.Card.QuestionCard != nil {
			out.OpenQuestions = append(out.OpenQuestions, message.Card.QuestionCard.Question)
		}
	}
	return out, nil
}

func (e *Engine) projectStatus(ctx context.Context, s *projectState, message store.Message) error {
	if s == nil {
		return e.rejectSkillCommand(ctx, message, errors.New("open a project chat and send /status there"))
	}
	picks, request, err := e.invocation(ctx, message)
	if err != nil {
		return e.rejectSkillCommand(ctx, message, err)
	}
	worker := ""
	if strings.HasPrefix(message.TargetMemberID, "worker:") {
		worker = message.TargetMemberID
	}
	view, err := e.cfg.Store.ReadProjectStatus(ctx, s.RequesterID, s.ProjectID, s.Plan.Milestone.Number, worker)
	if err != nil {
		return err
	}
	author, role := leadAuthor(s), "lead"
	if worker != "" {
		if view.Worker == nil {
			return e.rejectSkillCommand(ctx, message, errors.New("that worker has finished; send /status to the Lead"))
		}
		member := view.Worker
		role = "worker"
		author = store.Author{ID: member.ID, Name: member.Name, Kind: "worker", Provider: member.Provider, Model: member.Model}
	}
	packet, err := e.statusContext(ctx, s, view)
	if err != nil {
		return err
	}
	data, err := json.Marshal(packet)
	if err != nil {
		return err
	}
	dir, err := os.MkdirTemp(e.cfg.ContextDir, "status-reply-")
	if err != nil {
		return err
	}
	defer os.Remove(dir)
	model := ""
	if worker != "" && author.Provider != "" && author.Model != "" {
		model = author.Provider + ":" + author.Model
	}
	channel, err := e.open(ctx, dir, role, "", model, false,
		turnScope{ProjectID: s.ProjectID, Picks: picks, ReplyOnly: true, StatusOnly: true})
	if err != nil {
		return e.rejectSkillCommand(ctx, message, err)
	}
	defer closeChannel(channel)

	prompt := fmt.Sprintf("%s\n\nGive a status reply only, up to five short lines. Use these actual facts, distinguish verified checks from pending work, and do not infer missing results. Do not start work, change the plan, ask new questions or approve delivery.\n\n%s", request, data)
	ctx = context.WithValue(ctx, receiptKey{}, inputReceipt{message: message, recipient: author.ID})
	var text string
	if worker == "" {
		var reply leadTurn
		err = e.ask(ctx, channel, nil, "LeadTurn", prompt, &reply)
		if err == nil && (reply.Plan != nil || reply.Review != nil || reply.Done || len(reply.Questions) > 0) {
			err = errors.New("status response was not a reply")
		}
		if err == nil {
			for _, entry := range reply.Replies {
				text += entry.Text + "\n"
			}
		}
	} else {
		var reply workerReport
		prompt += "\nUse summary for your reply, with status done, prepare null and blocker null."
		err = e.ask(ctx, channel, nil, "WorkerReport", prompt, &reply)
		if err == nil && (reply.Status != "done" || reply.Prepare != nil || reply.Blocker != nil) {
			err = errors.New("worker status response was not a reply")
		}
		text = reply.Summary
	}
	if err != nil || strings.TrimSpace(text) == "" {
		return e.rejectSkillCommand(ctx, message, errors.New("a read-only status reply is unavailable right now"))
	}
	text = strings.TrimSpace(text)
	author.Provider, author.Model = actualChoice(channel, "")
	if message.TargetMemberID != "" {
		err = e.cfg.Store.SendTargetedMessage(ctx, s.RequesterID, store.TargetedMessageInput{
			ProjectID: s.ProjectID, SourceMessageID: message.ID, Text: text, Author: author,
		})
	} else {
		err = e.cfg.Store.SaveLeadReply(ctx, s.RequesterID, s.ProjectID, "status:"+message.ID, text)
	}
	if err != nil {
		return err
	}
	return e.cfg.Store.MarkProjectInput(ctx, message.ID)
}
