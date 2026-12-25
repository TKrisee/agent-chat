package credential

import (
	"context"
	"errors"

	"github.com/zalando/go-keyring"
)

// NewSystem is the system's credential store: the macOS Keychain, the
// Secret Service on Linux or the Windows Credential Manager. Where none is
// available every call fails, so the app refuses to save secrets.
func NewSystem() Backend { return system{} }

const service = "Agent Chat" // the app's former name: saved secrets are found under it

type system struct{}

func (system) Get(ctx context.Context, account string) ([]byte, error) {
	value, err := call(ctx, func() (string, error) { return keyring.Get(service, account) })
	return []byte(value), err
}

func (system) Put(ctx context.Context, account string, data []byte) error {
	_, err := call(ctx, func() (string, error) { return "", keyring.Set(service, account, string(data)) })
	return err
}

func (system) Delete(ctx context.Context, account string) error {
	_, err := call(ctx, func() (string, error) { return "", keyring.Delete(service, account) })
	return err
}

// call stops waiting when ctx ends, because a system prompt can hold the
// store's answer open.
func call(ctx context.Context, op func() (string, error)) (string, error) {
	type answer struct {
		value string
		err   error
	}
	done := make(chan answer, 1)
	go func() {
		value, err := op()
		done <- answer{value, err}
	}()
	select {
	case got := <-done:
		switch {
		case errors.Is(got.err, keyring.ErrNotFound):
			return "", ErrNotFound
		case got.err != nil:
			return "", ErrUnavailable
		}
		return got.value, nil
	case <-ctx.Done():
		return "", ctx.Err()
	}
}
