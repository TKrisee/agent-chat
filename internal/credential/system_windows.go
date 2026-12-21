package credential

import (
	"context"
	"runtime"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	credTypeGeneric         = 1
	credPersistLocalMachine = 2 // Persistent for this user on this machine.
)

type windowsCredential struct {
	flags, typ              uint32
	target, comment         *uint16
	lastWritten             windows.Filetime
	blobSize                uint32
	blob                    *byte
	persist, attributeCount uint32
	attributes              unsafe.Pointer
	targetAlias, username   *uint16
}

var (
	credDLL    = windows.NewLazySystemDLL("advapi32.dll")
	credRead   = credDLL.NewProc("CredReadW")
	credWrite  = credDLL.NewProc("CredWriteW")
	credDelete = credDLL.NewProc("CredDeleteW")
	credFree   = credDLL.NewProc("CredFree")
)

type windowsSystem struct{}

func NewSystem() System           { return windowsSystem{} }
func (windowsSystem) EndStartup() {}

func (windowsSystem) Get(ctx context.Context, account string) ([]byte, error) {
	if err := validSystemInput(ctx, account, nil); err != nil {
		return nil, err
	}
	target, _ := windows.UTF16PtrFromString(systemService + ":" + account)
	var cred *windowsCredential
	result, _, err := credRead.Call(uintptr(unsafe.Pointer(target)), credTypeGeneric, 0, uintptr(unsafe.Pointer(&cred)))
	runtime.KeepAlive(target)
	if result == 0 {
		return nil, windowsKeyringError(err)
	}
	if cred == nil {
		return nil, ErrUnavailable
	}
	defer credFree.Call(uintptr(unsafe.Pointer(cred)))
	if cred.blobSize > 2048 || cred.blobSize > 0 && cred.blob == nil {
		return nil, ErrUnavailable
	}
	return append([]byte{}, unsafe.Slice(cred.blob, cred.blobSize)...), nil
}

func (windowsSystem) Put(ctx context.Context, account string, data []byte) error {
	if err := validSystemInput(ctx, account, data); err != nil {
		return err
	}
	target, _ := windows.UTF16PtrFromString(systemService + ":" + account)
	cred := windowsCredential{
		typ: credTypeGeneric, target: target, persist: credPersistLocalMachine,
		blobSize: uint32(len(data)), blob: unsafe.SliceData(data),
	}
	result, _, err := credWrite.Call(uintptr(unsafe.Pointer(&cred)), 0)
	runtime.KeepAlive(&cred)
	if result == 0 {
		return windowsKeyringError(err)
	}
	return nil
}

func (windowsSystem) Delete(ctx context.Context, account string) error {
	if err := validSystemInput(ctx, account, nil); err != nil {
		return err
	}
	target, _ := windows.UTF16PtrFromString(systemService + ":" + account)
	result, _, err := credDelete.Call(uintptr(unsafe.Pointer(target)), credTypeGeneric, 0)
	runtime.KeepAlive(target)
	if result == 0 {
		return windowsKeyringError(err)
	}
	return nil
}

func windowsKeyringError(err error) error {
	if err == windows.ERROR_NOT_FOUND {
		return ErrNotFound
	}
	return ErrUnavailable
}
