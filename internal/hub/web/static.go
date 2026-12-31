package web

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"io/fs"
	"net/http"
	"path"
	"strings"
	"time"
)

// staticFile is a file that a browser may keep. Its version names the content,
// so that an address with it never has to be asked for again.
type staticFile struct {
	content       []byte
	kind, version string
}

var staticFiles = readStatic()

// The system's table of types may be missing, as it is in a small container.
var staticKinds = map[string]string{".css": "text/css; charset=utf-8", ".js": "text/javascript; charset=utf-8", ".woff2": "font/woff2", ".txt": "text/plain; charset=utf-8", ".svg": "image/svg+xml"}

func readStatic() map[string]staticFile {
	out := map[string]staticFile{}
	err := fs.WalkDir(files, "static", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := files.ReadFile(p)
		if err != nil {
			return err
		}
		kind := staticKinds[path.Ext(p)]
		if kind == "" {
			panic("no content type for " + p)
		}
		sum := sha256.Sum256(b)
		out[strings.TrimPrefix(p, "static/")] = staticFile{b, kind, hex.EncodeToString(sum[:8])}
		return nil
	})
	if err != nil {
		panic(err)
	}
	return out
}

// asset is the address of a static file with its version.
func asset(name string) string {
	f, ok := staticFiles[name]
	if !ok {
		panic("no static file " + name)
	}
	return "/static/" + name + "?v=" + f.version
}

func (h *Handler) static(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("file")
	f, ok := staticFiles[name]
	if !ok {
		h.notFound(w, r)
		return
	}
	cache := "no-cache" // ask each time, with the tag
	switch {
	case r.URL.Query().Get("v") == f.version:
		cache = "public, max-age=31536000, immutable"
	case strings.HasPrefix(name, "fonts/"): // named by the style sheet, without a version
		cache = "public, max-age=604800"
	}
	w.Header().Set("Cache-Control", cache)
	w.Header().Set("Content-Type", f.kind)
	w.Header().Set("ETag", `"`+f.version+`"`)
	http.ServeContent(w, r, name, time.Time{}, bytes.NewReader(f.content))
}
