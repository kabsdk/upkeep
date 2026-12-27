package server

import (
	"embed"
	"io/fs"
	"net/http"
)

// The page (decisions 46, 49 and 51): one HTML file, its script, its style and its font, in the program. It reads what it
// shows from the API, as upkeepctl does, and asks the API for every change. It loads nothing from anywhere else, and writes
// what agents, their scripts and people say as text, never as HTML. The font is Manrope, whose licence goes with it.
//
//go:embed page/index.html page/page.js page/page.css page/manrope.woff2 page/manrope-LICENSE.txt
var pageFiles embed.FS

// pageHeaders are those of every page and file that the people port serves to a browser.
func pageHeaders(w http.ResponseWriter) {
	h := w.Header()
	h.Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; img-src 'self' data:; "+
		"font-src 'self'; connect-src 'self'; base-uri 'none'; form-action 'self'; frame-ancestors 'none'")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Cross-Origin-Opener-Policy", "same-origin")
	h.Set("Cache-Control", "no-cache")
}

// handlePage serves the page at /, and the sign-in under /sign-in.
func (s *Server) handlePage(mux *http.ServeMux) {
	files, _ := fs.Sub(pageFiles, "page")
	serve := http.FileServerFS(files)
	for p, kind := range map[string]string{"/page.js": "text/javascript; charset=utf-8", "/page.css": "text/css; charset=utf-8",
		"/manrope.woff2": "font/woff2", "/manrope-LICENSE.txt": "text/plain; charset=utf-8"} {
		mux.HandleFunc("GET "+p, func(w http.ResponseWriter, r *http.Request) {
			pageHeaders(w)
			w.Header().Set("Content-Type", kind) // and not as the machine's /etc/mime.types has it
			serve.ServeHTTP(w, r)
		})
	}
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		pageHeaders(w)
		http.ServeFileFS(w, r, files, "index.html")
	})
	if s.in == nil {
		none := func(w http.ResponseWriter, _ *http.Request) {
			say(w, http.StatusNotFound, "No sign-in", "Nobody can sign in to this Upkeep server's web interface: its server.yaml has no "+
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
