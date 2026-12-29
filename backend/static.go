package main

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
)

func (a *app) serveStatic(w http.ResponseWriter, r *http.Request) bool {
	if a.staticDir == "" || (r.Method != http.MethodGet && r.Method != http.MethodHead) ||
		strings.HasPrefix(r.URL.Path, "/api/") || r.URL.Path == "/api" || strings.HasPrefix(r.URL.Path, "/v1/") || r.URL.Path == "/v1" {
		return false
	}
	clean := strings.TrimPrefix(filepath.Clean("/"+r.URL.Path), string(filepath.Separator))
	path := filepath.Join(a.staticDir, clean)
	if info, err := os.Stat(path); err == nil && !info.IsDir() {
		http.FileServer(http.Dir(a.staticDir)).ServeHTTP(w, r)
		return true
	}
	if filepath.Ext(r.URL.Path) == "" {
		http.ServeFile(w, r, filepath.Join(a.staticDir, "index.html"))
		return true
	}
	http.NotFound(w, r)
	return true
}
