//go:build frontend

package web

import (
	"embed"
	"io/fs"
)

//go:embed all:dist
var contents embed.FS

func Assets() fs.FS {
	return embeddedAssets(contents, "dist")
}
