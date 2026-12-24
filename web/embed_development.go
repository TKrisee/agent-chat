//go:build !frontend

package web

import (
	"embed"
	"io/fs"
)

//go:embed placeholder/index.html
var contents embed.FS

func Assets() fs.FS {
	// fs.Sub fails only for an invalid path, and this one is constant.
	assets, _ := fs.Sub(contents, "placeholder")
	return assets
}
