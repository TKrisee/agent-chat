package credential_test

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"github.com/TKrisee/agent-chat/internal/credential"
	"github.com/TKrisee/agent-chat/internal/credential/credentialtest"
)

type inlineBackend struct{ *credentialtest.Backend }

func (inlineBackend) CredentialValueLimit() int { return 6 << 20 }

func TestVaultPortableChunksAndScope(t *testing.T) {
	backend := credentialtest.New()
	backend.Before = func(op, account string, data []byte) error {
		if len(account) > 160 || strings.Contains(account, "/") {
			t.Fatal("account exposed or exceeded its scope")
		}
		if op == "put" && (len(data) > 2048 || bytes.IndexFunc(data, func(r rune) bool { return r < 32 || r > 126 }) >= 0) {
			t.Fatal("portable payload was oversized or not ASCII")
		}
		return nil
	}
	ctx := t.Context()
	vault := credential.New(backend, "/synthetic/profile")
	data := bytes.Repeat([]byte{0x00, 0x7f, 0x81, 0xff}, 5000)
	ref, err := vault.Save(ctx, data)
	if err != nil || len(ref) != 32 || backend.Count() < 3 {
		t.Fatalf("portable multi-item save failed: %v", err)
	}
	second, err := vault.Save(ctx, data)
	if err != nil || second == ref {
		t.Fatal("replacement reused the old reference")
	}
	if got, err := vault.Load(ctx, ref); err != nil || !bytes.Equal(got, data) {
		t.Fatal("portable retrieval failed")
	}
	if _, err := credential.New(backend, "/synthetic/other-profile").Load(ctx, ref); !errors.Is(err, credential.ErrNotFound) {
		t.Fatal("reference was available in another profile")
	}
	if err := vault.Remove(ctx, ref); err != nil {
		t.Fatal(err)
	}
	if err := vault.Remove(ctx, ref); err != nil {
		t.Fatal("deletion was not idempotent")
	}
	if got, err := vault.Load(ctx, second); err != nil || !bytes.Equal(got, data) {
		t.Fatal("old reference removal broke the replacement")
	}
}

func TestVaultFailedSaveCleansAndSanitizes(t *testing.T) {
	for _, failure := range []string{"partial put", "readback mismatch"} {
		t.Run(failure, func(t *testing.T) {
			backend := credentialtest.New()
			backend.Before = func(op, account string, data []byte) error {
				if op == "put" && strings.HasSuffix(account, ".1") {
					if failure == "partial put" {
						return errors.New("private example data")
					}
					data[0] = 'Z'
				}
				return nil
			}
			vault := credential.New(backend, "/synthetic/profile")
			ref, err := vault.Save(t.Context(), bytes.Repeat([]byte("x"), 3500))
			if ref != "" || !errors.Is(err, credential.ErrUnavailable) || strings.Contains(err.Error(), "private") || backend.Count() != 0 {
				t.Fatalf("failed save leaked a reference or retained partial items: %v", err)
			}
		})
	}
}

func TestVaultRejectsCorruptPublishedRecord(t *testing.T) {
	backend := credentialtest.New()
	var account string
	backend.Before = func(op, key string, _ []byte) error {
		if op == "put" && strings.HasSuffix(key, ".0") {
			account = key
		}
		return nil
	}
	ctx := t.Context()
	vault := credential.New(backend, "fixture")
	ref, err := vault.Save(ctx, []byte("valid"))
	if err != nil || account == "" {
		t.Fatal("failed to publish test credential")
	}
	if err := backend.Put(ctx, account, []byte("broken!")); err != nil {
		t.Fatal(err)
	}
	if data, err := vault.Load(ctx, ref); data != nil || !errors.Is(err, credential.ErrUnavailable) {
		t.Fatal("corrupt value was accepted")
	}
}

func TestVaultLargeInlinePayloadUsesOneBackendItem(t *testing.T) {
	backend := inlineBackend{credentialtest.New()}
	puts, gets := 0, 0
	backend.Before = func(op, _ string, _ []byte) error {
		switch op {
		case "put":
			puts++
		case "get":
			gets++
		}
		return nil
	}
	ctx := t.Context()
	vault := credential.New(backend, "fixture")
	data := bytes.Repeat([]byte{0x00, 0xff}, 2<<20)
	ref, err := vault.Save(ctx, data)
	if err != nil || puts != 1 || gets != 1 || backend.Count() != 1 {
		t.Fatalf("large inline save did not use one verified item: %v, puts=%d gets=%d count=%d", err, puts, gets, backend.Count())
	}
	if got, err := vault.Load(ctx, ref); err != nil || !bytes.Equal(got, data) || gets != 2 {
		t.Fatal("large inline load did not use one item")
	}
	if err := vault.Remove(ctx, ref); err != nil || backend.Count() != 0 {
		t.Fatalf("inline item was not removed: %v", err)
	}
}

func TestVaultStagedReferenceRecoversPartialWrite(t *testing.T) {
	backend := credentialtest.New()
	vault := credential.New(backend, "fixture")
	var staged string
	backend.Before = func(op, account string, _ []byte) error {
		if op == "put" && staged == "" {
			t.Fatal("backend write arrived before durable reference")
		}
		if op == "put" && strings.HasSuffix(account, ".1") || op == "delete" {
			return credential.ErrUnavailable
		}
		return nil
	}
	ctx := t.Context()
	ref, err := vault.SaveStaged(ctx, bytes.Repeat([]byte("x"), 3500), func(ref string) error {
		staged = ref
		return nil
	})
	if staged == "" || ref != "" || !errors.Is(err, credential.ErrUnavailable) || backend.Count() != 2 {
		t.Fatalf("partial stage did not retain the manifest and first chunk: %v, count %d", err, backend.Count())
	}
	backend.Before = nil
	if err := vault.Remove(ctx, staged); err != nil || backend.Count() != 0 {
		t.Fatalf("could not retire durable partial write: %v, count %d", err, backend.Count())
	}
}
