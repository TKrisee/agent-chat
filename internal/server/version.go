package server

import (
	"runtime/debug"

	"github.com/TKrisee/slop-machine/internal/update"
)

// Version is the release tag, set at build time with
// -ldflags "-X github.com/TKrisee/slop-machine/internal/server.Version=v1.2.0".
var Version string

// AppVersion reports the running build: its release tag, or "development build"
// when no stable tag was stamped, and the Git commit Go recorded, marked when the tree had
// uncommitted changes.
func AppVersion() (version, commit string) {
	version = Version
	if !update.Stable(version) {
		version = "development build"
	}
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return version, ""
	}
	modified := false
	for _, setting := range info.Settings {
		switch setting.Key {
		case "vcs.revision":
			commit = setting.Value
		case "vcs.modified":
			modified = setting.Value == "true"
		}
	}
	if len(commit) > 12 {
		commit = commit[:12]
	}
	if commit != "" && modified {
		commit += " (modified)"
	}
	return version, commit
}
