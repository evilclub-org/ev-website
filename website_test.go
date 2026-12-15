package main

import (
	"archive/zip"
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/evilclub-org/kit/evil"
)

// world is everything outside the event: members' sites (one https server answering for
// every host name), GitHub's API, and site's /_site/report.
type world struct {
	mu       sync.Mutex
	pages    map[string]string // path → page; missing = 404; "500" = broken
	placings []map[string]string
	now      time.Time
}

func (wd *world) setPage(path, body string) {
	wd.mu.Lock()
	wd.pages[path] = body
	wd.mu.Unlock()
}

const goodPage = `<!doctype html><html><head><title>Nyx &amp; co</title>
<meta content="small things, badly" name="description"></head>
<body><footer>with <a href="https://evilclub.org">evil club</a></footer></body></html>`

func newWorld(t *testing.T) (*app, *world) {
	t.Helper()
	wd := &world{pages: map[string]string{}, now: time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)}
	sites := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		wd.mu.Lock()
		body, ok := wd.pages[r.URL.Path]
		wd.mu.Unlock()
		switch {
		case !ok:
			http.NotFound(w, r)
		case body == "500":
			http.Error(w, "oops", 500)
		default:
			io.WriteString(w, body)
		}
	}))
	t.Cleanup(sites.Close)
	gh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/nyx/site":
			io.WriteString(w, `{"full_name":"Nyx/site","private":false,"description":"the repo says hi"}`)
		case "/repos/nyx/secret":
			io.WriteString(w, `{"full_name":"nyx/secret","private":true}`)
		case "/repos/nyx/limited":
			http.Error(w, `{"message":"API rate limit exceeded"}`, 403)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(gh.Close)
	club := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/_site/report" || r.Header.Get("X-Event-Key") != "ev_test" {
			http.Error(w, "no", 403)
			return
		}
		var in struct{ Placings []map[string]string }
		json.NewDecoder(r.Body).Decode(&in)
		wd.mu.Lock()
		wd.placings = append(wd.placings, in.Placings...)
		wd.mu.Unlock()
		io.WriteString(w, `{"taken":1}`)
	}))
	t.Cleanup(club.Close)

	t.Setenv("BASE_PATH", "/events/website")
	t.Setenv("EVENT_KEY", "ev_test")
	a, err := newApp(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { a.db.db.Close() })
	a.site, a.gh = club.URL, gh.URL
	a.db.now = func() time.Time { wd.mu.Lock(); defer wd.mu.Unlock(); return wd.now }
	// every https host name reaches the test server, whose certificate is for example.com
	tr := sites.Client().Transport.(*http.Transport).Clone()
	tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		if strings.HasPrefix(addr, "127.0.0.1:") { // GitHub's fake
			return (&net.Dialer{}).DialContext(ctx, network, addr)
		}
		return (&net.Dialer{}).DialContext(ctx, network, sites.Listener.Addr().String())
	}
	tr.TLSClientConfig = &tls.Config{RootCAs: tr.TLSClientConfig.RootCAs, ServerName: "example.com"}
	a.out = &http.Client{Transport: tr, Timeout: 5 * time.Second}
	return a, wd
}

func (wd *world) later(d time.Duration) {
	wd.mu.Lock()
	wd.now = wd.now.Add(d)
	wd.mu.Unlock()
}

