package platform

import "path/filepath"

// Inside reports whether path is root or lies under it.
func Inside(root, path string) bool {
	rel, err := filepath.Rel(root, path)
	return err == nil && filepath.IsLocal(rel)
}
