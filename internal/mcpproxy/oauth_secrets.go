package mcpproxy

import (
	"context"
	"errors"
	"sync"
)

type secretScopeKey struct{}

// OAuthSecrets is available to the refresh-only HTTP client factory. The
// transport adds a rotated access token before sending it to the upstream.
func OAuthSecrets(ctx context.Context) *SecretSet {
	secrets, _ := ctx.Value(secretScopeKey{}).(*SecretSet)
	return secrets
}

type SecretSet struct {
	mu     sync.RWMutex
	values map[string]struct{}
}

func (s *SecretSet) Add(secret string) error {
	if s == nil || secret == "" || len(secret) > 32<<10 {
		return errors.New("MCP OAuth credential could not be bound to the session")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, present := s.values[secret]; present {
		return nil
	}
	if len(s.values) >= 128 {
		return errors.New("MCP OAuth session credential rotation limit reached")
	}
	if s.values == nil {
		s.values = make(map[string]struct{})
	}
	s.values[secret] = struct{}{}
	return nil
}

func (s *SecretSet) contains(encoded []byte) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for secret := range s.values {
		if containsValue(encoded, secret) {
			return true
		}
	}
	return false
}

func (s *SecretSet) empty() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.values) == 0
}