func do(h http.Handler, method, path, as string, form url.Values) *httptest.ResponseRecorder {
	body := ""
	if form != nil {
		body = form.Encode()
	}
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	if form != nil {
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	if as != "" {
		handle, role, _ := strings.Cut(as, ".")
		r.Header.Set(evil.HeaderHandle, handle)
		r.Header.Set(evil.HeaderRole, role)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

type entry struct{ Handle, Title, Note, URL string }

func entries(t *testing.T, h http.Handler) []entry {
	t.Helper()
	w := do(h, "GET", "/_event/entries", "", nil)
	var out []entry
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &out) != nil || out == nil {
		t.Fatalf("entries must be a JSON list: %d %q", w.Code, w.Body.String())
	}
	return out
}

func send(h http.Handler, as, live, repo, host string) *httptest.ResponseRecorder {
	return do(h, "POST", "/events/website/submit", as, url.Values{"url": {live}, "repo": {repo}, "host": {host}, "note": {""}})
}

func TestEmptyEvent(t *testing.T) {
	a, _ := newWorld(t)
	h := a.routes()
	for path, code := range map[string]int{
		"/events/website":                             301,
		"/events/website/":                            200,
		"/events/website/start":                       200,
		"/events/website/about":                       200,
		"/events/website/submit":                      303, // log in first
		"/events/website/s/nobody":                    404,
		"/events/website/starter/evil-website.zip":    200,
		"/events/website/starter/self-host/Caddyfile": 200,
		"/events/website/starter/self-host/.env":      404,
		"/events/website/static/website.css":          200,
		"/events/website/demo-login":                  404, // DEMO only
	} {
		if w := do(h, "GET", path, "", nil); w.Code != code {
			t.Errorf("GET %s: %d, want %d", path, w.Code, code)
		}
	}
	if w := do(h, "GET", "/events/website/starter/..%2fmain.go", "", nil); w.Code == 200 {
		t.Error("starter files: only the starter's own")
	}
	if w := do(h, "GET", "/events/website/submit", "nyx", nil); w.Code != 200 {
		t.Errorf("submit form for a member: %d", w.Code)
	}
	if len(entries(t, h)) != 0 {
		t.Fatal("a new event has no entries")
	}
	if w := do(h, "GET", "/events/website/", "", nil); !strings.Contains(w.Body.String(), "No sites yet") {
		t.Error("the empty gallery should say so")
	}
}

func TestSubmitChecks(t *testing.T) {
	a, wd := newWorld(t)
	h := a.routes()
	wd.setPage("/", goodPage)
	if w := send(h, "", "https://nyx.example.com/", "nyx/site", "own"); w.Code != 303 || !strings.HasPrefix(w.Header().Get("Location"), "/login?next=") {
		t.Fatalf("anonymous: %d %s", w.Code, w.Header().Get("Location"))
	}
	for _, c := range []struct{ live, repo, host, want string }{
		{"http://nyx.example.com/", "nyx/site", "own", "has to be https"},
		{"https://127.0.0.1/", "nyx/site", "own", "not an IP address"},
		{"https://localhost/", "nyx/site", "own", "isn&#39;t a public address"},
		{"https://nyx.example.com/", "not a repo", "own", "a GitHub repo"},
		{"https://nyx.example.com/", "https://github.com/nyx/nope", "own", "no public repo nyx/nope"},
		{"https://nyx.example.com/", "nyx/secret", "own", "that repo is private"},
		{"https://nyx.example.com/", "nyx/site", "", "pick one"},
	} {
		w := send(h, "nyx", c.live, c.repo, c.host)
		if w.Code != 400 || !strings.Contains(w.Body.String(), c.want) {
			t.Errorf("%s %s %q: %d, want 400 with %q", c.live, c.repo, c.host, w.Code, c.want)
		}
	}
	if s, _ := a.db.site("nyx"); s != nil {
		t.Fatal("a refused form saved something")
	}
	// GitHub rate-limited: the site still counts
	if w := send(h, "nyx", "nyx.example.com", "nyx/limited", "own"); w.Code != 303 {
		t.Fatalf("rate limited GitHub: %d %s", w.Code, w.Body.String())
	}
	// the host comes from the address when it says
	if w := send(h, "nyx", "https://nyx.github.io/", "https://github.com/nyx/site.git", ""); w.Code != 303 {
		t.Fatalf("pages address: %d %s", w.Code, w.Body.String())
	}
	s, _ := a.db.site("nyx")
	if s == nil || s.Host != "pages" || s.Repo != "Nyx/site" || s.Title != "Nyx & co" || s.About != "small things, badly" || !s.IsShipped() {
		t.Fatalf("saved: %+v", s)
	}
}

func TestLifecycle(t *testing.T) {
	a, wd := newWorld(t)
	h := a.routes()
	ctx := context.Background()

	// sent before it's up: kept, owner sees why, nobody else sees it
	if w := send(h, "nyx", "https://nyx.example.com/", "nyx/site", "own"); w.Code != 303 {
		t.Fatalf("send: %d %s", w.Code, w.Body.String())
	}
	if w := do(h, "GET", "/events/website/s/nyx?done=sent", "nyx", nil); w.Code != 200 || !strings.Contains(w.Body.String(), "404 Not Found") {
		t.Fatalf("owner's page: %d", w.Code)
	}
	if w := do(h, "GET", "/events/website/s/nyx", "bo", nil); w.Code != 404 {
		t.Fatalf("not shipped, someone else: %d", w.Code)
	}
	if len(entries(t, h)) != 0 {
		t.Fatal("not shipped, but on portfolios")
	}

	// up, no link to evilclub.org: the hourly check ships it anyway, with the repo's
	// description as a fallback, and only its owner hears about the link
	wd.setPage("/", `<title>Nyx</title><p>hello</p>`)
	a.checkAll(ctx, time.Hour) // checked just now: skipped
	if s, _ := a.db.site("nyx"); s.IsShipped() {
		t.Fatal("checked again too soon")
	}
	wd.later(2 * time.Hour)
	a.checkAll(ctx, time.Hour)
	s, _ := a.db.site("nyx")
	if !s.IsShipped() || s.State != "live" || s.Blurb() != "the repo says hi" {
		t.Fatalf("after the fix: %+v", s)
	}
	if s.Linked || !s.Framable {
		t.Fatalf("linked %v, framable %v", s.Linked, s.Framable)
	}
	if b := do(h, "GET", "/events/website/s/nyx", "nyx", nil).Body.String(); !strings.Contains(b, "No link to evilclub.org") {
		t.Fatal("the owner should see the missing link, small")
	}
	if b := do(h, "GET", "/events/website/s/nyx", "bo", nil).Body.String(); strings.Contains(b, "No link to evilclub.org") {
		t.Fatal("others shouldn't be told about the link")
	}
	shipped := s.Shipped
	list := entries(t, h)
	if len(list) != 1 || list[0].Handle != "nyx" || list[0].Title != "Nyx" || list[0].URL != "/events/website/s/nyx" {
		t.Fatalf("entries: %+v", list)
	}
	if w := do(h, "GET", "/events/website/", "", nil); !strings.Contains(w.Body.String(), "nyx.example.com") {
		t.Fatal("shipped, but not in the gallery")
	}
	if b := do(h, "GET", "/events/website/", "nyx", nil).Body.String(); !strings.Contains(b, `href="/events/website/s/nyx"`) || !strings.Contains(b, ">my site<") || strings.Contains(b, "your site") {
		t.Fatal("the owner's gallery: a my-site tab, and no status box")
	}
	if b := do(h, "GET", "/events/website/", "bo", nil).Body.String(); !strings.Contains(b, ">send yours<") {
		t.Fatal("someone without a site gets send yours")
	}

	// down: stays in the gallery, marked, title kept
	wd.setPage("/", "500")
	wd.later(2 * time.Hour)
	a.checkAll(ctx, time.Hour)
	s, _ = a.db.site("nyx")
	if s.State != "down" || s.Title != "Nyx" || !s.Shipped.Equal(shipped) || !strings.Contains(s.Problem, "500") {
		t.Fatalf("down: %+v", s)
	}
	if w := do(h, "GET", "/events/website/", "", nil); !strings.Contains(w.Body.String(), "not answering") {
		t.Fatal("a down site should say so on its card")
	}

	// check again: owners and admins only, and not twice within 30 seconds
	wd.setPage("/", goodPage)
	wd.later(time.Minute)
	if w := do(h, "POST", "/events/website/s/nyx/check", "bo", url.Values{}); w.Code != 403 {
		t.Fatalf("someone else's check: %d", w.Code)
	}
	do(h, "POST", "/events/website/s/nyx/check", "nyx", url.Values{})
	if s, _ = a.db.site("nyx"); s.State != "live" || s.Title != "Nyx & co" {
		t.Fatalf("check again: %+v", s)
	}
	wd.setPage("/", "500")
	do(h, "POST", "/events/website/s/nyx/check", "nyx", url.Values{})
	if s, _ = a.db.site("nyx"); s.State != "live" {
		t.Fatal("checked twice within 30 seconds")
	}

	// a new address starts over
	send(h, "nyx", "https://nyx.example.com/new/", "nyx/site", "own")
	if s, _ = a.db.site("nyx"); s.IsShipped() || s.State != "down" {
		t.Fatalf("new address: %+v", s)
	}
}

func TestHideRemovePick(t *testing.T) {
	a, wd := newWorld(t)
	h := a.routes()
	wd.setPage("/", goodPage)
	send(h, "nyx", "https://nyx.example.com/", "nyx/site", "own")

	if w := do(h, "POST", "/events/website/s/nyx/hide", "bo", url.Values{}); w.Code != 403 {
		t.Fatalf("someone else hides: %d", w.Code)
	}
	do(h, "POST", "/events/website/s/nyx/hide", "root.admin", url.Values{})
	if w := do(h, "POST", "/events/website/s/nyx/show", "nyx", url.Values{}); w.Code != 403 {
		t.Fatalf("owner undoes an admin's hiding: %d", w.Code)
	}
	if len(entries(t, h)) != 0 {
		t.Fatal("hidden, but on portfolios")
	}
	if w := do(h, "GET", "/events/website/s/nyx", "bo", nil); w.Code != 404 {
		t.Fatalf("hidden, someone else: %d", w.Code)
	}
	do(h, "POST", "/events/website/s/nyx/show", "root.admin", url.Values{})

	// picks: admins only, sent to site once, with the key
	if w := do(h, "POST", "/events/website/s/nyx/pick", "bo", url.Values{"title": {"most evil"}}); w.Code != 403 {
		t.Fatalf("member picks: %d", w.Code)
	}
	do(h, "POST", "/events/website/s/nyx/pick", "root.admin", url.Values{"title": {"most evil"}})
	do(h, "POST", "/events/website/s/nyx/pick", "root.admin", url.Values{"title": {"most evil"}})
	for range 2 { // the second round has nothing new
		if err := a.reportPicks(); err != nil {
			t.Fatal(err)
		}
	}
	wd.mu.Lock()
	got := wd.placings
	wd.mu.Unlock()
	if len(got) != 1 || got[0]["handle"] != "nyx" || got[0]["title"] != "most evil" || got[0]["note"] != "website: nyx.example.com" {
		t.Fatalf("site got %v", got)
	}
	if list := entries(t, h); len(list) != 1 || !strings.HasSuffix(list[0].Note, "· most evil") {
		t.Fatalf("entries with a pick: %+v", list)
	}

	// remove: owner only
	if w := do(h, "POST", "/events/website/s/nyx/remove", "root.admin", url.Values{}); w.Code != 403 {
		t.Fatalf("admin removes: %d", w.Code)
	}
	do(h, "POST", "/events/website/s/nyx/remove", "nyx", url.Values{})
	if s, _ := a.db.site("nyx"); s != nil {
		t.Fatal("removed, but still there")
	}
}

func TestOutsideRefusesPrivateAddresses(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, goodPage) }))
	defer srv.Close()
	a := &app{out: outside}
	c := a.checkLive(context.Background(), srv.URL)
	if c.State != "down" || !strings.Contains(c.Problem, "public internet") {
		t.Fatalf("loopback through outside: %+v", c)
	}
}

