package project

import (
	"context"

	"github.com/TKrisee/agent-chat/internal/store"
)

type receiptKey struct{}

type inputReceipt struct {
	message   store.Message
	recipient string
	handoff   bool
}

func (e *Engine) receiveInput(ctx context.Context, receipt inputReceipt, steered *store.MessageSteering) {
	if receipt.message.ID == "" || receipt.message.Action != nil || receipt.message.Author.Kind != "operator" {
		return
	}
	state := "received"
	if receipt.handoff {
		state = "handed_off"
	}
	_, _ = e.cfg.Store.SetMessageRouting(ctx, receipt.message.Author.ID, receipt.message.ID,
		store.MessageRouting{State: state, RecipientID: receipt.recipient}, steered)
}
