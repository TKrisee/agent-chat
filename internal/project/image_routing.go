package project

import (
	"errors"

	"github.com/TKrisee/slop-machine/internal/store"
)

func validateImageReply(output leadTurn, messages []store.Message) error {
	if !validImageRequest(output.Image) || output.Plan != nil || output.Review != nil || output.Done ||
		len(output.Questions)+len(output.Rules)+len(output.Assumptions)+len(output.Dropped) != 0 || operatorMessage(messages).ID == "" {
		return errors.New("an attachment-only image needs the customer's request and only replies beside it")
	}
	return nil
}
