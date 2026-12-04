//go:build !darwin && !linux

package service

import "fmt"

func requireCandidateExportSpace(_ string, _ int64) error {
	return fmt.Errorf("%w: hydrated source exports are unavailable on this host", errConflict)
}

func candidateSourceFreeSpace(_ string, _ int64) (int64, error) {
	return 0, fmt.Errorf("%w: standing source exports are unavailable on this host", errConflict)
}
