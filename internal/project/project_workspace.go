package project

import (
	"fmt"
	"strings"

	"github.com/TKrisee/slop-machine/internal/store"
)

func validateWarmFolders(folders []store.WarmFolder) error {
	for i, folder := range folders {
		if !store.RepoPath(folder.Path) {
			return fmt.Errorf("workspace folder %d must be a relative path outside Git's own files", i+1)
		}
		for _, previous := range folders[:i] {
			a, b := strings.ToLower(folder.Path), strings.ToLower(previous.Path)
			if a == b || strings.HasPrefix(a, b+"/") || strings.HasPrefix(b, a+"/") {
				return fmt.Errorf("workspace folders cannot overlap")
			}
		}
	}
	return nil
}
