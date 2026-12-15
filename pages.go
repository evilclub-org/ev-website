package main

import (
	"errors"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/evilclub-org/kit/evil"
	"github.com/evilclub-org/kit/ui"
)

// page is the event's layout. The third tab is the visitor's own: "send yours" until they
// have a site, then "my site", which leads to it. here = "mine" marks that tab either way.
func (a *app) page(r *http.Request, title, here string, data any) ui.Page {
	mine := ui.Link{Text: "send yours", Href: a.base + "/submit", Key: "n"}
	if me := evil.UserFrom(r); me.LoggedIn() {
		if s, _ := a.db.site(me.Handle); s != nil {
			mine = ui.Link{Text: "my site", Href: a.base + "/s/" + url.PathEscape(s.Handle), Key: "m"}
		}
	}
	if here == "mine" {
		here = mine.Text
	}
	return ui.Page{
		Title: title + " · website",
		Path:  "~" + a.base,
		Here:  "events",
		Sub: []ui.Link{{Text: "gallery", Href: a.base + "/", Key: "g"}, {Text: "start here", Href: a.base + "/start", Key: "s"},
			mine, {Text: "about", Href: a.base + "/about", Key: "a"}},
		SubHere: here,
		Width:   "wide",
		Data:    data,
	}
}

type galleryData struct {
	Sites         []site
	Shipped, Live int
}

func (a *app) gallery(w http.ResponseWriter, r *http.Request) {
	me := evil.UserFrom(r)
	list, err := a.db.gallery(me.Handle, me.IsAdmin())
	if err != nil {
		a.fail(w, r, err)
		return
	}
	d := galleryData{Sites: list}
	d.Shipped, d.Live = a.db.counts()
	p := a.page(r, "gallery", "gallery", d)
	p.Title = "website · evil club"
	p.Refresh = true
	a.ui.Render(w, r, "gallery", p)
}

// ---- sending a site

type submitData struct {
	URL, Repo, Host, Note ui.Field
	Mine                  *site
}

var hostOptions = []ui.Option{{Value: "", Text: "pick one"}, {Value: "pages", Text: "GitHub Pages"}, {Value: "vercel", Text: "Vercel"},
	{Value: "own", Text: "my own server (Cloudflare Tunnel or other)"}, {Value: "other", Text: "somewhere else"}}

func (a *app) submitFields(live, repo, host, note string) submitData {
	opts := make([]ui.Option, len(hostOptions))
	copy(opts, hostOptions)
	for i := range opts {
		opts[i].Selected = opts[i].Value == host
	}
	return submitData{
		URL: ui.Field{Name: "url", Label: "your site", Type: "url", Value: live, Required: true, Placeholder: "https://you.github.io/",
			Hint: "the address people visit; https only", Autocomplete: "url"},
		Repo: ui.Field{Name: "repo", Label: "its GitHub repo", Value: repo, Required: true, Placeholder: "https://github.com/you/you.github.io",
			Hint: "public, so others can see how you made it", Autocomplete: "off"},
		Host: ui.Field{Name: "host", Label: "where it lives", Type: "select", Options: opts, Required: true},
		Note: ui.Field{Name: "note", Label: "one line about it", Value: note, Placeholder: "optional", Hint: "shown on your card; up to 140 characters. Empty uses your page's description."},
	}
}

func (a *app) submitForm(w http.ResponseWriter, r *http.Request) {
	me := evil.UserFrom(r)
	if !me.LoggedIn() {
		http.Redirect(w, r, a.login+"?next="+url.QueryEscape(a.base+"/submit"), http.StatusSeeOther)
		return
	}
	mine, err := a.db.site(me.Handle)
	if err != nil {
		a.fail(w, r, err)
		return
	}
	d := a.submitFields("", "", "", "")
	if mine != nil {
		d = a.submitFields(mine.URL, mine.RepoURL(), mine.Host, mine.Note)
		d.Mine = mine
	}
	a.ui.Render(w, r, "submit", a.narrow(a.page(r, "send yours", "mine", d)))
}

func (a *app) narrow(p ui.Page) ui.Page {
	p.Width = "narrow"
	return p
}

