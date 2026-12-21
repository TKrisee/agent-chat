package credential

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

var (
	ErrNotFound     = errors.New("credential not found")
	ErrUnavailable  = errors.New("system credential store is unavailable")
	errPayloadLimit = errors.New("credential exceeds the size limit")
)

type Backend interface {
	Get(ctx context.Context, account string) ([]byte, error)
	Put(ctx context.Context, account string, data []byte) error
	Delete(ctx context.Context, account string) error
}

type System interface {
	Backend
	EndStartup()
}

const (
	chunkSize = 1536 // Unpadded base64 of 1,536 bytes fits a 2,048-byte backend value.
	maxSize   = 4 << 20
	refSize   = 24
)

type Vault struct {
	backend Backend
	scope   string
}

// New scopes credential accounts to the canonical app data directory.
func New(backend Backend, profile string) *Vault {
	sum := sha256.Sum256([]byte(profile))
	return &Vault{backend: backend, scope: hex.EncodeToString(sum[:])}
}

func (v *Vault) Save(ctx context.Context, data []byte) (string, error) {
	return v.SaveStaged(ctx, data, nil)
}

// SaveStaged records the new reference before writing any backend items. A
// caller can retain that reference for cleanup until its metadata commit.
func (v *Vault) SaveStaged(ctx context.Context, data []byte, stage func(string) error) (string, error) {
	if v == nil || v.backend == nil {
		return "", ErrUnavailable
	}
	if len(data) > maxSize {
		return "", errPayloadLimit
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	var id [refSize]byte
	if _, err := rand.Read(id[:]); err != nil {
		return "", ErrUnavailable
	}
	ref := base64.RawURLEncoding.EncodeToString(id[:])
	if stage != nil {
		if err := stage(ref); err != nil {
			return "", err
		}
	}
	sum := sha256.Sum256(data)
	manifest := v.account(ref, "manifest")
	record := fmt.Appendf(nil, "%d:%x", len(data), sum)
	capacity, wide := v.backend.(interface{ CredentialValueLimit() int })
	inline := wide && len(record)+1+base64.RawStdEncoding.EncodedLen(len(data)) <= capacity.CredentialValueLimit()
	if inline {
		record = base64.RawStdEncoding.AppendEncode(append(record, ':'), data)
	}
	wroteManifest, committed := false, false
	attemptedSize := 0
	defer func() {
		if committed {
			return
		}
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if wroteManifest {
			_ = v.remove(cleanup, ref, attemptedSize, inline)
		} else {
			_ = v.backend.Delete(cleanup, manifest)
		}
	}()
	// Write the manifest first so cleanup can identify every possible
	// chunk even when the process stopped partway through a save.
	if err := v.backend.Put(ctx, manifest, record); err != nil {
		return "", writeError(ctx, err)
	}
	wroteManifest = true
	if !inline {
		for i, start := 0, 0; start < len(data); i, start = i+1, start+chunkSize {
			account := v.account(ref, strconv.Itoa(i))
			attemptedSize = min(start+chunkSize, len(data))
			encoded := base64.RawStdEncoding.EncodeToString(data[start:attemptedSize])
			if err := v.backend.Put(ctx, account, []byte(encoded)); err != nil {
				return "", writeError(ctx, err)
			}
		}
	}
	saved, err := v.Load(ctx, ref)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return "", ErrUnavailable
		}
		return "", err
	}
	if !bytes.Equal(saved, data) {
		return "", ErrUnavailable
	}
	committed = true
	return ref, nil
}

func (v *Vault) Load(ctx context.Context, ref string) ([]byte, error) {
	record, err := v.manifest(ctx, ref)
	if err != nil {
		return nil, err
	}
	if record.inline {
		data, err := base64.RawStdEncoding.DecodeString(record.encoded)
		if err != nil || len(data) != record.size || !record.matches(data) {
			return nil, ErrUnavailable
		}
		return data, nil
	}
	size := record.size
	data := make([]byte, 0, size)
	for i, length := 0, 0; length < size; i, length = i+1, length+chunkSize {
		account := v.account(ref, strconv.Itoa(i))
		raw, err := v.backend.Get(ctx, account)
		if err != nil {
			if errors.Is(err, ErrNotFound) {
				return nil, ErrUnavailable
			}
			return nil, sanitize(ctx, err)
		}
		want := min(chunkSize, size-length)
		if len(raw) != base64.RawStdEncoding.EncodedLen(want) {
			return nil, ErrUnavailable
		}
		data, err = base64.RawStdEncoding.AppendDecode(data, raw)
		if err != nil || len(data) != length+want {
			return nil, ErrUnavailable
		}
	}
	if !record.matches(data) {
		return nil, ErrUnavailable
	}
	return data, nil
}

// Remove leaves its manifest in place if a chunk cannot be removed so callers
// can retry deletion without losing the list of credential accounts.
func (v *Vault) Remove(ctx context.Context, ref string) error {
	record, err := v.manifest(ctx, ref)
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	return v.remove(ctx, ref, record.size, record.inline)
}

func (v *Vault) remove(ctx context.Context, ref string, size int, inline bool) error {
	for i, length := 0, 0; !inline && length < size; i, length = i+1, length+chunkSize {
		if err := v.backend.Delete(ctx, v.account(ref, strconv.Itoa(i))); err != nil && !errors.Is(err, ErrNotFound) {
			return sanitize(ctx, err)
		}
	}
	err := v.backend.Delete(ctx, v.account(ref, "manifest"))
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	return sanitize(ctx, err)
}

type manifestRecord struct {
	size     int
	checksum []byte
	inline   bool
	encoded  string
}

func (r manifestRecord) matches(data []byte) bool {
	sum := sha256.Sum256(data)
	return bytes.Equal(sum[:], r.checksum)
}

func (v *Vault) manifest(ctx context.Context, ref string) (record manifestRecord, err error) {
	if v == nil || v.backend == nil {
		return record, ErrUnavailable
	}
	if len(ref) != base64.RawURLEncoding.EncodedLen(refSize) {
		return record, ErrNotFound
	}
	if _, err := base64.RawURLEncoding.Strict().DecodeString(ref); err != nil {
		return record, ErrNotFound
	}
	if err := ctx.Err(); err != nil {
		return record, err
	}
	data, err := v.backend.Get(ctx, v.account(ref, "manifest"))
	if err != nil {
		return record, sanitize(ctx, err)
	}
	sizeRaw, rest, ok := strings.Cut(string(data), ":")
	size, err := strconv.Atoi(sizeRaw)
	checksum, encoded, inline := strings.Cut(rest, ":")
	if !ok || err != nil || size < 0 || size > maxSize || len(checksum) != sha256.Size*2 ||
		(inline && len(encoded) != base64.RawStdEncoding.EncodedLen(size)) {
		return record, ErrUnavailable
	}
	expected, err := hex.DecodeString(checksum)
	if err != nil {
		return record, ErrUnavailable
	}
	return manifestRecord{size: size, checksum: expected, inline: inline, encoded: encoded}, nil
}

func writeError(ctx context.Context, err error) error {
	if errors.Is(err, ErrNotFound) {
		return ErrUnavailable
	}
	return sanitize(ctx, err)
}

func (v *Vault) account(ref, scope string) string { return v.scope + "." + ref + "." + scope }

func sanitize(ctx context.Context, err error) error {
	switch {
	case err == nil:
		return nil
	case ctx.Err() != nil:
		return ctx.Err()
	case errors.Is(err, ErrNotFound):
		return ErrNotFound
	default:
		return ErrUnavailable
	}
}
