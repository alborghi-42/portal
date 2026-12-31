package main

import (
	"bytes"
	"embed"
	"html/template"
	"log"
	"net/http"
	"net/url"
	"time"
)

//go:embed web/templates/*.html
var templateFS embed.FS

// For the portal's own pages only: the apps send their own headers through the proxy.
const pageCSP = "default-src 'none'; style-src 'unsafe-inline'; img-src 'self' https:; base-uri 'none'; form-action 'none'; frame-ancestors 'none'"

// newHandler is the whole site: the portal's own pages plus the proxy to the apps on appHost.
func newHandler(catalog *Catalog, appHost string) http.Handler {
	pages := map[string]*template.Template{}
	for _, name := range []string{"index", "project", "notfound"} {
		pages[name] = template.Must(template.New("").Funcs(funcs).ParseFS(templateFS, "web/templates/layout.html", "web/templates/"+name+".html"))
	}
	render := func(w http.ResponseWriter, status int, name string, data any) {
		var page bytes.Buffer
		if err := pages[name].ExecuteTemplate(&page, "layout", data); err != nil {
			log.Printf("render %s: %v", name, err)
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Content-Security-Policy", pageCSP)
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.WriteHeader(status)
		w.Write(page.Bytes())
	}

	mux := http.NewServeMux()
	// Before the /{project} routes, so browsers asking for /favicon.ico get the icon, not a proxy redirect.
	favicon := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/svg+xml")
		w.Header().Set("Cache-Control", "public, max-age=86400")
		w.Write([]byte(faviconSVG))
	}
	mux.HandleFunc("GET /favicon.ico", favicon)
	mux.HandleFunc("GET /favicon.svg", favicon)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("ok")) })
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		render(w, http.StatusOK, "index", catalog.Projects())
	})
	info := func(w http.ResponseWriter, status int, key string, offline bool) {
		p, ok := catalog.Project(key)
		if !ok {
			render(w, http.StatusNotFound, "notfound", key)
			return
		}
		if offline {
			p.Live = false
		}
		render(w, status, "project", struct {
			Project
			Offline bool
		}{p, offline})
	}
	proxy := newAppProxy(appHost, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "300")
		// This answers any path of the app, scripts and images included.
		w.Header().Set("Cache-Control", "no-store")
		info(w, http.StatusServiceUnavailable, r.PathValue("project"), true)
	})

	mux.HandleFunc("GET /{project}/about", func(w http.ResponseWriter, r *http.Request) {
		info(w, http.StatusOK, r.PathValue("project"), false)
	})
	// Everything else under /<key> is the app itself, any method, websockets included.
	// Projects without an app go to their info page.
	app := func(w http.ResponseWriter, r *http.Request) {
		key := r.PathValue("project")
		port := catalog.Port(key)
		if port == 0 || proxy == nil {
			// Escaped: a key decoded from "%2Fevil.com" would redirect to //evil.com.
			http.Redirect(w, r, "/"+url.PathEscape(key)+"/about", http.StatusFound)
			return
		}
		proxy.ServeHTTP(w, withPort(r, port))
	}
	mux.HandleFunc("/{project}", app)
	mux.HandleFunc("/{project}/{rest...}", app)
	return mux
}

var funcs = template.FuncMap{
	"ptr": func(t time.Time) *time.Time {
		if t.IsZero() {
			return nil
		}
		return &t
	},
	"date": func(t *time.Time) string {
		if t == nil {
			return ""
		}
		return t.Format("Jan 2006")
	},
}

const faviconSVG = `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 32 32"><rect width="32" height="32" rx="6" fill="#0e0f11"/><text x="16" y="22" text-anchor="middle" font-family="ui-monospace,Menlo,monospace" font-weight="700" font-size="16" fill="#00babc">42</text></svg>`
