//go:build cgo && (darwin || linux)

package workspace

/*
#include <fcntl.h>
#include <stdlib.h>
#include <unistd.h>
*/
import "C"

import (
	"os"
	"unsafe"
)

func rmdirAt(parent *os.File, name string) error {
	path := C.CString(name)
	defer C.free(unsafe.Pointer(path))
	result, err := C.unlinkat(C.int(parent.Fd()), path, C.AT_REMOVEDIR)
	if result == 0 {
		return nil
	}
	return err
}
