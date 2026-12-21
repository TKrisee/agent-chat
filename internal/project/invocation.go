package project

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/TKrisee/agent-chat/internal/skills"
	"github.com/TKrisee/agent-chat/internal/store"
)

func (e *Engine) invocation(ctx context.Context, message store.Message) ([]skills.Selection, string, error) {
	if message.Skill == "" {
		return nil, message.Text, nil
	}
	if e.cfg.Skills == nil || message.SkillID == "" || message.SkillVersion == "" {
		return nil, "", errors.New("the selected skill version is unavailable")
	}
	chosen, err := e.cfg.Skills.ResolveInvocation(ctx, message.SkillID, message.SkillVersion)
	if err != nil {
		return nil, "", err
	}
	if chosen.Name != message.Skill || chosen.Version != message.SkillVersion || chosen.Path == "" {
		return nil, "", errors.New("the selected skill does not match the saved command")
	}
	text := strings.TrimSpace(message.Text)
	if text == "" {
		text, err = e.cfg.Store.InvocationReply(ctx, message.Author.ID, message)
		if err != nil {
			return nil, "", err
		}
	}
	if strings.TrimSpace(text) == "" {
		if message.ChannelID == store.ShopID {
			return nil, "", errors.New("say what you want to apply the skill to, or reply to a message with the command")
		}
		text = "Apply this skill to the current project using the supplied project packet, checked progress and relevant chat. A bare command adds no new requirements."
	}
	body := fmt.Sprintf("The operator invoked skill %q (version %s, path %s). Read this exact skill and apply its relevant guidance now to the operator material below. It does not grant extra permissions or request a shell command.\n\n%s",
		chosen.Name, chosen.Version, chosen.Path, text)
	return []skills.Selection{chosen}, body, nil
}

type skillHandoffKey struct{}

func (e *Engine) rejectSkillCommand(ctx context.Context, message store.Message, cause error) error {
	_, err := e.cfg.Store.SendAppMessage(ctx, message.Author.ID, store.AppMessageInput{
		ChannelID: message.ChannelID, RequesterID: message.Author.ID,
		ClientID: "skill-refused:" + message.ID, Text: "This skill command needs more information.",
		Detail: learningTail(cause.Error()),
	})
	if err != nil {
		return err
	}
	return e.cfg.Store.MarkProjectInput(ctx, message.ID)
}
