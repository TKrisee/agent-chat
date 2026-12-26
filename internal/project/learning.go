package project

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/TKrisee/slop-machine/internal/mcpproxy"
	"github.com/TKrisee/slop-machine/internal/store"
)

// What the agents learn is kept in the skill library, for every project. The
// Lead writes there with save_skill: when the customer gives a tip, when a
// part needs a way of working nobody has written down, and in the /learn turn
// that the app asks for after a milestone.

type learningFailure struct {
	Part, Command, Stdout string
}

func learningTail(text string) string { return tail(text, 1600) }

// tail is the last limit bytes of text.
func tail(text string, limit int) string {
	if len(text) > limit {
		return text[len(text)-limit:]
	}
	return text
}

// leadTools are the app's tools of a Lead session.
func (e *Engine) leadTools(ctx context.Context, s *projectState) []mcpproxy.Internal {
	tools := append(e.chatTools(s.ProjectID, leadID(s.ProjectID)), e.collectionTool(s.ProjectID), e.historyTool(s), e.skillTool(s.ProjectID), e.programTool())
	if e.canDraw(ctx, s.ProjectID) {
		tools = append(tools, e.pictureTool(s.ProjectID))
	}
	return tools
}

// skillWrites keeps two of a project's Lead turns, or two projects, from
// writing over each other's lesson.
var skillWrites sync.Mutex

func (e *Engine) skillTool(projectID string) mcpproxy.Internal {
	read := time.Now() // what the session can have read of the library
	return mcpproxy.Internal{
		Name: "save_skill", Description: "Keep a way of working as a skill, for the agents of every project. Read the house skill skill-writing first. A name the library has gets your new text, so read that skill and keep what is still right in it.",
		InputSchema: map[string]any{
			"type": "object", "additionalProperties": false, "required": []string{"learned"},
			"properties": map[string]any{
				"name":        text("The skill's name, in lowercase letters, numbers and hyphens."),
				"description": text("When to apply it, in one line. The library's list shows only this."),
				"text":        text("The whole text of its SKILL.md."),
				"out_of_use":  map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Names of learned skills this one replaces. Without a name and a text: the ones the customer doesn't want any more."},
				"learned":     text("What every project does from now on because of this, in one plain sentence. The chat shows it to the customer."),
				"files":       filesArgument,
			},
		},
		Handle: func(ctx context.Context, args json.RawMessage) (string, error) {
			var in struct {
				Name, Description, Text, Learned string
				OutOfUse                         []string `json:"out_of_use"`
				Files                            []string
			}
			if err := json.Unmarshal(args, &in); err != nil {
				return "", errors.New("give name, description, text and learned as texts, and files as a list of paths")
			}
			write := in.Name != ""
			if strings.TrimSpace(in.Learned) == "" || strings.TrimSpace(in.Text) == "" == write || !write && len(in.OutOfUse) == 0 {
				return "", errors.New("give the skill's name and whole text, and say in learned what every project does from now on")
			}
			files, err := workplaceOf(ctx).read(in.Files)
			if err != nil {
				return "", err
			}
			skillWrites.Lock()
			defer skillWrites.Unlock()
			if err := e.cfg.Skills.CheckLearned(in.OutOfUse); err != nil {
				return "", err
			}
			if have, _ := e.cfg.Skills.Pick([]string{in.Name}); len(have) == 1 {
				if info, err := os.Stat(have[0].Path); err == nil && info.ModTime().After(read) {
					read = time.Now()
					return "", fmt.Errorf("%s has a new text since you read it: read it again, keep what is new in it, and save it then", in.Name)
				}
			}
			detail := "Skill for every project: " + in.Name
			if write {
				more := map[string][]byte{}
				for _, file := range files {
					path, data := file.File()
					more[path] = data
				}
				if err := e.cfg.Skills.Save(in.Name, hideSecrets(in.Description), hideSecrets(in.Text), more); err != nil {
					return "", err
				}
			} else {
				detail = "Out of use: " + strings.Join(in.OutOfUse, ", ")
			}
			for _, name := range in.OutOfUse {
				if err := e.cfg.Skills.Archive(name, true); err != nil {
					return "", err
				}
			}
			read = time.Now()
			_, _, err = e.say(ctx, store.ChatPost{ProjectID: projectID, From: leadID(projectID), Text: in.Learned, Detail: detail})
			return "Saved, and the customer reads your sentence in the chat. Name the skill in the parts that need it.", err
		},
	}
}

// learnFrom has the Lead look at a delivered milestone for what other
// projects can use, in a turn beside the work. A milestone of small edits
// that all went well has nothing to learn from.
func (e *Engine) learnFrom(ctx context.Context, s *projectState) error {
	worth := len(s.LearningEvidence) != 0 || len(s.LearningCorrections) != 0
	var seen strings.Builder
	fmt.Fprintf(&seen, "Milestone %d: %s\n", s.Plan.Milestone.Number, s.Plan.Milestone.Title)
	for _, part := range s.Plan.Parts {
		worth = worth || !part.Narrow
		fmt.Fprintf(&seen, "\n%s (skills: %s)\n%s\n", part.Title, strings.Join(part.Skills, ", "), s.Completed[part.ID].Summary)
	}
	for _, failure := range s.LearningEvidence {
		fmt.Fprintf(&seen, "\nFailed in %s: %s\n%s\n", failure.Part, failure.Command, failure.Stdout)
	}
	for _, correction := range s.LearningCorrections {
		fmt.Fprintf(&seen, "\nThe customer corrected: %s\n", correction)
	}
	s.LearningEvidence, s.LearningCorrections = nil, nil
	if !worth {
		return nil
	}
	_, err := e.cfg.Store.SendAppMessage(ctx, store.AppMessageInput{ChannelID: s.ChannelID, ClientID: fmt.Sprintf("learn:%d", s.Plan.Milestone.Number),
		TargetMemberID: leadID(s.ProjectID), Skill: "learn", Text: "The Lead looks at what other projects can learn from this milestone.", Detail: seen.String()})
	return err
}
