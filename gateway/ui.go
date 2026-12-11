package gateway

import (
	"mime"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strconv"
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
	root, err := os.OpenRoot(absDir)
	if err != nil {
		return nil
	}
	info, err := root.Stat("index.html")
	if err != nil || info.IsDir() {
		_ = root.Close()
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
			serveUIFile(w, r, root, "index.html", "no-cache")
			return
		}

		rel := strings.TrimPrefix(cleanPath, "/")
		if st, statErr := root.Stat(rel); statErr == nil && !st.IsDir() {
			cacheControl := "no-cache"
			if strings.HasPrefix(cleanPath, "/assets/") {
				cacheControl = "public, max-age=31536000, immutable"
			}
			serveUIFile(w, r, root, rel, cacheControl)
			return
		}

		// Missing file with an explicit asset extension should return 404, not index.html.
		if strings.Contains(path.Base(cleanPath), ".") {
			writeNotFound(w)
			return
		}

		// SPA fallback for client-side routes.
		serveUIFile(w, r, root, "index.html", "no-cache")
	})
}

func serveUIFile(w http.ResponseWriter, r *http.Request, root *os.Root, rel, cacheControl string) {
	var (
		f        *os.File
		stat     os.FileInfo
		encoding string
	)

	if isPrecompressibleAsset(rel) {
		addVaryHeader(w.Header(), "Accept-Encoding")
		acceptsBr, acceptsGzip := acceptedEncodings(r)
		if acceptsBr {
			if candidate, st, ok := openRegularFile(root, rel+".br"); ok {
				f, stat, encoding = candidate, st, "br"
			}
		}
		if f == nil && acceptsGzip {
			if candidate, st, ok := openRegularFile(root, rel+".gz"); ok {
				f, stat, encoding = candidate, st, "gzip"
			}
		}
	}

	if f == nil {
		candidate, st, ok := openRegularFile(root, rel)
		if !ok {
			writeNotFound(w)
			return
		}
		f, stat = candidate, st
	}
	defer func() { _ = f.Close() }()

	if ct := contentTypeForAsset(rel); ct != "" {
		w.Header().Set("Content-Type", ct)
	}
	if encoding != "" {
		w.Header().Set("Content-Encoding", encoding)
		// http.ServeContent omits Content-Length whenever Content-Encoding is set
		// (assuming streaming middleware); set the pre-compressed file's exact size.
		w.Header().Set("Content-Length", strconv.FormatInt(stat.Size(), 10))
	}
	w.Header().Set("Cache-Control", cacheControl)

	http.ServeContent(w, r, path.Base(rel), stat.ModTime(), f)
}

func openRegularFile(root *os.Root, name string) (*os.File, os.FileInfo, bool) {
	f, err := root.Open(name)
	if err != nil {
		return nil, nil, false
	}
	st, err := f.Stat()
	if err != nil || st.IsDir() {
		_ = f.Close()
		return nil, nil, false
	}
	return f, st, true
}

func isPrecompressibleAsset(relPath string) bool {
	switch strings.ToLower(path.Ext(relPath)) {
	case ".js", ".css", ".html", ".svg":
		return true
	default:
		return false
	}
}

func contentTypeForAsset(relPath string) string {
	ext := strings.ToLower(path.Ext(relPath))
	switch ext {
	case ".js", ".mjs":
		return "text/javascript; charset=utf-8"
	case ".css":
		return "text/css; charset=utf-8"
	case ".html", ".htm":
		return "text/html; charset=utf-8"
	case ".svg":
		return "image/svg+xml"
	default:
		return mime.TypeByExtension(ext)
	}
}

func acceptedEncodings(r *http.Request) (br, gzip bool) {
	vals := r.Header.Values("Accept-Encoding")
	if len(vals) == 0 {
		return false, false
	}
	var brSeen, brRejected, gzipSeen, gzipRejected bool
	for _, raw := range vals {
		for part := range strings.SplitSeq(raw, ",") {
			coding, q, ok := parseEncodingToken(part)
			if !ok {
				continue
			}
			switch coding {
			case "br":
				brSeen = true
				if q <= 0 {
					brRejected = true
				}
			case "gzip":
				gzipSeen = true
				if q <= 0 {
					gzipRejected = true
				}
			}
		}
	}
	return brSeen && !brRejected, gzipSeen && !gzipRejected
}

func parseEncodingToken(token string) (string, float64, bool) {
	trimmed := strings.TrimSpace(token)
	if trimmed == "" {
		return "", 0, false
	}
	codingPart, params, hasParams := strings.Cut(trimmed, ";")
	coding := strings.ToLower(strings.TrimSpace(codingPart))
	if coding == "" {
		return "", 0, false
	}
	q := 1.0
	if hasParams {
		for param := range strings.SplitSeq(params, ";") {
			k, v, found := strings.Cut(strings.TrimSpace(param), "=")
			if !found || !strings.EqualFold(strings.TrimSpace(k), "q") {
				continue
			}
			parsed, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
			if err != nil || !(parsed >= 0 && parsed <= 1) {
				return "", 0, false
			}
			q = parsed
		}
	}
	return coding, q, true
}

func addVaryHeader(h http.Header, value string) {
	for _, existing := range h.Values("Vary") {
		for part := range strings.SplitSeq(existing, ",") {
			if strings.EqualFold(strings.TrimSpace(part), value) {
				return
			}
		}
	}
	h.Add("Vary", value)
}

func isReservedUIPath(cleanPath string, reserved []string) bool {
	for _, prefix := range reserved {
		if cleanPath == prefix || strings.HasPrefix(cleanPath, prefix+"/") {
			return true
		}
	}
	return false
}
