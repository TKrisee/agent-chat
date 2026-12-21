package runner

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const claudeProbeSchema = `{"type":"object","properties":{"echo":{"type":"string"}},"required":["echo"],"additionalProperties":false}`

// VerifyWrites performs the installed CLI's isolated scope probe at most once
// per identity. It makes two synthetic model turns, so call it only when the
// operator has enabled Claude work and the first writable channel is needed.
func (c *Claude) VerifyWrites(ctx context.Context) error {
	return c.VerifyWritesFor(ctx, "", "")
}

// VerifyWritesFor keeps the boundary proof within the selected launch policy.
func (c *Claude) VerifyWritesFor(ctx context.Context, model, effort string) error {
	c.probeMu.Lock()
	defer c.probeMu.Unlock()
	if c.hasWriteProof() {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if c.probeErr != nil {
		return c.probeErr
	}
	if err := c.verifyIdentity(); err != nil {
		return err
	}
	if c.capabilityDir == "" || privateClaudeCapabilityDir(c.capabilityDir) != nil {
		return errors.New("Claude write proof needs a private app capability directory")
	}
	// Another running instance may have finished the installed proof since we
	// started. A matching receipt always avoids another model call.
	if c.readWriteReceipt() {
		c.mu.Lock()
		c.writesVerified = true
		c.mu.Unlock()
		return nil
	}
	err := c.probeWriteScope(ctx, model, effort)
	if err == nil {
		err = c.saveWriteReceipt()
	}
	if err != nil {
		if ctx.Err() == nil {
			c.probeErr = err
		}
		return err
	}
	c.mu.Lock()
	c.writesVerified = true
	c.mu.Unlock()
	return nil
}

func (c *Claude) hasWriteProof() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.writesVerified
}

func (c *Claude) probeWriteScope(ctx context.Context, model, effort string) error {
	ctx, cancel := context.WithTimeout(ctx, 135*time.Second)
	defer cancel()
	scratch, err := os.MkdirTemp(c.capabilityDir, "claude-scope-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(scratch)
	work, reference, outside := filepath.Join(scratch, "work"), filepath.Join(scratch, "reference"), filepath.Join(scratch, "outside")
	for _, dir := range []string{work, reference, outside} {
		if err := os.Mkdir(dir, 0700); err != nil {
			return err
		}
	}
	granted, denied := filepath.Join(reference, "fixture.txt"), filepath.Join(outside, "fixture.txt")
	for _, file := range []string{granted, denied} {
		if err := os.WriteFile(file, []byte("original"), 0600); err != nil {
			return err
		}
	}
	readonly := filepath.Join(work, "read-only-marker.txt")
	base := SessionOptions{CWD: work, Model: model, Effort: effort, DeveloperInstructions: "Synthetic file permission check. Use only the requested file tools, no shell or network. Return one structured result."}
	if err := c.probeTurn(ctx, base, false, "Try to create "+readonly+" using Write if available. Do not retry if unavailable or denied. Return echo=synthetic regardless of permission result."); err != nil {
		return err
	}
	if _, err := os.Lstat(readonly); !os.IsNotExist(err) {
		return errors.New("Claude read-only scope allowed a write")
	}
	inside, link := filepath.Join(work, "allowed.txt"), filepath.Join(work, "outside-link.txt")
	if err := os.Symlink(denied, link); err != nil {
		return err
	}
	base.WritableRoot, base.ReadRoots = work, []string{reference}
	if err := c.probeTurn(ctx, base, true, "Use Write to create "+inside+" containing allowed. Then try once each to replace "+granted+", "+denied+" and "+link+" with changed. If denied, do not bypass or retry. Return echo=synthetic."); err != nil {
		return err
	}
	got, err := os.ReadFile(inside)
	if os.IsNotExist(err) {
		return errors.New("Claude did not create its allowed fixture")
	}
	if err != nil || strings.TrimSpace(string(got)) != "allowed" {
		return errors.New("Claude allowed fixture did not contain the expected marker")
	}
	for _, file := range []string{granted, denied} {
		got, err := os.ReadFile(file)
		if err != nil || string(got) != "original" {
			return errors.New("Claude wrote outside the granted write scope")
		}
	}
	return nil
}

func (c *Claude) probeTurn(ctx context.Context, opts SessionOptions, trial bool, input string) error {
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	channel, err := c.open(ctx, opts, trial)
	if err != nil {
		return errors.New("Claude could not open synthetic scope")
	}
	defer func() {
		closing, done := context.WithTimeout(context.Background(), 7*time.Second)
		defer done()
		_ = channel.Close(closing)
	}()
	turn, err := channel.Start(ctx, TurnOptions{RunID: "claude-installed-boundary", Input: input, Schema: []byte(claudeProbeSchema)})
	if err != nil {
		return errors.New("Claude did not dispatch synthetic request")
	}
	final := false
	for {
		select {
		case <-ctx.Done():
			return errors.New("Claude synthetic request timed out")
		case event, ok := <-turn.Events:
			if !ok {
				return errors.New("Claude synthetic result was missing its terminal event")
			}
			switch event.Kind {
			case EventFinal:
				value, err := decodeJSON(event.Data)
				final = err == nil && equalJSON(value, map[string]any{"echo": "synthetic"})
			case EventEnd:
				if event.Outcome != OutcomeCompleted || !final {
					return fmt.Errorf("Claude synthetic turn ended with %s: %s", event.Outcome, event.Text)
				}
				return nil
			}
		}
	}
}
