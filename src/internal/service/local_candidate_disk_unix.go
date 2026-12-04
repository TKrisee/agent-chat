//go:build darwin || linux

package service

import (
	"fmt"
	"syscall"
)

func requireCandidateExportSpace(path string, maximum int64) error {
	available, err := candidateSourceFreeSpace(path, maximum)
	if err != nil {
		return err
	}
	if available < maximum {
		return fmt.Errorf("%w: insufficient local storage for the selected hydrated source scope", errConflict)
	}
	return nil
}

func candidateSourceFreeSpace(path string, maximum int64) (int64, error) {
	var fs syscall.Statfs_t
	if err := syscall.Statfs(path, &fs); err != nil {
		return 0, fmt.Errorf("%w: cannot verify local free storage for the candidate source", errConflict)
	}
	// Keep space beyond the source-export ceiling for metadata and work.
	const reserve = 256 << 20
	blocks, blockSize := uint64(fs.Bavail), uint64(fs.Bsize)
	if blockSize == 0 || blocks < (reserve+blockSize-1)/blockSize {
		return 0, nil
	}
	if blocks >= (uint64(maximum)+reserve+blockSize-1)/blockSize {
		return maximum, nil
	}
	return int64(blocks*blockSize - reserve), nil
}