func TestParse(t *testing.T) {
	for in, want := range map[string]string{
		"nyx/site": "nyx/site", "https://github.com/nyx/site": "nyx/site", "github.com/nyx/site.git": "nyx/site",
		"https://github.com/nyx/site/tree/main/docs": "nyx/site", "https://www.github.com/nyx/site/": "nyx/site",
		"nyx": "", "https://gitlab.com/nyx/site": "", "nyx/..": "", "": "",
	} {
		if got, _ := parseRepo(in); got != want {
			t.Errorf("parseRepo(%q) = %q, want %q", in, got, want)
		}
	}
	for in, want := range map[string]string{
		"nyx.dev": "https://nyx.dev/", "https://nyx.dev/blog#top": "https://nyx.dev/blog",
		"https://user:pw@nyx.dev/": "", "ftp://nyx.dev/": "", "https://[::1]/": "",
	} {
		u, _ := parseLive(in)
		got := ""
		if u != nil {
			got = u.String()
		}
		if got != want {
			t.Errorf("parseLive(%q) = %q, want %q", in, got, want)
		}
	}
	page := `<META property='og:description' content='og one'><meta name="description" content="  the  one &lt;3 "><title>
	  a   title </title>`
	if pageTitle(page) != "a title" || pageAbout(page) != "the one <3" {
		t.Errorf("title %q, about %q", pageTitle(page), pageAbout(page))
	}
	if pageAbout(`<meta property="og:description" content="og one">`) != "og one" {
		t.Error("og:description fallback")
	}
}

