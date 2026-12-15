package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"regexp"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"
)

// Members give us addresses and we fetch them. Those requests go through outside, which only
// dials public internet addresses: a member's URL can't reach site, auth or anything else on
// the club's network. (The same guard as site's feeds.)
var outside = &http.Client{
	Timeout: 20 * time.Second,
	Transport: &http.Transport{
		Proxy: nil,
		DialContext: (&net.Dialer{Timeout: 5 * time.Second, Control: func(_, address string, _ syscall.RawConn) error {
			ap, err := netip.ParseAddrPort(address)
			if err != nil || !public(ap.Addr()) {
				return errNotPublic
			}
			return nil
		}}).DialContext,
		TLSHandshakeTimeout:   5 * time.Second,
		ResponseHeaderTimeout: 10 * time.Second,
		MaxIdleConns:          10,
	},
	CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) >= 5 {
			return errors.New("too many redirects")
		}
		return nil
	},
}

var errNotPublic = errors.New("not a public address")

func public(ip netip.Addr) bool {
	ip = ip.Unmap()
	return ip.IsGlobalUnicast() && !ip.IsPrivate() && !ip.IsLoopback() && !ip.IsLinkLocalUnicast() &&
		!netip.MustParsePrefix("100.64.0.0/10").Contains(ip) && !netip.MustParsePrefix("fc00::/7").Contains(ip)
}

const userAgent = "evilclub.org website event (checks members' sites; https://evilclub.org/events/website/about)"

// check is one look at a site.
type check struct {
	State    string // live | down
	Problem  string // in words, for its owner; "" when live
	Title    string
	About    string
	Linked   bool // mentions evilclub.org (site's ship-site quest wants it; we don't)
	Framable bool // other pages may show it in a frame
}

