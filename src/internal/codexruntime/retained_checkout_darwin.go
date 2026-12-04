package codexruntime

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

func canonicalRetainedIdentity(path string) (string, error) {
	canonical, err := filepath.EvalSymlinks(path)
	if err != nil || canonical != path || canonical == string(filepath.Separator) {
		return "", errors.New("retained checkout does not have a canonical path")
	}
	info, err := os.Lstat(canonical)
	if err != nil || !info.IsDir() {
		return "", errors.New("retained checkout is not a real directory")
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return "", errors.New("retained checkout identity is unavailable")
	}
	return fmt.Sprintf("%d:%d", stat.Dev, stat.Ino), nil
}