func TestStarterZip(t *testing.T) {
	b, err := zipStarter()
	if err != nil {
		t.Fatal(err)
	}
	zr, err := zip.NewReader(bytes.NewReader(b), int64(len(b)))
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]bool{}
	for _, f := range zr.File {
		names[f.Name] = true
	}
	for _, f := range starterFiles {
		if !names["evil-website/"+f] {
			t.Errorf("zip lacks %s", f)
		}
	}
	idx, _ := starterFS.ReadFile("starter/index.html")
	if !strings.Contains(string(idx), "https://evilclub.org") {
		t.Error("the starter must link back, or it never ships")
	}
}

func TestDemo(t *testing.T) {
	t.Setenv("DEMO", "1")
	a, _ := newWorld(t)
	h := a.routes()
	if w := do(h, "POST", "/events/website/s/x/pick", "eve.admin", url.Values{}); w.Code != 404 {
		t.Fatalf("forged headers in the demo: %d", w.Code)
	}
	if w := do(h, "GET", "/events/website/submit", "", nil); w.Code != 303 || !strings.HasPrefix(w.Header().Get("Location"), "/events/website/demo-login") {
		t.Fatalf("demo login: %d %s", w.Code, w.Header().Get("Location"))
	}
	if w := do(h, "GET", "/events/website/demo-login?next=/events/website/submit", "", nil); w.Code != 200 {
		t.Fatalf("demo login page: %d", w.Code)
	}
}

