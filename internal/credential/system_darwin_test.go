//go:build darwin && cgo

package credential

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func TestMacProfileCredentialStorage(t *testing.T) {
	ctx := context.Background()
	prefix := strings.Repeat("a", 64)
	var stored []byte
	var writes int
	var blocked, falseReadback bool
	system := newMacSystem(func(operation int, profile string, data []byte) ([]byte, error) {
		if profile != "profile:"+prefix {
			t.Fatal("wrong native item scope")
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
	})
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
	if value, err := system.Get(ctx, other); err != nil || string(value) != largeValue {
		t.Fatal("failed native readback displaced the last verified cache")
	}
}

func TestMacProfileCachesVerifiedReads(t *testing.T) {
	ctx := context.Background()
	prefix := strings.Repeat("a", 64)
	account := prefix + ".first.manifest"
	original := []byte(`{"first.manifest":"original"}`)
	stored := original
	var reads, writes int
	allowRead, allowWrite := true, false
	system := newMacSystem(func(operation int, _ string, data []byte) ([]byte, error) {
		if operation == macRead {
			reads++
			if !allowRead {
				return nil, ErrUnavailable
			}
			return stored, nil
		}
		writes++
		if !allowWrite {
			return nil, ErrUnavailable
		}
		stored = append([]byte(nil), data...)
		return nil, nil
	})
	assertValue := func(want string) {
		t.Helper()
		value, err := system.Get(ctx, account)
		if err != nil || string(value) != want {
			t.Fatal("wrong cached value")
		}
	}
	assertValue("original")
	allowRead = false
	assertValue("original")
	if reads != 1 {
		t.Fatal("cached read fell through to the native backend")
	}
	if err := system.Put(ctx, account, []byte("updated")); !errors.Is(err, ErrUnavailable) || writes != 0 {
		t.Fatal("a denied fresh read permitted a write")
	}
	assertValue("original")

	allowRead = true
	if err := system.Delete(ctx, account); !errors.Is(err, ErrUnavailable) || writes != 1 {
		t.Fatal("a denied native delete reported success")
	}
	assertValue("original")
	allowWrite = true
	stored = []byte(`{"first.manifest":"external"}`)
	if err := system.Put(ctx, account, []byte("updated")); !errors.Is(err, ErrUnavailable) || writes != 1 {
		t.Fatal("a stale cached map overwrote external changes")
	}
	stored = original
	if err := system.Put(ctx, account, []byte("updated")); err != nil {
		t.Fatal(err)
	}
	assertValue("updated")
	if err := system.Delete(ctx, account); err != nil {
		t.Fatal(err)
	}
	if _, err := system.Get(ctx, account); !errors.Is(err, ErrNotFound) {
		t.Fatal("verified deletion did not update cache")
	}

	allowRead = false
	locked := newMacSystem(system.native)
	if _, err := locked.Get(ctx, account); !errors.Is(err, ErrUnavailable) {
		t.Fatal("locked startup produced a credential")
	}
	allowRead = true
	if _, err := locked.Get(ctx, account); !errors.Is(err, ErrNotFound) {
		t.Fatal("a later read did not retry native access")
	}
}

func TestMacProfileUnverifiedWritePreservesCleanup(t *testing.T) {
	ctx := context.Background()
	profile := "synthetic profile"
	var nativeValue []byte
	blockReads := false
	denyReadback := false
	system := newMacSystem(func(operation int, _ string, data []byte) ([]byte, error) {
		if operation == macRead {
			if blockReads {
				return nil, ErrUnavailable
			}
			if nativeValue == nil {
				return nil, ErrNotFound
			}
			return nativeValue, nil
		}
		nativeValue = append([]byte(nil), data...)
		blockReads = denyReadback
		return nil, nil
	})
	vault := New(system, profile)
	existing, err := vault.Save(ctx, []byte("verified"))
	if err != nil {
		t.Fatal(err)
	}
	denyReadback = true
	var pending string
	_, err = vault.SaveStaged(ctx, []byte("unverified"), func(ref string) error {
		pending = ref
		return nil
	})
	if !errors.Is(err, ErrUnavailable) || pending == "" {
		t.Fatal("expected journaled write with unverified readback")
	}
	if err := vault.Remove(ctx, pending); !errors.Is(err, ErrUnavailable) {
		t.Fatal("cached miss settled a journal entry for a potential native write")
	}
	if value, err := vault.Load(ctx, existing); err != nil || string(value) != "verified" {
		t.Fatal("unverified write invalidated existing verified values")
	}
	blockReads = false
	if err := vault.Remove(ctx, pending); !errors.Is(err, ErrUnavailable) {
		t.Fatal("native state differs from verified cache and cannot settle cleanup in this run")
	}
	restarted := newMacSystem(system.native)
	denyReadback = false
	if err := New(restarted, profile).Remove(ctx, pending); err != nil {
		t.Fatal("restart did not recover and remove the uncertain entry", err)
	}
}
