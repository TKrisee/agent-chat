//go:build !darwin && !linux

package service

import "fmt"

func requireCandidateExportSpace(_ string, _ int64) error {
	return fmt.Errorf("%w: hydrated source exports are unavailable on this host", errConflict)
}