// submit checks the repo with GitHub, then the page itself, and saves it whatever the page
// says: a site that isn't up yet is kept, its owner sees why, and the hourly check ships it
// once it's live.
func (a *app) submit(w http.ResponseWriter, r *http.Request) {
	me := evil.UserFrom(r)
	if !me.LoggedIn() {
		http.Redirect(w, r, a.login+"?next="+url.QueryEscape(a.base+"/submit"), http.StatusSeeOther)
		return
	}
	d := a.submitFields(r.FormValue("url"), r.FormValue("repo"), r.FormValue("host"), strings.TrimSpace(r.FormValue("note")))
	live, problem := parseLive(d.URL.Value)
	d.URL.Err = problem
	repo, ok := parseRepo(d.Repo.Value)
	if !ok {
		d.Repo.Err = "a GitHub repo: https://github.com/you/repo-name"
	}
	host := r.FormValue("host")
	if hostNames[host] == "" {
		if live != nil && hostOf(live) != "" {
			host = hostOf(live)
		} else {
			d.Host.Err = "pick one"
		}
	}
	if utf8.RuneCountInString(d.Note.Value) > 140 {
		d.Note.Err = "up to 140 characters"
	}
	if d.URL.Err == "" && d.Repo.Err == "" {
		ans, err := a.checkRepo(r.Context(), repo)
		var bad errRepo
		if errors.As(err, &bad) {
			d.Repo.Err = string(bad)
		}
		repo = ans.Repo
		if d.Host.Err == "" && d.Note.Err == "" && d.Repo.Err == "" {
			c := a.checkLive(r.Context(), live.String())
			if c.About == "" {
				c.About = ans.About
			}
			s := site{Handle: me.Handle, URL: live.String(), Repo: repo, Host: host, Note: clean(d.Note.Value, 140)}
			if err := a.db.save(s, c); err != nil {
				a.fail(w, r, err)
				return
			}
			if c.State == "live" {
				a.queueShot(s.Handle, s.URL)
			}
			http.Redirect(w, r, a.base+"/s/"+url.PathEscape(me.Handle)+"?done=sent", http.StatusSeeOther)
			return
		}
	}
	d.Mine, _ = a.db.site(me.Handle)
	a.ui.RenderStatus(w, r, http.StatusBadRequest, "submit", a.narrow(a.page(r, "send yours", "mine", d)))
}

// ---- one site

type siteData struct {
	S          site
	Me         evil.User
	Mine       bool
	Done       string
	Pick       ui.Field
	CanRecheck bool
	NoKey      bool // EVENT_KEY unset: picks stay here
}

func (a *app) find(w http.ResponseWriter, r *http.Request) *site {
	s, err := a.db.site(r.PathValue("handle"))
	if err != nil {
		a.fail(w, r, err)
		return nil
	}
	me := evil.UserFrom(r)
	// not shipped or hidden: only its owner and admins see it
	if s == nil || (!s.IsShipped() || s.Hidden != "") && !s.Mine(me.Handle) && !me.IsAdmin() {
		a.notFound(w, r)
		return nil
	}
	return s
}

func (a *app) sitePage(w http.ResponseWriter, r *http.Request) {
	s := a.find(w, r)
	if s == nil {
		return
	}
	me := evil.UserFrom(r)
	d := siteData{S: *s, Me: me, Mine: s.Mine(me.Handle), Done: r.URL.Query().Get("done"),
		Pick:       ui.Field{Name: "title", Label: "pick it as", Placeholder: "most evil", Hint: "becomes an award once you confirm it in admin → awards"},
		CanRecheck: a.db.now().Sub(s.Checked) >= recheckGap, NoKey: a.key == ""}
	here := "gallery"
	if d.Mine {
		here = "mine"
	}
	a.ui.Render(w, r, "site", a.page(r, s.Name(), here, d))
}

const recheckGap = 30 * time.Second

func (a *app) back(w http.ResponseWriter, r *http.Request, s *site, done string) {
	http.Redirect(w, r, a.base+"/s/"+url.PathEscape(s.Handle)+"?done="+done, http.StatusSeeOther)
}

