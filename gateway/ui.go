package gateway

import (
	"io"
	"io/fs"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
)

// reservedUIPrefixes lists API, control-plane, and operational path prefixes
// that the optional static UI handler must never intercept with index.html.
var reservedUIPrefixes = []string{
	"/v1",
	"/api",
	"/v1beta",
	"/admin",
	"/auth",
	"/nexthub",
	"/health",
	"/healthz",
	"/readyz",
	"/metrics",
	"/mcp",
	"/rerank",
	"/model",
	"/key",
	"/spend",
	"/utils",
	"/chat",
	"/completions",
	"/embeddings",
	"/models",
	"/responses",
	"/tenants",
	"/cache",
}

// newUIHandler returns an http.Handler serving a built single-page web UI from
// uiDir (which must contain index.html). Returns nil when uiDir is empty or
// does not contain a readable index.html so callers fall back cleanly to 404.
func newUIHandler(uiDir string, extraReserved []string) http.Handler {
	dir := strings.TrimSpace(uiDir)
	if dir == "" {
		return nil
	}
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return nil
	}
	fsys := os.DirFS(absDir)
	info, err := fs.Stat(fsys, "index.html")
	if err != nil || info.IsDir() {
		return nil
	}

	reserved := make([]string, 0, len(reservedUIPrefixes)+len(extraReserved))
	reserved = append(reserved, reservedUIPrefixes...)
	for _, p := range extraReserved {
		cleaned := "/" + strings.Trim(strings.TrimSpace(p), "/")
		if cleaned != "/" {
			reserved = append(reserved, cleaned)
		}
	}

	fileServer := http.FileServer(http.FS(fsys))

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			writeNotFound(w)
			return
		}

		cleanPath := path.Clean("/" + r.URL.Path)
		if isReservedUIPath(cleanPath, reserved) {
			writeNotFound(w)
			return
		}

		if cleanPath == "/" || cleanPath == "/index.html" {
			serveUIIndex(w, r, fsys)
			return
		}

		rel := strings.TrimPrefix(cleanPath, "/")
		if st, statErr := fs.Stat(fsys, rel); statErr == nil && !st.IsDir() {
			if strings.HasPrefix(cleanPath, "/assets/") {
				w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
			} else {
				w.Header().Set("Cache-Control", "no-cache")
			}
			fileServer.ServeHTTP(w, r)
			return
		}

		// Missing file with an explicit asset extension should return 404, not index.html.
		if strings.Contains(path.Base(cleanPath), ".") {
			writeNotFound(w)
			return
		}

		// SPA fallback for client-side routes.
		serveUIIndex(w, r, fsys)
	})
}

func serveUIIndex(w http.ResponseWriter, r *http.Request, fsys fs.FS) {
	f, err := fsys.Open("index.html")
	if err != nil {
		writeNotFound(w)
		return
	}
	defer func() { _ = f.Close() }()

	stat, err := f.Stat()
	if err != nil || stat.IsDir() {
		writeNotFound(w)
		return
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")

	if rs, ok := f.(io.ReadSeeker); ok {
		http.ServeContent(w, r, "index.html", stat.ModTime(), rs)
		return
	}
	data, err := io.ReadAll(f)
	if err != nil {
		writeNotFound(w)
		return
	}
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(data)
	}
}

func isReservedUIPath(cleanPath string, reserved []string) bool {
	for _, prefix := range reserved {
		if cleanPath == prefix || strings.HasPrefix(cleanPath, prefix+"/") {
			return true
		}
	}
	return false
}
