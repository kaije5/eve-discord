// Package webassets serves the built web shell under /app/. It loads the directory once at
// start, so a request never touches the file system and a path cannot reach outside the loaded
// set. Behavior follows apps/companion/src/web_assets.rs: unknown extensionless paths are
// client-side routes that get the shell; unknown files are real 404s; every response carries the
// browser hardening headers.
package webassets

import (
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
)

const (
	maxTotalBytes = 8 << 20
	maxFiles      = 500
	csp           = "default-src 'none'; script-src 'self'; style-src 'self'; img-src 'self' data:; font-src 'self'; " +
		"connect-src 'self'; base-uri 'none'; form-action 'self'; frame-ancestors 'none'"
)

var (
	ErrUnreadable = errors.New("web assets cannot be read")
	ErrNoShell    = errors.New("web assets have no index.html; build apps/web first")
	ErrTooLarge   = errors.New("web assets exceed the size or file count limit")
)

type asset struct {
	body         []byte
	contentType  string
	cacheControl string
}

// Site is the loaded, immutable set of files.
type Site struct{ files map[string]asset }

// Load reads every regular file under dir. Symlinks and special files are skipped, so a link
// cannot expose anything outside the directory.
func Load(dir string) (*Site, error) {
	files := map[string]asset{}
	var total int64
	root := filepath.Clean(dir)
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return fmt.Errorf("%w: %s", ErrUnreadable, root)
		}
		if !d.Type().IsRegular() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return fmt.Errorf("%w: %s", ErrUnreadable, root)
		}
		total += info.Size()
		if total > maxTotalBytes || len(files) >= maxFiles {
			return fmt.Errorf("%w: %s", ErrTooLarge, root)
		}
		body, err := os.ReadFile(p)
		if err != nil {
			return fmt.Errorf("%w: %s", ErrUnreadable, root)
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return fmt.Errorf("%w: %s", ErrUnreadable, root)
		}
		rel = filepath.ToSlash(rel)
		cc := "no-cache"
		if strings.HasPrefix(rel, "assets/") {
			// Bundler file names carry a content hash, so they never change.
			cc = "public, max-age=31536000, immutable"
		}
		files[rel] = asset{body: body, contentType: contentType(rel), cacheControl: cc}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if _, ok := files["index.html"]; !ok {
		return nil, fmt.Errorf("%w: %s", ErrNoShell, root)
	}
	return &Site{files: files}, nil
}

func contentType(name string) string {
	switch strings.ToLower(strings.TrimPrefix(path.Ext(name), ".")) {
	case "html":
		return "text/html; charset=utf-8"
	case "js", "mjs":
		return "text/javascript; charset=utf-8"
	case "css":
		return "text/css; charset=utf-8"
	case "json", "webmanifest":
		return "application/json"
	case "svg":
		return "image/svg+xml"
	case "png":
		return "image/png"
	case "ico":
		return "image/x-icon"
	case "woff2":
		return "font/woff2"
	case "txt":
		return "text/plain; charset=utf-8"
	}
	return "application/octet-stream"
}

// Handler serves GET and HEAD under /app, /app/ and /app/{path...}. Mount it on a mux; it answers
// 404 for anything else so it is safe as a catch-all of its own prefix only.
func (s *Site) Handler() http.Handler {
	mux := http.NewServeMux()
	serve := http.HandlerFunc(s.serve)
	mux.Handle("GET /app", serve)
	mux.Handle("GET /app/{path...}", serve)
	return hardened(mux)
}

func (s *Site) lookup(rel string) (asset, bool) {
	if rel == "" {
		a, ok := s.files["index.html"]
		return a, ok
	}
	if a, ok := s.files[rel]; ok {
		return a, true
	}
	// A path that names a file (or the hashed-asset folder) but is not loaded is a real miss;
	// only extensionless paths are client-side routes.
	last := rel[strings.LastIndex(rel, "/")+1:]
	if strings.HasPrefix(rel, "assets/") || strings.Contains(last, ".") {
		return asset{}, false
	}
	a, ok := s.files["index.html"]
	return a, ok
}

func (s *Site) serve(w http.ResponseWriter, r *http.Request) {
	rel := strings.TrimLeft(strings.TrimPrefix(r.URL.Path, "/app"), "/")
	a, ok := s.lookup(rel)
	if !ok {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte("not found"))
		return
	}
	h := w.Header()
	h.Set("Content-Type", a.contentType)
	h.Set("Cache-Control", a.cacheControl)
	if strings.HasPrefix(a.contentType, "text/html") {
		h.Set("Content-Security-Policy", csp)
	}
	h.Set("Content-Length", strconv.Itoa(len(a.body)))
	if r.Method == http.MethodHead {
		return
	}
	_, _ = w.Write(a.body)
}

// hardened adds the browser hardening headers to every response, including the mux's own 404 and
// 405 answers, before the inner handler runs.
func hardened(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("X-Frame-Options", "DENY")
		next.ServeHTTP(w, r)
	})
}