// recheck: its owner (or an admin) asks for a look now, at most every 30 seconds.
func (a *app) recheck(w http.ResponseWriter, r *http.Request) {
	s := a.find(w, r)
	if s == nil {
		return
	}
	me := evil.UserFrom(r)
	if !s.Mine(me.Handle) && !me.IsAdmin() {
		http.Error(w, "not yours", http.StatusForbidden)
		return
	}
	if a.db.now().Sub(s.Checked) >= recheckGap {
		c := a.checkLive(r.Context(), s.URL)
		if err := a.db.checked(s.Handle, s.URL, c); err != nil {
			a.fail(w, r, err)
			return
		}
		if c.State == "live" {
			a.queueShot(s.Handle, s.URL)
		}
	}
	a.back(w, r, s, "checked")
}

// hide takes a site out of the gallery and portfolios, or puts it back. An owner can't undo
// an admin's hiding.
func (a *app) hide(hide bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		s := a.find(w, r)
		if s == nil {
			return
		}
		me := evil.UserFrom(r)
		owner := s.Mine(me.Handle)
		if !owner && !me.IsAdmin() || owner && !me.IsAdmin() && s.Hidden == "admin" {
			http.Error(w, "not yours", http.StatusForbidden)
			return
		}
		who, done := "", "shown"
		if hide {
			who, done = "owner", "hidden"
			if !owner {
				who = "admin"
			}
		}
		if err := a.db.setHidden(s.Handle, who); err != nil {
			a.fail(w, r, err)
			return
		}
		a.back(w, r, s, done)
	}
}

// remove deletes the owner's site from the event (two clicks on the page).
func (a *app) remove(w http.ResponseWriter, r *http.Request) {
	s := a.find(w, r)
	if s == nil {
		return
	}
	if !s.Mine(evil.UserFrom(r).Handle) {
		http.Error(w, "only its owner can remove it; admins can hide it", http.StatusForbidden)
		return
	}
	if err := a.db.remove(s.Handle); err != nil {
		a.fail(w, r, err)
		return
	}
	os.Remove(a.shotPath(s.Handle))
	http.Redirect(w, r, a.base+"/submit", http.StatusSeeOther)
}

// pick is an admin picking a shipped site for an award: "most evil", "best built".
func (a *app) pick(w http.ResponseWriter, r *http.Request) {
	s := a.find(w, r)
	if s == nil {
		return
	}
	if !evil.UserFrom(r).IsAdmin() {
		http.Error(w, "admins only", http.StatusForbidden)
		return
	}
	title := clean(r.FormValue("title"), 40)
	if title == "" || !s.IsShipped() {
		a.back(w, r, s, "")
		return
	}
	if err := a.db.addPick(pick{Handle: s.Handle, Title: title, Note: clean("website: "+s.Domain(), 120)}); err != nil {
		a.fail(w, r, err)
		return
	}
	a.nudge()
	a.back(w, r, s, "picked")
}

func (a *app) unpick(w http.ResponseWriter, r *http.Request) {
	s := a.find(w, r)
	if s == nil {
		return
	}
	if !evil.UserFrom(r).IsAdmin() {
		http.Error(w, "admins only", http.StatusForbidden)
		return
	}
	id, _ := strconv.ParseInt(r.FormValue("id"), 10, 64)
	if err := a.db.removePick(s.Handle, id); err != nil {
		a.fail(w, r, err)
		return
	}
	a.back(w, r, s, "unpicked")
}

// ---- about

type aboutData struct {
	Shipped, Live int
	Picks         []site
}

func (a *app) about(w http.ResponseWriter, r *http.Request) {
	list, err := a.db.gallery("", false)
	if err != nil {
		a.fail(w, r, err)
		return
	}
	d := aboutData{Picks: []site{}}
	d.Shipped, d.Live = a.db.counts()
	for _, s := range list {
		if len(s.Picks) > 0 {
			d.Picks = append(d.Picks, s)
		}
	}
	a.ui.Render(w, r, "about", a.page(r, "about", "about", d))
}

type demoData struct{ Next string }

// demoLogin is the login link's target when DEMO=1: there is no auth to send people to.
func (a *app) demoLogin(w http.ResponseWriter, r *http.Request) {
	next := r.URL.Query().Get("next")
	if !strings.HasPrefix(next, a.base+"/") {
		next = a.base + "/"
	}
	a.ui.Render(w, r, "demo_login", a.narrow(a.page(r, "be someone", "", demoData{next})))
}
