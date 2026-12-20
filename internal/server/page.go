package server

import (
	"embed"
	"io/fs"
	"net/http"
)

// The page (decision 46): one HTML file, its script and its style, in the program. It reads what it shows from the API,
// as upkeepctl does, and changes nothing yet. It loads nothing from anywhere else, and writes what agents and their
// scripts say as text, never as HTML.
//
//go:embed page/index.html page/page.js page/page.css
var pageFiles embed.FS

// pageHeaders are those of every page and file that the people port serves to a browser.
func pageHeaders(w http.ResponseWriter) {
	h := w.Header()
	h.Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; img-src 'self' data:; "+
		"connect-src 'self'; base-uri 'none'; form-action 'self'; frame-ancestors 'none'")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Cross-Origin-Opener-Policy", "same-origin")
	h.Set("Cache-Control", "no-cache")
}

// handlePage serves the page at /, and the sign-in under /sign-in.
func (s *Server) handlePage(mux *http.ServeMux) {
	files, _ := fs.Sub(pageFiles, "page")
	serve := http.FileServerFS(files)
	for _, p := range []string{"/page.js", "/page.css"} {
		mux.HandleFunc("GET "+p, func(w http.ResponseWriter, r *http.Request) {
			pageHeaders(w)
			serve.ServeHTTP(w, r)
		})
	}
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		pageHeaders(w)
		http.ServeFileFS(w, r, files, "index.html")
	})
	if s.in == nil {
		none := func(w http.ResponseWriter, _ *http.Request) {
			say(w, http.StatusNotFound, "No sign-in", "Nobody can sign in to this Upkeep server's page: its server.yaml has no "+
				"people.sign_in. upkeepctl works with an API token all the same.")
		}
		mux.HandleFunc("GET /sign-in", none)
		mux.HandleFunc("GET /sign-in/done", none)
		mux.HandleFunc("POST /sign-out", none)
		return
	}
	mux.HandleFunc("GET /sign-in", s.in.start)
	mux.HandleFunc("GET /sign-in/done", s.in.done)
	mux.HandleFunc("POST /sign-out", s.in.out)
}
