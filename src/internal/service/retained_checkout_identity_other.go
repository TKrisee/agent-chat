//go:build !darwin && !linux

package service

import "os"

func isSingleLinkRetainedFile(os.FileInfo) bool { return false }
