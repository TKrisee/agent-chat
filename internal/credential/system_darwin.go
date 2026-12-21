//go:build darwin && cgo

package credential

/*
#cgo CFLAGS: -Wno-deprecated-declarations
#cgo LDFLAGS: -framework Security -framework CoreFoundation
#include <Security/Security.h>
#include <stdlib.h>
#include <stdbool.h>

// SecKeychain interaction policy is process-wide. Caller serializes these
// operations and restores the original policy before leaving the call.
static OSStatus agentChatKeychain(int operation, Boolean startup, const char *service, UInt32 serviceLen,
	const char *account, UInt32 accountLen, const void *input, UInt32 inputLen,
	void **output, UInt32 *outputLen) {
	Boolean previous = false;
	if (!startup) {
		OSStatus status = SecKeychainGetUserInteractionAllowed(&previous);
		if (status != errSecSuccess) return status;
		status = SecKeychainSetUserInteractionAllowed(false);
		if (status != errSecSuccess) return status;
	}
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
	if (!startup) {
		OSStatus restore = SecKeychainSetUserInteractionAllowed(previous);
		if (status == errSecSuccess && restore != errSecSuccess) status = restore;
	}
	return status;
}
*/
import "C"

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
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
	background bool
	attempted  map[string]bool
	native     func(operation int, profile string, data []byte, interactive bool) ([]byte, error)
}

func NewSystem() System {
	return &macSystem{attempted: make(map[string]bool), native: nativeMacKeychain}
}

func (*macSystem) CredentialValueLimit() int { return macValueMaxBytes }

func (s *macSystem) EndStartup() {
	systemKeychainMu.Lock()
	defer systemKeychainMu.Unlock()
	s.background = true
}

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
	interactive := !s.background && !s.attempted[profile]
	s.attempted[profile] = true
	blob, err := s.native(macRead, profile, nil, interactive)
	writeOperation := macUpdate
	entries := make(map[string]string)
	switch {
	case err == nil:
		if len(blob) > macProfileMaxBytes || json.Unmarshal(blob, &entries) != nil || entries == nil {
			return nil, ErrUnavailable
		}
	case errors.Is(err, ErrNotFound):
		if operation != 1 {
			return nil, ErrNotFound
		}
		writeOperation = macCreate
	default:
		return nil, err
	}
	saved, exists := entries[key]
	switch operation {
	case 0:
		if !exists {
			return nil, ErrNotFound
		}
		result := []byte(saved)
		if err := validSystemInputLimit(ctx, account, result, macValueMaxBytes); err != nil {
			return nil, err
		}
		return result, nil
	case 1:
		entries[key] = string(data)
	case 2:
		if !exists {
			return nil, ErrNotFound
		}
		delete(entries, key)
	}
	next, err := json.Marshal(entries)
	if err != nil || len(next) > macProfileMaxBytes {
		return nil, ErrUnavailable
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if _, err := s.native(writeOperation, profile, next, false); err != nil {
		return nil, ErrUnavailable
	}
	// Always verify the exact saved value natively, with interaction disabled.
	observed, err := s.native(macRead, profile, nil, false)
	if err != nil || !bytes.Equal(observed, next) {
		return nil, ErrUnavailable
	}
	return nil, nil
}

func nativeMacKeychain(operation int, account string, data []byte, interactive bool) ([]byte, error) {
	service := C.CString(systemService)
	defer C.free(unsafe.Pointer(service))
	name := C.CString(account)
	defer C.free(unsafe.Pointer(name))
	var output unsafe.Pointer
	var size C.UInt32
	var startup C.Boolean
	if interactive {
		startup = 1
	}
	status := C.agentChatKeychain(C.int(operation), startup,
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
