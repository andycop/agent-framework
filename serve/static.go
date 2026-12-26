package serve

import (
	"embed"
	"net/http"
	"regexp"
)

//go:embed static
var staticFS embed.FS

const (
	htmlType = "text/html; charset=utf-8"
	cssType  = "text/css; charset=utf-8"
	jsType   = "text/javascript; charset=utf-8"
	textType = "text/plain; charset=utf-8"
)

func init() {
	addRoutes(
		route{"GET /{$}", staticFile("static/index.html", htmlType)},
		route{"GET /app.css", staticFile("static/app.css", cssType)},
		route{"GET /app.js", staticFile("static/app.js", jsType)},
		route{"GET /js/{file}", serveModule},
		// Notes for scripts and AI agents on window.af (see js/agent.js).
		route{"GET /llms.txt", staticFile("static/llms.txt", textType)},
		route{"GET /favicon.ico", func(_ *Server, w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }},
	)
}

// staticFile serves one embedded file.
func staticFile(name, contentType string) func(*Server, http.ResponseWriter, *http.Request) {
	return func(_ *Server, w http.ResponseWriter, _ *http.Request) { writeStatic(w, name, contentType) }
}

func writeStatic(w http.ResponseWriter, name, contentType string) {
	b, err := staticFS.ReadFile(name)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "missing embedded file")
		return
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Cache-Control", "no-cache")
	w.Write(b)
}

// moduleName is what a front-end module file may be called. Anything else,
// including paths with dots or slashes, is a 404.
var moduleName = regexp.MustCompile(`^[a-z][a-z0-9_-]*\.js$`)

// serveModule serves the page's ES modules from static/js/. A new module is
// served as soon as the file exists; no route needs adding.
func serveModule(_ *Server, w http.ResponseWriter, r *http.Request) {
	file := r.PathValue("file")
	if !moduleName.MatchString(file) {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	if _, err := staticFS.Open("static/js/" + file); err != nil {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	writeStatic(w, "static/js/"+file, jsType)
}