func TestFramable(t *testing.T) {
	for hdr, want := range map[string]bool{
		"":                            true,
		"X-Frame-Options: DENY":       false,
		"X-Frame-Options: SAMEORIGIN": false,
		"Content-Security-Policy: frame-ancestors 'none'; base-uri 'none'": false,
		"Content-Security-Policy: frame-ancestors 'self'":                  false,
		"Content-Security-Policy: frame-ancestors https:":                  true,
		"Content-Security-Policy: default-src 'self'":                      true,
	} {
		h := http.Header{}
		if k, v, ok := strings.Cut(hdr, ": "); ok {
			h.Set(k, v)
		}
		if got := framable(h); got != want {
			t.Errorf("%q: framable %v, want %v", hdr, got, want)
		}
	}
}

// A database from before the link became optional: its up-but-unlinked site ships.
func TestMigrate(t *testing.T) {
	path := t.TempDir() + "/website.db"
	old, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`CREATE TABLE sites (handle TEXT PRIMARY KEY COLLATE NOCASE, url TEXT NOT NULL, repo TEXT NOT NULL, host TEXT NOT NULL,
			note TEXT NOT NULL DEFAULT '', title TEXT NOT NULL DEFAULT '', about TEXT NOT NULL DEFAULT '', state TEXT NOT NULL,
			problem TEXT NOT NULL DEFAULT '', since INTEGER NOT NULL, checked INTEGER NOT NULL, shipped INTEGER,
			hidden TEXT NOT NULL DEFAULT '', at INTEGER NOT NULL)`,
		`INSERT INTO sites (handle, url, repo, host, state, problem, since, checked, at) VALUES
			('nyx', 'https://nyx.example.com/', 'nyx/site', 'own', 'nolink', 'no link', 5, 7, 5)`,
		`INSERT INTO sites (handle, url, repo, host, state, since, checked, shipped, at) VALUES
			('bo', 'https://bo.example.com/', 'bo/site', 'own', 'live', 5, 7, 6, 5)`,
	} {
		if _, err := old.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	old.Close()
	db, err := openStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.db.Close()
	nyx, _ := db.site("nyx")
	bo, _ := db.site("bo")
	if nyx.State != "live" || nyx.Problem != "" || nyx.Shipped.Unix() != 7 || nyx.Linked || !bo.Linked || bo.Shipped.Unix() != 6 {
		t.Fatalf("after migrating: %+v / %+v", nyx, bo)
	}
	if _, err := openStore(path); err != nil { // and again: nothing to do
		t.Fatal(err)
	}
}

// The proxy Chrome browses through: nothing on loopback or the LAN, ports 80/443 only.
func TestProxyRefusesPrivate(t *testing.T) {
	srv := httptest.NewServer(proxy())
	defer srv.Close()
	for _, target := range []string{"127.0.0.1:443", "localhost:443", "10.0.0.1:443", "example.com:22"} {
		c, err := net.Dial("tcp", srv.Listener.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(c, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", target, target)
		res, err := http.ReadResponse(bufio.NewReader(c), nil)
		c.Close()
		if err != nil || res.StatusCode == 200 {
			t.Errorf("CONNECT %s: %v %v", target, err, res)
		}
	}
	res, err := http.Get(srv.URL + "/")
	if err == nil && res.StatusCode == 200 {
		t.Error("a plain request without a target went through")
	}
}
