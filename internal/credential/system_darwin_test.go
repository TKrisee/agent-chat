//go:build darwin && cgo

package credential

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func TestMacProfileCredentialInteraction(t *testing.T) {
	ctx := context.Background()
	prefix := strings.Repeat("a", 64)
	var stored []byte
	var interactiveReads, writes int
	var blocked, falseReadback bool
	system := &macSystem{
		attempted: make(map[string]bool),
		native: func(operation int, profile string, data []byte, interactive bool) ([]byte, error) {
			if profile != "profile:"+prefix {
				t.Fatal("wrong native item scope")
			}
			if interactive {
				if operation != macRead {
					t.Fatal("interactive write")
				}
				interactiveReads++
			}
			if blocked {
				return nil, ErrUnavailable
			}
			if operation != macRead {
				if operation == macCreate && stored != nil || operation == macUpdate && stored == nil {
					t.Fatal("write did not distinguish create from update")
				}
				writes++
				stored = append([]byte(nil), data...)
				if falseReadback {
					stored = []byte("{}")
				}
				return nil, nil
			}
			if stored == nil {
				return nil, ErrNotFound
			}
			return stored, nil
		},
	}
	account := prefix + ".first.manifest"
	other := prefix + ".second.manifest"
	if err := system.Put(ctx, account, []byte("first")); err != nil {
		t.Fatal(err)
	}
	largeValue := strings.Repeat("x", 3000)
	if system.CredentialValueLimit() < 5_592_500 {
		t.Fatal("one macOS item cannot represent a full Vault record")
	}
	if err := system.Put(ctx, other, []byte(largeValue)); err != nil {
		t.Fatal(err)
	}
	if err := system.Delete(ctx, account); err != nil {
		t.Fatal(err)
	}
	system.EndStartup()
	if value, err := system.Get(ctx, other); err != nil || string(value) != largeValue {
		t.Fatal("logical deletion did not preserve the other account")
	}
	if _, err := system.Get(ctx, account); !errors.Is(err, ErrNotFound) {
		t.Fatal("deleted account remains")
	}
	blocked = true
	if err := system.Put(ctx, account, []byte("replacement")); !errors.Is(err, ErrUnavailable) || writes != 3 {
		t.Fatal("blocked native read attempted a reset")
	}
	blocked = false
	falseReadback = true
	if err := system.Put(ctx, account, []byte("replacement")); !errors.Is(err, ErrUnavailable) {
		t.Fatal("unverified write reported success")
	}
	if interactiveReads != 1 {
		t.Fatalf("got %d interactive reads", interactiveReads)
	}
}
