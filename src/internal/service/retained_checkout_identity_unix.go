//go:build darwin || linux

package service

import (
	"os"
	"syscall"
)

func isSingleLinkRetainedFile(info os.FileInfo) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && info.Mode().IsRegular() && stat.Nlink == 1
}
