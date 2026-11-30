package main

import (
	"encoding/base64"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

// Files a project uses as its icon, in the order they win.
var projectIconFiles = []string{
	"favicon.svg", "favicon.ico", "favicon.png",
	"public/favicon.svg", "public/favicon.ico", "public/favicon.png",
	"app/favicon.ico", "app/icon.svg", "app/icon.png",
	"src/favicon.svg", "src/favicon.ico", "src/app/favicon.ico", "src/app/icon.svg", "src/app/icon.png",
	"assets/icon.svg", "assets/icon.png", "assets/logo.svg", "assets/logo.png",
	"static/favicon.ico", "static/favicon.png", "web/public/favicon.svg", "web/public/favicon.ico",
	".idea/icon.svg",
}

var projectIconPages = []string{"index.html", "public/index.html", "web/index.html", "src/index.html", "app/root.tsx", "src/routes/__root.tsx"}

var reIconLink = regexp.MustCompile(`(?is)<link[^>]+rel=["'](?:shortcut )?icon["'][^>]*>`)
var reHref = regexp.MustCompile(`(?is)href=["']([^"'?#]+)`)
var reDataHref = regexp.MustCompile(`(?is)href=(?:"(data:[^"]+)"|'(data:[^']+)')`)

const projectIconMax = 256 << 10

type iconHit struct {
	path string
	at   time.Time
}

var projectIconCache = struct {
	sync.Mutex
	m map[string]iconHit
}{m: map[string]iconHit{}}

// projectRoot climbs from cwd to the git root, staying inside folders the daemon knows.
func projectRoot(cwd string) string {
	d := filepath.Clean(cwd)
	for i := 0; i < 6; i++ {
		if _, err := os.Stat(filepath.Join(d, ".git")); err == nil {
			return d
		}
		p := filepath.Dir(d)
		if p == d || !knownCwd(p) {
			break
		}
		d = p
	}
	return filepath.Clean(cwd)
}

// inside reports whether p stays inside root after symlinks resolve.
func inside(root, p string) bool {
	r, p := resolveDir(root), resolveDir(p)
	return strings.HasPrefix(p, strings.TrimSuffix(r, "/")+"/")
}

func iconFileOK(root, p string) bool {
	st, err := os.Stat(p)
	return err == nil && st.Mode().IsRegular() && st.Size() > 0 && st.Size() <= projectIconMax && inside(root, p)
}

// findProjectIcon returns the icon file of the project at root, or "".
func findProjectIcon(root string) string {
	for _, f := range projectIconFiles {
		if p := filepath.Join(root, f); iconFileOK(root, p) {
			return p
		}
	}
	for _, f := range projectIconPages {
		b, err := readHead(filepath.Join(root, f), 128<<10)
		if err != nil {
			continue
		}
		for _, tag := range reIconLink.FindAll(b, 4) {
			if d := reDataHref.FindSubmatch(tag); d != nil {
				uri := string(d[1]) + string(d[2])
				if _, _, ok := decodeIconData(uri); ok {
					return uri
				}
				continue
			}
			m := reHref.FindSubmatch(tag)
			if m == nil || strings.Contains(string(m[1]), "://") || strings.HasPrefix(string(m[1]), "//") || strings.HasPrefix(string(m[1]), "data:") {
				continue
			}
			href := strings.TrimPrefix(string(m[1]), "/")
			base := filepath.Dir(filepath.Join(root, f))
			for _, p := range []string{filepath.Join(base, href), filepath.Join(base, "public", href), filepath.Join(root, "public", href), filepath.Join(root, href)} {
				if iconFileOK(root, p) {
					return p
				}
			}
		}
	}
	return ""
}

// decodeIconData decodes an inline data: icon of a known image type.
func decodeIconData(uri string) ([]byte, string, bool) {
	meta, data, ok := strings.Cut(strings.TrimPrefix(uri, "data:"), ",")
	if !ok || !strings.HasPrefix(uri, "data:") {
		return nil, "", false
	}
	ct, params, _ := strings.Cut(meta, ";")
	ct = strings.ToLower(strings.TrimSpace(ct))
	known := false
	for _, t := range iconTypes {
		known = known || t == ct
	}
	if !known {
		return nil, "", false
	}
	var b []byte
	var err error
	if strings.Contains(strings.ToLower(params), "base64") {
		b, err = base64.StdEncoding.DecodeString(data)
	} else {
		var t string
		t, err = url.PathUnescape(data)
		b = []byte(t)
	}
	if err != nil || len(b) == 0 || len(b) > projectIconMax {
		return nil, "", false
	}
	return b, ct, true
}

func readHead(p string, n int64) ([]byte, error) {
	f, err := os.Open(p)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b := make([]byte, n)
	k, _ := f.Read(b)
	return b[:k], nil
}

// projectIconFor caches hits for 10 min and misses for 1 min.
func projectIconFor(cwd string) string {
	root := projectRoot(cwd)
	projectIconCache.Lock()
	h, ok := projectIconCache.m[root]
	projectIconCache.Unlock()
	ttl := 10 * time.Minute
	if ok && h.path == "" {
		ttl = time.Minute
	}
	if ok && time.Since(h.at) < ttl {
		return h.path
	}
	p := findProjectIcon(root)
	projectIconCache.Lock()
	if len(projectIconCache.m) > 500 {
		projectIconCache.m = map[string]iconHit{}
	}
	projectIconCache.m[root] = iconHit{p, time.Now()}
	projectIconCache.Unlock()
	return p
}

var iconTypes = map[string]string{".svg": "image/svg+xml", ".ico": "image/x-icon", ".png": "image/png", ".jpg": "image/jpeg", ".jpeg": "image/jpeg", ".webp": "image/webp", ".gif": "image/gif"}

func registerProjectIconRoute(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/project/icon", func(w http.ResponseWriter, r *http.Request) {
		cwd := r.URL.Query().Get("cwd")
		if !knownCwd(cwd) {
			writeJSONStatus(w, http.StatusNotFound, map[string]string{"error": "unknown project folder"})
			return
		}
		p := projectIconFor(cwd)
		var b []byte
		var ct string
		var err error
		if inline, t, ok := decodeIconData(p); ok {
			b, ct = inline, t
		} else if ct = iconTypes[strings.ToLower(filepath.Ext(p))]; p != "" && ct != "" {
			b, err = os.ReadFile(p)
		} else {
			w.Header().Set("Cache-Control", "private, max-age=600")
			writeJSONStatus(w, http.StatusNotFound, map[string]string{"error": "no icon"})
			return
		}
		if err != nil || len(b) > projectIconMax {
			writeJSONStatus(w, http.StatusNotFound, map[string]string{"error": "no icon"})
			return
		}
		// An SVG opened directly must not run script on this origin.
		w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; sandbox")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Content-Type", ct)
		w.Header().Set("Cache-Control", "private, max-age=600")
		_, _ = w.Write(b)
	})
}
