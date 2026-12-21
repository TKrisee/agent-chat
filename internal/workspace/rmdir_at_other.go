//go:build !cgo || (!darwin && !linux)

package workspace

import "os"

func rmdirAt(_ *os.File, _ string) error { return ErrUnsafe }