// checkLive fetches the page once. Live means: it answers 200 over https, after any redirects.
func (a *app) checkLive(ctx context.Context, raw string) check {
	ctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, raw, nil)
	if err != nil {
		return check{State: "down", Problem: "that isn't a web address"}
	}
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Accept", "text/html,*/*;q=0.5")
	res, err := a.out.Do(req)
	if err != nil {
		return check{State: "down", Problem: reachProblem(err)}
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		p := "it answered " + res.Status
		if res.StatusCode == http.StatusNotFound {
			p += ". A new GitHub Pages or Vercel site can take a few minutes; also check the address."
		}
		return check{State: "down", Problem: p}
	}
	if res.Request.URL.Scheme != "https" {
		return check{State: "down", Problem: "it ended up on plain http. Turn on https (GitHub Pages: Settings → Pages → Enforce HTTPS)."}
	}
	b, _ := io.ReadAll(io.LimitReader(res.Body, 2<<20))
	page := string(b)
	return check{State: "live", Title: pageTitle(page), About: pageAbout(page),
		Linked: strings.Contains(strings.ToLower(page), "evilclub.org"), Framable: framable(res.Header)}
}

// framable: no X-Frame-Options, and no frame-ancestors that would keep this event out.
func framable(h http.Header) bool {
	if h.Get("X-Frame-Options") != "" {
		return false
	}
	for _, csp := range h.Values("Content-Security-Policy") {
		for _, d := range strings.Split(csp, ";") {
			f := strings.Fields(strings.ToLower(d))
			if len(f) == 0 || f[0] != "frame-ancestors" {
				continue
			}
			ok := false
			for _, src := range f[1:] {
				if src == "*" || src == "https:" || strings.Contains(src, "evilclub.org") {
					ok = true
				}
			}
			if !ok {
				return false
			}
		}
	}
	return true
}

func reachProblem(err error) string {
	var dns *net.DNSError
	switch {
	case errors.Is(err, errNotPublic):
		return "that address isn't on the public internet"
	case errors.As(err, &dns):
		return "that domain doesn't point anywhere (yet?). New domains can take a while."
	case errors.Is(err, context.DeadlineExceeded) || os.IsTimeout(err):
		return "it took too long to answer"
	case strings.Contains(err.Error(), "certificate") || strings.Contains(err.Error(), "tls"):
		return "its https certificate isn't valid (yet?). A new custom domain can take a while to get one."
	}
	return "it didn't answer"
}

var (
	titleRE = regexp.MustCompile(`(?is)<title[^>]*>(.*?)</title>`)
	metaRE  = regexp.MustCompile(`(?is)<meta\s[^>]*>`)
	attrRE  = regexp.MustCompile(`(?is)([a-z:-]+)\s*=\s*(?:"([^"]*)"|'([^']*)')`)
	spaceRE = regexp.MustCompile(`\s+`)
)

func pageTitle(page string) string {
	m := titleRE.FindStringSubmatch(page)
	if m == nil {
		return ""
	}
	return clean(m[1], 80)
}

// pageAbout is the page's description: <meta name="description">, else og:description.
func pageAbout(page string) string {
	found := map[string]string{}
	for _, tag := range metaRE.FindAllString(page, 50) {
		attrs := map[string]string{}
		for _, m := range attrRE.FindAllStringSubmatch(tag, -1) {
			attrs[strings.ToLower(m[1])] = m[2] + m[3]
		}
		key := strings.ToLower(attrs["name"] + attrs["property"])
		if key == "description" || key == "og:description" {
			found[key] = attrs["content"]
		}
	}
	if d := clean(found["description"], 200); d != "" {
		return d
	}
	return clean(found["og:description"], 200)
}

// clean unescapes HTML, folds whitespace and cuts at n characters.
func clean(s string, n int) string {
	s = strings.TrimSpace(spaceRE.ReplaceAllString(html.UnescapeString(s), " "))
	if utf8.RuneCountInString(s) > n {
		s = strings.TrimSpace(string([]rune(s)[:n-1])) + "…"
	}
	return s
}

// ---- GitHub

var repoPartRE = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,100}$`)

// parseRepo reads "https://github.com/nyx/site", "github.com/nyx/site/tree/main" or "nyx/site"
// into "nyx/site".
func parseRepo(raw string) (string, bool) {
	s := strings.TrimSpace(raw)
	s = strings.TrimPrefix(strings.TrimPrefix(s, "https://"), "http://")
	s = strings.TrimPrefix(s, "www.")
	s = strings.TrimPrefix(s, "github.com/")
	parts := strings.Split(strings.Trim(s, "/"), "/")
	if len(parts) < 2 {
		return "", false
	}
	owner, name := parts[0], strings.TrimSuffix(parts[1], ".git")
	if strings.Contains(owner, ".") || !repoPartRE.MatchString(owner) || !repoPartRE.MatchString(name) || name == "." || name == ".." {
		return "", false
	}
	return owner + "/" + name, true
}

// repoAnswer is what GitHub says about a repo.
type repoAnswer struct {
	Repo  string // owner/name as GitHub spells it
	About string // its description
}

// errRepo is a problem with the repo itself, to show in the form.
type errRepo string

func (e errRepo) Error() string { return string(e) }

// checkRepo asks GitHub that the repo exists and is public. If GitHub can't answer (rate
// limit, outage), it returns the repo as given and no error: the site still counts, and the
// next send checks again.
func (a *app) checkRepo(ctx context.Context, repo string) (repoAnswer, error) {
	ans := repoAnswer{Repo: repo}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.gh+"/repos/"+repo, nil)
	if err != nil {
		return ans, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", userAgent)
	if a.ghToken != "" {
		req.Header.Set("Authorization", "Bearer "+a.ghToken)
	}
	res, err := a.out.Do(req)
	if err != nil {
		return ans, nil
	}
	defer res.Body.Close()
	switch res.StatusCode {
	case http.StatusOK:
	case http.StatusNotFound:
		return ans, errRepo(fmt.Sprintf("GitHub has no public repo %s. Check the spelling, and that it's public (Settings → General → Danger Zone → Change visibility).", repo))
	default:
		return ans, nil
	}
	var got struct {
		FullName    string  `json:"full_name"`
		Private     bool    `json:"private"`
		Description *string `json:"description"`
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&got); err != nil {
		return ans, nil
	}
	if got.Private {
		return ans, errRepo("that repo is private. Make it public so others can see how you built it (Settings → General → Danger Zone → Change visibility).")
	}
	if r, ok := parseRepo(got.FullName); ok {
		ans.Repo = r
	}
	if got.Description != nil {
		ans.About = clean(*got.Description, 200)
	}
	return ans, nil
}

// parseLive checks a site address before fetching it: https, a real host name, no login part.
func parseLive(raw string) (*url.URL, string) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil, "the address people visit, starting with https://"
	}
	if !strings.Contains(s, "://") {
		s = "https://" + s
	}
	u, err := url.Parse(s)
	switch {
	case err != nil || u.Host == "" || len(s) > 300:
		return nil, "that isn't a web address"
	case u.Scheme != "https":
		return nil, "it has to be https://. GitHub Pages, Vercel and Cloudflare all give you https for free."
	case u.User != nil:
		return nil, "no user name or password in the address, please"
	case !strings.Contains(u.Hostname(), "."):
		return nil, "that isn't a public address"
	}
	if _, err := netip.ParseAddr(u.Hostname()); err == nil {
		return nil, "use the site's name, not an IP address"
	}
	u.Fragment = ""
	if u.Path == "" {
		u.Path = "/"
	}
	return u, ""
}
