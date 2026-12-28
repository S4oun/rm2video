package main

import (
	"bytes"
	"embed"
	"fmt"
	"net/http"
	"time"

	"rm2video/internal/app"
)

// webFiles is the Web Manga Studio, a client of the API in httpapi.go. It has
// no build step and loads nothing from other hosts.
//
//go:embed web/index.html web/styles.css web/app.js
var webFiles embed.FS

// webAssets are the files under /assets/ with their types. The types are not
// left to package mime: on Windows it asks the registry.
var webAssets = map[string]string{
	"styles.css": "text/css; charset=utf-8",
	"app.js":     "application/javascript; charset=utf-8",
}

// webPolicy allows only the files above, so a text of a chapter cannot run as
// a script even if the page had a bug.
const webPolicy = "default-src 'self'; script-src 'self'; style-src 'self'; img-src 'self' data:; font-src 'self'; " +
	"connect-src 'self'; object-src 'none'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'"

// webHeaders protects every answer of the service: the pages, the API and the
// refusals of guarded.
func webHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", webPolicy)
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("X-Frame-Options", "DENY")
		next.ServeHTTP(w, r)
	})
}

func webIndex(w http.ResponseWriter, r *http.Request) error {
	data, err := webFiles.ReadFile("web/index.html")
	if err != nil {
		return fmt.Errorf("read the page of the UI: %w", err)
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(data))
	return nil
}

func webAsset(w http.ResponseWriter, r *http.Request) error {
	name := r.PathValue("name")
	contentType, ok := webAssets[name]
	if !ok {
		return httpError(app.CodeNotFound, "there is nothing at this address")
	}
	data, err := webFiles.ReadFile("web/" + name)
	if err != nil {
		return fmt.Errorf("read a file of the UI: %w", err)
	}
	sendFile(w, r, contentType, data)
	return nil
}
