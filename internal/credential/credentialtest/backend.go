// Package credentialtest supplies an in-memory credential backend for tests.
package credentialtest

import (
	"context"
	"sync"

	"github.com/TKrisee/slop-machine/internal/credential"
)

type Backend struct {
	mu    sync.Mutex
	items map[string][]byte
	// Before can inject an error without touching the map. Set it before use.
	Before func(operation, account string, data []byte) error
}

func New() *Backend { return &Backend{items: make(map[string][]byte)} }

func (b *Backend) Get(ctx context.Context, account string) ([]byte, error) {
	if err := b.before(ctx, "get", account, nil); err != nil {
		return nil, err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	data, ok := b.items[account]
	if !ok {
		return nil, credential.ErrNotFound
	}
	return append([]byte(nil), data...), nil
}

func (b *Backend) Put(ctx context.Context, account string, data []byte) error {
	if err := b.before(ctx, "put", account, data); err != nil {
		return err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.items[account] = append([]byte(nil), data...)
	return nil
}

func (b *Backend) Delete(ctx context.Context, account string) error {
	if err := b.before(ctx, "delete", account, nil); err != nil {
		return err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if _, ok := b.items[account]; !ok {
		return credential.ErrNotFound
	}
	delete(b.items, account)
	return nil
}

func (b *Backend) Count() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.items)
}

func (b *Backend) before(ctx context.Context, operation, account string, data []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if b.Before != nil {
		return b.Before(operation, account, data)
	}
	return nil
}
