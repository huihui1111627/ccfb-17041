// Package web serves the embedded single-page dashboard and scenario JSON data.
package web

import (
	"embed"
	"net/http"
	"os"
	"path/filepath"
	"strings"
)

//go:embed static/index.html
var staticFS embed.FS

// Handler wires static assets and the /data/<file> JSON endpoint. Data is read
// from the runtime outputs directory so regenerated runs are picked up on refresh.
func Handler(dataDir string) http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("GET /", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		b, err := staticFS.ReadFile("static/index.html")
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write(b)
	})

	mux.HandleFunc("GET /data/", func(w http.ResponseWriter, r *http.Request) {
		name := strings.TrimPrefix(r.URL.Path, "/data/")
		// Basic traversal guard.
		if name == "" || strings.Contains(name, "..") || strings.ContainsAny(name, `/\`) {
			http.Error(w, "bad name", http.StatusBadRequest)
			return
		}
		b, err := os.ReadFile(filepath.Join(dataDir, name))
		if err != nil {
			http.Error(w, "not found; run the simulation first", http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_, _ = w.Write(b)
	})
	return mux
}
