package project

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/TKrisee/slop-machine/internal/skills"
	"github.com/TKrisee/slop-machine/internal/store"
)

func (e *Engine) invocation(ctx context.Context, message store.Message) ([]skills.Skill, string, error) {
	if message.Skill == "" {
		return nil, message.Text, nil
	}
	picks, missing := e.cfg.Skills.Pick([]string{message.Skill})
	if missing != nil {
		return nil, "", fmt.Errorf("there is no active skill called %s", message.Skill)
	}
	text := strings.TrimSpace(message.Text + "\n\n" + message.Detail)
	if text == "" && message.ReplyTo != nil {
		quoted, err := e.cfg.Store.Message(ctx, message.ReplyTo.MessageID)
		if err != nil {
			return nil, "", err
		}
		text = strings.TrimSpace(quoted.Text)
	}
	if text == "" {
		if message.ChannelID == store.ShopID {
			return nil, "", errors.New("say what you want to apply the skill to, or reply to a message with the command")
		}
		text = "Apply this skill to the current project using the supplied project packet, checked progress and relevant chat. A bare command adds no new requirements."
	}
	body := fmt.Sprintf("The operator invoked skill %q (path %s). Read this exact skill and apply its relevant guidance now to the operator material below. It does not grant extra permissions or request a shell command.\n\n%s",
		message.Skill, picks[0].Path, text)
	return picks, body, nil
}

func (e *Engine) rejectSkillCommand(ctx context.Context, message store.Message, cause error) error {
	_, err := e.cfg.Store.SendAppMessage(ctx, store.AppMessageInput{
		ChannelID: message.ChannelID, ClientID: "skill-refused:" + message.ID, Text: "That command didn’t work.",
		Detail: learningTail(cause.Error()),
	})
	if err != nil {
		return err
	}
	return e.cfg.Store.MarkProjectInput(ctx, message.ID)
}
