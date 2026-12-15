// website: the winter-break event where every member builds and ships their own personal
// website. Open-ended: a guide with three ways to host (GitHub Pages, Vercel, your own server
// behind a Cloudflare Tunnel), a gallery of members' sites that checks each one hourly, and
// admin picks that become awards.
package main

import (
	"embed"
	"io/fs"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/evilclub-org/kit/evil"
	"github.com/evilclub-org/kit/ui"
)

//go:embed all:templates
var templateFS embed.FS

//go:embed static
var staticFS embed.FS

type app struct {
	db    *store
	ui    *ui.Site
	base  string // /events/website
	site  string // where site listens inside the network, http://site:8080
	key   string // EVENT_KEY: proves to site that this is the website event
	demo  bool   // DEMO=1: no Caddy in front; pick who you are with ?demo-as=
	login string // where to send someone who must log in first
	web   *http.Client
	zip   []byte        // the starter as evil-website.zip
	wake  chan struct{} // a new pick: upkeep sends it now instead of in ten minutes
	dir   string        // DATA_DIR: website.db, shots/

	// Screenshots come from a headless Chromium at shotURL ("" = none, the gallery shows the
	// address instead), browsing through our proxy on proxyAddr. shots queues who's next.
	shotURL   string
	proxyAddr string
	shots     chan [2]string // handle, url
	shotMu    sync.Mutex

	// Members' sites and GitHub are on the internet; out only dials public addresses (tests
	// swap it). gh is GitHub's API, token optional (60 lookups an hour without one).
	out     *http.Client
	gh      string
	ghToken string
}

func main() {
	if len(os.Args) > 1 && strings.TrimLeft(os.Args[1], "-") == "healthcheck" {
		os.Exit(evil.Healthcheck(":" + evil.Env("PORT", "8080")))
	}
	a, err := newApp(evil.Env("DATA_DIR", "data"))
	if err != nil {
		log.Fatal(err)
	}
	go a.upkeep()
	if a.shotURL != "" {
		go a.shooter()
		go func() {
			log.Printf("proxy for screenshots on %s", a.proxyAddr)
			srv := &http.Server{Addr: a.proxyAddr, Handler: proxy(), ReadHeaderTimeout: 10 * time.Second}
			log.Fatal(srv.ListenAndServe())
		}()
	} else {
		log.Print("SHOT_URL is not set: no screenshots, the gallery shows addresses instead")
	}
	evil.Run(a.routes())
}

func newApp(dir string) (*app, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	db, err := openStore(filepath.Join(dir, "website.db"))
	if err != nil {
		return nil, err
	}
	a := &app{
		db:        db,
		base:      evil.Base(),
		site:      strings.TrimSuffix(evil.Env("SITE_HOOK", "http://site:8080"), "/"),
		key:       evil.Env("EVENT_KEY", ""),
		demo:      evil.Env("DEMO", "") == "1",
		web:       &http.Client{Timeout: 20 * time.Second},
		out:       outside,
		gh:        strings.TrimSuffix(evil.Env("GITHUB_API", "https://api.github.com"), "/"),
		ghToken:   evil.Env("GITHUB_TOKEN", ""),
		wake:      make(chan struct{}, 1),
		dir:       dir,
		shotURL:   strings.TrimSuffix(evil.Env("SHOT_URL", ""), "/"),
		proxyAddr: evil.Env("PROXY_ADDR", ":8081"),
		shots:     make(chan [2]string, 64),
	}
	if a.base == "" {
		a.base = "/events/website"
	}
	if a.key == "" {
		log.Print("EVENT_KEY is not set: the gallery works, but picks can't reach site as awards. Add the event in site's admin → events and copy its key here.")
	}
	if a.zip, err = zipStarter(); err != nil {
		return nil, err
	}
	a.login = "/login"
	if a.demo {
		a.login = a.base + "/demo-login"
	}
	tmpl, _ := fs.Sub(templateFS, "templates")
	a.ui, err = ui.New(ui.Config{Base: a.base, Login: a.login}, tmpl, "*.html")
	return a, err
}

func (a *app) routes() http.Handler {
	b := a.base
	mux := http.NewServeMux()
	a.ui.Mount(mux)
	static, _ := fs.Sub(staticFS, "static")
	mux.Handle("GET "+b+"/static/", http.StripPrefix(b+"/static/", http.FileServerFS(static)))
	mux.HandleFunc("GET "+b, func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, b+"/", http.StatusMovedPermanently) })
	mux.HandleFunc("GET "+b+"/{$}", a.gallery)
	mux.HandleFunc("GET "+b+"/start", a.start)
	mux.HandleFunc("GET "+b+"/starter/{file...}", a.starterFile)
	mux.HandleFunc("GET "+b+"/about", a.about)
	mux.HandleFunc("GET "+b+"/submit", a.submitForm)
	mux.HandleFunc("POST "+b+"/submit", a.submit)
	mux.HandleFunc("GET "+b+"/s/{handle}", a.sitePage)
	mux.HandleFunc("GET "+b+"/s/{handle}/shot.jpg", a.shot)
	mux.HandleFunc("POST "+b+"/s/{handle}/check", a.recheck)
	mux.HandleFunc("POST "+b+"/s/{handle}/hide", a.hide(true))
	mux.HandleFunc("POST "+b+"/s/{handle}/show", a.hide(false))
	mux.HandleFunc("POST "+b+"/s/{handle}/remove", a.remove)
	mux.HandleFunc("POST "+b+"/s/{handle}/pick", a.pick)
	mux.HandleFunc("POST "+b+"/s/{handle}/unpick", a.unpick)
	if a.demo {
		mux.HandleFunc("GET "+b+"/demo-login", a.demoLogin)
	}
	mux.HandleFunc("GET /_event/entries", a.entries) // site asks, over the internal network
	mux.HandleFunc("/", a.notFound)

	var h http.Handler = http.NewCrossOriginProtection().Handler(mux)
	if a.demo {
		h = demoVisitor(h)
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hd := w.Header()
		hd.Set("X-Content-Type-Options", "nosniff")
		hd.Set("Referrer-Policy", "strict-origin-when-cross-origin")
		// Previews are members' own pages: https only, and the frame's sandbox (scripts,
		// nothing else) keeps them away from this page and the visitor's login.
		hd.Set("Content-Security-Policy", "frame-src https:; frame-ancestors 'none'; base-uri 'none'; form-action 'self'; object-src 'none'")
		h.ServeHTTP(w, r)
	})
}

func (a *app) notFound(w http.ResponseWriter, r *http.Request) {
	a.ui.RenderStatus(w, r, http.StatusNotFound, "missing", a.page(r, "not here", "", nil))
}

func (a *app) fail(w http.ResponseWriter, r *http.Request, err error) {
	log.Printf("%s %s: %v", r.Method, r.URL.Path, err)
	http.Error(w, "something broke on our side", http.StatusInternalServerError)
}
