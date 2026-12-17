package web

import (
	"io/fs"
	"net/http"
	"strings"
)

var staticFS = Static()

func ServeStatic(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, http.StatusText(http.StatusMethodNotAllowed), http.StatusMethodNotAllowed)
		return
	}
	name := strings.TrimPrefix(r.URL.Path, "/static/")
	if !fs.ValidPath(name) {
		http.NotFound(w, r)
		return
	}
	info, err := fs.Stat(staticFS, name)
	if err != nil || !info.Mode().IsRegular() {
		http.NotFound(w, r)
		return
	}
	if r.Header.Get("Range") == "" && r.URL.RawQuery == "" && !r.URL.ForceQuery {
		w.Header().Set("Cache-Control", "public, max-age=60, s-maxage=300")
	}
	http.ServeFileFS(w, r, staticFS, name)
}
