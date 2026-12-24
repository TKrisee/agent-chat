// Package credential keeps MCP secrets and sign-ins in the system's
// credential store, each under a fixed name.
package credential

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"slices"
	"strconv"
	"sync"
)

var (
	ErrNotFound    = errors.New("credential not found")
	ErrUnavailable = errors.New("system credential store is unavailable")
)

// Backend is a credential store: the system's (NewSystem), or a test's. It
// fails with ErrNotFound, ErrUnavailable or the context's error.
type Backend interface {
	Get(ctx context.Context, account string) ([]byte, error)
	Put(ctx context.Context, account string, data []byte) error
	Delete(ctx context.Context, account string) error
}

// pieceSize is within every system store's limit for one value (Windows
// allows 2,560 bytes).
const pieceSize = 2048

// Vault stores each value as base64 in numbered pieces, under accounts
// scoped to one app data directory.
type Vault struct {
	backend Backend
	scope   string
	mu      sync.Mutex
	// cache holds what this session saved or loaded, so the store is asked
	// once per value.
	cache map[string][]byte
}

// New scopes credential accounts to the canonical app data directory.
func New(backend Backend, profile string) *Vault {
	sum := sha256.Sum256([]byte(profile))
	return &Vault{backend: backend, scope: hex.EncodeToString(sum[:]), cache: map[string][]byte{}}
}

// Save overwrites the value under name.
func (v *Vault) Save(ctx context.Context, name string, data []byte) error {
	if v == nil {
		return ErrUnavailable
	}
	n := 0
	for piece := range slices.Chunk(base64.RawStdEncoding.AppendEncode(nil, data), pieceSize) {
		if err := v.backend.Put(ctx, v.account(name, n), piece); err != nil {
			return err
		}
		n++
	}
	if err := v.removeFrom(ctx, name, n); err != nil { // of a longer value before
		return err
	}
	v.remember(name, data)
	return nil
}

func (v *Vault) Load(ctx context.Context, name string) ([]byte, error) {
	if v == nil {
		return nil, ErrUnavailable
	}
	v.mu.Lock()
	cached, ok := v.cache[name]
	v.mu.Unlock()
	if ok {
		return bytes.Clone(cached), nil
	}
	var text []byte
	for n := 0; ; n++ {
		piece, err := v.backend.Get(ctx, v.account(name, n))
		if errors.Is(err, ErrNotFound) && n > 0 {
			break
		}
		if err != nil {
			return nil, err
		}
		text = append(text, piece...)
	}
	data, err := base64.RawStdEncoding.AppendDecode(nil, text)
	if err != nil {
		return nil, ErrUnavailable
	}
	v.remember(name, data)
	return data, nil
}

// Remove deletes the value under name, if there is one.
func (v *Vault) Remove(ctx context.Context, name string) error {
	if v == nil {
		return ErrUnavailable
	}
	v.mu.Lock()
	delete(v.cache, name)
	v.mu.Unlock()
	return v.removeFrom(ctx, name, 0)
}

func (v *Vault) removeFrom(ctx context.Context, name string, n int) error {
	for ; ; n++ {
		if err := v.backend.Delete(ctx, v.account(name, n)); errors.Is(err, ErrNotFound) {
			return nil
		} else if err != nil {
			return err
		}
	}
}

func (v *Vault) remember(name string, data []byte) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.cache[name] = bytes.Clone(data)
}

func (v *Vault) account(name string, n int) string {
	return v.scope + "." + name + "." + strconv.Itoa(n)
}
