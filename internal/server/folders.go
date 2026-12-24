package server

import (
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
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
	if r.Header.Get("Origin") == "" && r.Header.Get("Sec-Fetch-Site") != "same-origin" {
		writeError(w, http.StatusForbidden, "Request origin is not allowed")
		return
	}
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
	entries, err := os.ReadDir(selected)
	if err != nil || !visibleFolder(selected) {
		writeError(w, http.StatusNotFound, "Folder is inaccessible")
		return
	}
	result := folderListing{Path: selected, Home: home, Dirs: []folderEntry{}}
	if parent := filepath.Dir(selected); parent != selected {
		result.Parent = parent
	}
	for _, entry := range entries {
		if entry.IsDir() && !strings.HasPrefix(entry.Name(), ".") {
			result.Dirs = append(result.Dirs, folderEntry{Name: entry.Name(), Path: filepath.Join(selected, entry.Name())})
		}
	}
	writeJSON(w, http.StatusOK, result)
}

// visibleFolder reports whether the picker may list path: a local folder
// reached through no hidden folder and no symbolic link.
func visibleFolder(path string) bool {
	volume := filepath.VolumeName(path)
	if runtime.GOOS == "windows" && (len(volume) != 2 || volume[1] != ':') {
		return false
	}
	for _, component := range strings.Split(path[len(volume):], string(filepath.Separator)) {
		if strings.HasPrefix(component, ".") {
			return false
		}
	}
	real, err := filepath.EvalSymlinks(path)
	return err == nil && real == path
}
