//go:build !frontend

package web

import (
	"embed"
	"io/fs"
)

//go:embed placeholder/index.html
var contents embed.FS

func Assets() fs.FS {
	return embeddedAssets(contents, "placeholder")
}
