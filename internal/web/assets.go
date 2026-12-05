package web

import (
	"embed"
	"io/fs"
)

// dist holds the compiled React bundle. The directory is created by
// `npm run build` in web/ and copied here by the Docker build; the placeholder
// keeps `go build` working in a checkout that has never built the UI.
//
//go:embed all:dist
var dist embed.FS

// Assets returns the bundle rooted at its index.html, or nil when the UI has
// not been built (the server then serves the API only).
func Assets() fs.FS {
	sub, err := fs.Sub(dist, "dist")
	if err != nil {
		return nil
	}
	if _, err := fs.Stat(sub, "index.html"); err != nil {
		return nil
	}
	return sub
}
