package server

import (
	"errors"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
)

type folderEntry struct {
	Name string `json:"name"`
	Path string `json:"path"`
}

type folderListing struct {
	Path   string        `json:"path"`
	Parent string        `json:"parent,omitempty"`
	Home   string        `json:"home"`
	Dirs   []folderEntry `json:"dirs"`
}

func (*Server) folders(w http.ResponseWriter, r *http.Request) {
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil || len(query["path"]) > 1 {
		writeError(w, http.StatusBadRequest, "Invalid folder path")
		return
	}
	home, err := os.UserHomeDir()
	if err != nil || !filepath.IsAbs(home) {
		writeError(w, http.StatusServiceUnavailable, "Home folder is unavailable")
		return
	}
	home = filepath.Clean(home)
	selected := query.Get("path")
	switch {
	case selected == "", selected == "~":
		selected = home
	case strings.HasPrefix(selected, "~/"),
		filepath.Separator != '/' && strings.HasPrefix(selected, "~"+string(filepath.Separator)):
		selected = filepath.Join(home, selected[2:])
	}
	if !filepath.IsAbs(selected) || strings.ContainsRune(selected, 0) || len(selected) > 4096 {
		writeError(w, http.StatusBadRequest, "Enter an absolute folder path or a path beginning with ~")
		return
	}
	selected = filepath.Clean(selected)
	root, err := openVisibleFolder(selected)
	if err != nil {
		writeError(w, http.StatusNotFound, "Folder is inaccessible")
		return
	}
	defer root.Close()
	directory, err := root.Open(".")
	if err != nil {
		writeError(w, http.StatusNotFound, "Folder is inaccessible")
		return
	}
	defer directory.Close()
	entries, err := directory.ReadDir(-1)
	if err != nil {
		writeError(w, http.StatusNotFound, "Folder is inaccessible")
		return
	}
	result := folderListing{Path: selected, Home: home, Dirs: []folderEntry{}}
	if parent := filepath.Dir(selected); parent != selected {
		result.Parent = parent
	}
	for _, entry := range entries {
		if entry.IsDir() && entry.Type()&os.ModeSymlink == 0 && !strings.HasPrefix(entry.Name(), ".") {
			result.Dirs = append(result.Dirs, folderEntry{Name: entry.Name(), Path: filepath.Join(selected, entry.Name())})
		}
	}
	slices.SortFunc(result.Dirs, func(left, right folderEntry) int { return strings.Compare(left.Name, right.Name) })
	writeJSON(w, http.StatusOK, result)
}

// Inspect and open each component relative to an anchored directory handle.
// Never enumerate a directory reached through a symbolic link or replacement.
func openVisibleFolder(path string) (*os.Root, error) {
	volume := filepath.VolumeName(path)
	if runtime.GOOS == "windows" && (len(volume) != 2 || volume[1] != ':') {
		return nil, errors.New("folder must be on a local drive")
	}
	base := volume + string(filepath.Separator)
	root, err := os.OpenRoot(base)
	if err != nil {
		return nil, err
	}
	components := strings.TrimPrefix(path, base)
	if components == "" {
		return root, nil
	}
	for _, component := range strings.Split(components, string(filepath.Separator)) {
		if strings.HasPrefix(component, ".") {
			root.Close()
			return nil, fs.ErrNotExist
		}
		before, err := root.Lstat(component)
		if err != nil || !before.IsDir() || before.Mode()&os.ModeSymlink != 0 {
			root.Close()
			return nil, fs.ErrNotExist
		}
		child, err := root.OpenRoot(component)
		if err != nil {
			root.Close()
			return nil, err
		}
		actual, openedErr := child.Stat(".")
		after, listedErr := root.Lstat(component)
		root.Close()
		if openedErr != nil || listedErr != nil || !after.IsDir() || after.Mode()&os.ModeSymlink != 0 || !os.SameFile(before, actual) || !os.SameFile(after, actual) {
			child.Close()
			return nil, fs.ErrNotExist
		}
		root = child
	}
	return root, nil
}
