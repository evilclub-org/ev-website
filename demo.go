package main

import (
	"net/http"
	"regexp"
	"strings"

	"github.com/evilclub-org/kit/evil"
)

var demoHandleRE = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,23}$`)

// demoVisitor stands in for Caddy and auth when DEMO=1: ?demo-as=nyx (and &admin=on) picks who
// you are, kept in a cookie; ?demo-as= on its own logs you out. Headers a browser sends are
// dropped either way, as Caddy does.
func demoVisitor(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if q := r.URL.Query(); q.Has("demo-as") {
			as := ""
			if h := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(q.Get("demo-as")), "@")); demoHandleRE.MatchString(h) {
				as = h
				if q.Get("admin") == "on" {
					as += "." + evil.RoleAdmin
				}
			}
			http.SetCookie(w, &http.Cookie{Name: "demo_as", Value: as, Path: "/", HttpOnly: true, SameSite: http.SameSiteLaxMode})
			q.Del("demo-as")
			q.Del("admin")
			r.URL.RawQuery = q.Encode()
			http.Redirect(w, r, r.URL.RequestURI(), http.StatusSeeOther)
			return
		}
		r.Header.Del(evil.HeaderHandle)
		r.Header.Del(evil.HeaderRole)
		if c, err := r.Cookie("demo_as"); err == nil && c.Value != "" {
			handle, role, _ := strings.Cut(c.Value, ".")
			if role != evil.RoleAdmin {
				role = evil.RoleMember
			}
			r.Header.Set(evil.HeaderHandle, handle)
			r.Header.Set(evil.HeaderRole, role)
		}
		h.ServeHTTP(w, r)
	})
}
