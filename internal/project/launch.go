package project

import (
	"errors"
	"os"
	"path/filepath"

	"github.com/TKrisee/slop-machine/internal/store"
)

// validateLaunchReview checks the Lead's launch: its shape, and that the file
// to open is in the checked tree.
func validateLaunchReview(tree string, review *review) error {
	if review == nil || review.Launch == nil {
		return nil
	}
	if review.Verdict != "accept" {
		return errors.New("a review can describe a launch only for an accepted checked candidate")
	}
	spec := review.Launch
	if err := store.ValidateLaunch(*spec); err != nil {
		return err
	}
	if spec.Kind == "run" {
		return nil
	}
	if _, err := os.Stat(filepath.Join(tree, filepath.FromSlash(spec.Path))); err != nil {
		return errors.New("launch.open must name a file in the checked candidate")
	}
	return nil
}
