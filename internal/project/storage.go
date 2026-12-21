package project

import (
	"context"
	"fmt"

	"github.com/TKrisee/agent-chat/internal/store"
)

type storageHold struct{ cause error }

func (e *storageHold) Error() string { return e.cause.Error() }
func (e *storageHold) Unwrap() error { return e.cause }

func (e *Engine) admitWork(path string) error {
	if e.cfg.AdmitWork != nil {
		if err := e.cfg.AdmitWork(path); err != nil {
			return &storageHold{cause: err}
		}
	}
	return nil
}

func (e *Engine) waitForStorage(ctx context.Context, s *projectState, disk *storageHold) error {
	if err := e.save(ctx, s, ""); err != nil {
		return err
	}
	if err := e.progress(ctx, s, "paused", "Waiting for free disk space"); err != nil {
		return err
	}
	_, err := e.cfg.Store.SaveAttention(ctx, s.RequesterID, store.AttentionInput{
		ChannelID: s.ChannelID, RequesterID: s.RequesterID, ClientID: fmt.Sprintf("disk:%d", s.Plan.Revision),
		Kind: "low_disk", Title: "Waiting for free disk space", Body: disk.Error(), NeedsReply: true,
	})
	return err
}
