//go:build darwin && cgo

package credential

/*
#cgo CFLAGS: -Wno-deprecated-declarations
#cgo LDFLAGS: -framework Security -framework CoreFoundation
#include <Security/Security.h>
#include <stdlib.h>
static OSStatus agentChatKeychain(int operation, const char *service, UInt32 serviceLen,
	const char *account, UInt32 accountLen, const void *input, UInt32 inputLen,
	void **output, UInt32 *outputLen) {
	SecKeychainItemRef item = NULL;
	OSStatus status;
	if (operation == 0) {
		status = SecKeychainFindGenericPassword(NULL, serviceLen, service, accountLen, account,
			outputLen, output, NULL);
	} else if (operation == 2) {
		status = SecKeychainAddGenericPassword(NULL, serviceLen, service, accountLen, account,
			inputLen, input, NULL);
	} else {
		status = SecKeychainFindGenericPassword(NULL, serviceLen, service, accountLen, account,
			NULL, NULL, &item);
		if (status == errSecSuccess) {
			status = SecKeychainItemModifyAttributesAndData(item, NULL, inputLen, input);
		}
	}
	if (item) CFRelease(item);
	return status;
}
*/
import "C"

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"maps"
	"strings"
	"sync"
	"unsafe"
)

const (
	macRead = iota
	macUpdate
	macCreate

	// Include staged replacement data while old references remain valid.
	macProfileMaxBytes = 32 << 20
	// A complete 4 MiB Vault record plus its encoded framing fits.
	macValueMaxBytes = 6 << 20
)

var systemKeychainMu sync.Mutex

type macSystem struct {
	profiles map[string]macProfile
	native   func(operation int, profile string, data []byte) ([]byte, error)
}

type macProfile struct {
	entries   map[string]string
	digest    [sha256.Size]byte
	uncertain bool
}

func NewSystem() System { return newMacSystem(nativeMacKeychain) }

func newMacSystem(native func(int, string, []byte) ([]byte, error)) *macSystem {
	return &macSystem{profiles: make(map[string]macProfile), native: native}
}

func (*macSystem) CredentialValueLimit() int { return macValueMaxBytes }

func (s *macSystem) Get(ctx context.Context, account string) ([]byte, error) {
	return s.call(ctx, 0, account, nil)
}

func (s *macSystem) Put(ctx context.Context, account string, data []byte) error {
	_, err := s.call(ctx, 1, account, data)
	return err
}

func (s *macSystem) Delete(ctx context.Context, account string) error {
	_, err := s.call(ctx, 2, account, nil)
	return err
}

func (s *macSystem) call(ctx context.Context, operation int, account string, data []byte) ([]byte, error) {
	systemKeychainMu.Lock()
	defer systemKeychainMu.Unlock()
	if err := validSystemInputLimit(ctx, account, data, macValueMaxBytes); err != nil {
		return nil, err
	}
	scope, key, ok := strings.Cut(account, ".")
	if !ok || key == "" || len(scope) != 64 || strings.ToLower(scope) != scope {
		return nil, ErrUnavailable
	}
	if _, err := hex.DecodeString(scope); err != nil {
		return nil, ErrUnavailable
	}
	profile := "profile:" + scope
	current, cached := s.profiles[profile]
	writeOperation := macUpdate
	if !cached {
		blob, err := s.native(macRead, profile, nil)
		switch {
		case err == nil:
			if len(blob) > macProfileMaxBytes || json.Unmarshal(blob, &current.entries) != nil || current.entries == nil {
				return nil, ErrUnavailable
			}
			current.digest = sha256.Sum256(blob)
			s.profiles[profile] = current
		case errors.Is(err, ErrNotFound):
			if operation != 1 {
				return nil, ErrNotFound
			}
			writeOperation = macCreate
			current.entries = make(map[string]string)
		default:
			return nil, err
		}
	}
	saved, exists := current.entries[key]
	if !exists && operation != 1 && current.uncertain {
		// An unverified write may have created this key on disk. A cached miss
		// cannot settle durable cleanup until the native state is known.
		latest, err := s.native(macRead, profile, nil)
		if err != nil || sha256.Sum256(latest) != current.digest {
			return nil, ErrUnavailable
		}
		current.uncertain = false
		s.profiles[profile] = current
	}
	if operation == 0 {
		if !exists {
			return nil, ErrNotFound
		}
		result := []byte(saved)
		if err := validSystemInputLimit(ctx, account, result, macValueMaxBytes); err != nil {
			return nil, err
		}
		return result, nil
	}
	if operation == 2 && !exists {
		return nil, ErrNotFound
	}
	entries := maps.Clone(current.entries)
	if operation == 1 {
		entries[key] = string(data)
	} else {
		delete(entries, key)
	}
	next, err := json.Marshal(entries)
	if err != nil || len(next) > macProfileMaxBytes {
		return nil, ErrUnavailable
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// The initial native read is sufficient for an uncached profile. Before
	// changing a cached profile, verify it hasn't changed in the Keychain.
	if cached {
		latest, err := s.native(macRead, profile, nil)
		if err != nil || sha256.Sum256(latest) != current.digest {
			return nil, ErrUnavailable
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// A native write can change the Keychain even if it or the subsequent
	// readback reports an error. Preserve known values, but distrust misses.
	if writeOperation == macUpdate {
		current.uncertain = true
		s.profiles[profile] = current
	}
	if _, err := s.native(writeOperation, profile, next); err != nil {
		return nil, ErrUnavailable
	}
	// Always verify the exact saved value from the Keychain.
	observed, err := s.native(macRead, profile, nil)
	if err != nil || !bytes.Equal(observed, next) {
		return nil, ErrUnavailable
	}
	s.profiles[profile] = macProfile{entries: entries, digest: sha256.Sum256(observed)}
	return nil, nil
}

func nativeMacKeychain(operation int, account string, data []byte) ([]byte, error) {
	service := C.CString(systemService)
	defer C.free(unsafe.Pointer(service))
	name := C.CString(account)
	defer C.free(unsafe.Pointer(name))
	var output unsafe.Pointer
	var size C.UInt32
	status := C.agentChatKeychain(C.int(operation),
		service, C.UInt32(len(systemService)), name, C.UInt32(len(account)),
		unsafe.Pointer(unsafe.SliceData(data)), C.UInt32(len(data)), &output, &size)
	if output != nil {
		defer C.SecKeychainItemFreeContent(nil, output)
	}
	switch status {
	case C.errSecSuccess:
		if operation == macRead {
			if size > macProfileMaxBytes {
				return nil, ErrUnavailable
			}
			return C.GoBytes(output, C.int(size)), nil
		}
		return nil, nil
	case C.errSecItemNotFound:
		return nil, ErrNotFound
	default:
		return nil, ErrUnavailable
	}
}
