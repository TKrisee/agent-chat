package store

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/TKrisee/slop-machine/internal/credential"
)

var ErrMCPCredentialsLocked = fmt.Errorf("MCP credentials locked: %w", credential.ErrUnavailable)

// mcpMetadata is what SQLite keeps of a server. Its secrets are in the vault
// under the server's ID, written before the row that names them.
type mcpMetadata struct {
	Command    string
	Args       []string
	URL        string
	EnvKeys    []string `json:",omitempty"`
	HeaderKeys []string `json:",omitempty"`
	// SignedIn is nil until the server is signed in to with OAuth, and false
	// once it needs a new sign-in.
	SignedIn *bool `json:",omitempty"`
}

func (m mcpMetadata) static() bool { return len(m.EnvKeys)+len(m.HeaderKeys) != 0 }

func (m mcpMetadata) signedIn() bool { return m.SignedIn != nil && *m.SignedIn }

// mcpValues are a server's secrets: static values, or an OAuth sign-in.
type mcpValues struct {
	Env     map[string]string    `json:",omitempty"`
	Headers map[string]string    `json:",omitempty"`
	OAuth   *MCPOAuthCredentials `json:",omitempty"`
}

func (s *Store) loadMCPValues(ctx context.Context, id string) (mcpValues, error) {
	var values mcpValues
	raw, err := s.vault.Load(ctx, id)
	if err == nil {
		err = json.Unmarshal(raw, &values)
	}
	return values, lockedMCP(ctx, err)
}

func (s *Store) saveMCPValues(ctx context.Context, id string, values mcpValues) error {
	raw, err := json.Marshal(values)
	if err != nil {
		return err
	}
	return lockedMCP(ctx, s.vault.Save(ctx, id, raw))
}

func (s *Store) removeMCPValues(ctx context.Context, id string) error {
	return lockedMCP(ctx, s.vault.Remove(ctx, id))
}

func lockedMCP(ctx context.Context, err error) error {
	if err == nil || ctx.Err() != nil {
		return ctx.Err()
	}
	return ErrMCPCredentialsLocked
}
