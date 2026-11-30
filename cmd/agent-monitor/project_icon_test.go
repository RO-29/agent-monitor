package main

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"testing"
)

func TestProjectIconFindsFileAndLink(t *testing.T) {
	root := t.TempDir()
	must := func(p, s string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(filepath.Join(root, p)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, p), []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if got := findProjectIcon(root); got != "" {
		t.Fatalf("empty project: got %q", got)
	}
	must("index.html", `<html><head><link rel="icon" href="/brand/mark.svg"></head>`)
	must("public/brand/mark.svg", `<svg/>`)
	if got := findProjectIcon(root); got != filepath.Join(root, "public/brand/mark.svg") {
		t.Fatalf("link: got %q", got)
	}
	must("public/favicon.png", "png")
	if got := findProjectIcon(root); got != filepath.Join(root, "public/favicon.png") {
		t.Fatalf("file wins over link: got %q", got)
	}
}

func TestProjectIconRefusesEscapeAndUnknown(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "x.svg"), []byte("<svg/>"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "index.html"), []byte(`<link rel="icon" href="../`+filepath.Base(outside)+`/x.svg">`), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := findProjectIcon(root); got != "" {
		t.Fatalf("escape: got %q", got)
	}
	mux := http.NewServeMux()
	registerProjectIconRoute(mux)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("GET", "/api/project/icon?cwd="+url.QueryEscape(root), nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("unknown folder: code %d", rec.Code)
	}
	allowCwds(t, root)
	if err := os.WriteFile(filepath.Join(root, "favicon.svg"), []byte("<svg/>"), 0o644); err != nil {
		t.Fatal(err)
	}
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("GET", "/api/project/icon?cwd="+url.QueryEscape(root), nil))
	if rec.Code != 200 || rec.Header().Get("Content-Type") != "image/svg+xml" || rec.Header().Get("Content-Security-Policy") == "" {
		t.Fatalf("known folder: code %d, headers %v", rec.Code, rec.Header())
	}
}
