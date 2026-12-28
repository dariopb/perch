// Package webui provides the embedded, framework-free browser interface.
// It does not register HTTP routes, authenticate requests, or own a service.
package webui

import (
	"embed"
	"fmt"
	"html/template"
	"io"
	"io/fs"
	"net/url"
	"strings"
)

//go:embed static templates LICENSE NOTICE
var embedded embed.FS

var shell = template.Must(template.ParseFS(embedded, "templates/shell.html"))

// Assets returns an immutable embedded filesystem rooted at the assets directory.
// Mount it at <basePath>/assets/; paths inside it are css/app.css and js/app.js.
func Assets() fs.FS {
	assets, err := fs.Sub(embedded, "static")
	if err != nil {
		panic(err)
	}
	return assetFS{assets}
}

type assetFS struct{ fs.FS }

func (a assetFS) Open(name string) (fs.File, error) {
	if name == "LICENSE" || name == "NOTICE" {
		return embedded.Open(name)
	}
	return a.FS.Open(name)
}

// Shell renders the document with same-origin URLs under basePath. Empty and /
// mean the origin root. Non-root paths may have a trailing slash. Invalid paths
// return an error before writing. The caller supplies Content-Type, no-store,
// CSP, and other HTTP security headers (see README.md).
func Shell(w io.Writer, basePath string) error {
	base, err := normalizeBase(basePath)
	if err != nil {
		return err
	}
	return shell.ExecuteTemplate(w, "shell.html", struct{ Base string }{base})
}

func normalizeBase(base string) (string, error) {
	if base == "" || base == "/" {
		return "/", nil
	}
	if !strings.HasPrefix(base, "/") || strings.HasPrefix(base, "//") || strings.ContainsAny(base, "\\?#\r\n\x00") {
		return "", fmt.Errorf("webui: base path must be an absolute URL path")
	}
	base = strings.TrimSuffix(base, "/")
	for _, part := range strings.Split(base[1:], "/") {
		decoded, err := url.PathUnescape(part)
		if err != nil || decoded == "" || decoded == "." || decoded == ".." || strings.ContainsAny(decoded, "/\\?#\x00\r\n") {
			return "", fmt.Errorf("webui: invalid base path segment")
		}
	}
	return base + "/", nil
}
