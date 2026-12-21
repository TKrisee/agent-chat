package web

import (
	"embed"
	"io/fs"
)

func embeddedAssets(files embed.FS, directory string) fs.FS {
	assets, err := fs.Sub(files, directory)
	if err != nil {
		panic(err)
	}
	return assets
}
