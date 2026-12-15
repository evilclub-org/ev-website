# ev-website

The evil club's winter-break event at `evilclub.org/events/website/`: every member builds and
ships their own personal website. Open-ended, no ranking. Built on the
[kit](https://github.com/evilclub-org/kit), like every club app.

- **start here**: a guide with three ways to host (GitHub Pages, Vercel, your own server
  behind a Cloudflare Tunnel), a domain on Cloudflare for any of them, and a starter
  (`evil-website.zip`: a one-file personal site, README, ship checklist, and a `self-host/`
  folder with Caddy + cloudflared in docker compose).
- **send yours**: a member sends their live address and its public GitHub repo. One site per
  member; sending again replaces it.
- **gallery**: every shipped site, with a click-to-peek preview (sandboxed iframe, scripts only).
- **about**: the rules, counts, picks so far.
- **picks**: admins pick favourites on a site's page ("most evil"); each is sent to site as a
  placing and becomes an award once confirmed in admin → awards.

A site **ships** when it answers 200 over https (after redirects) and mentions `evilclub.org`
somewhere in the page: the same rule as site's ship-site quest. A site that isn't there yet is
kept, its owner sees what's missing, and the hourly check ships it when it's fixed. A shipped
site that stops answering stays in the gallery, marked "not answering", until its owner fixes
or removes it.

## Try it

```bash
DEMO=1 BASE_PATH=/events/website DATA_DIR=$(mktemp -d) PORT=8099 go run .
```

Open <http://localhost:8099/events/website/>. With `DEMO=1` the login link lets you pick a
handle (and admin); it starts empty. Checks are real: they fetch the address you send and ask
GitHub about the repo.

```bash
go test -race ./...
```

Tests use a fake GitHub, a fake https server standing in for members' sites, and a fake site,
all in-process; data goes to temp folders.

## Settings

| env | default | what |
|---|---|---|
| `BASE_PATH` | `/events/website` | where Caddy routes the event |
| `DATA_DIR` | `data` (`/data` in the image) | where `website.db` lives |
| `PORT` | `8080` | |
| `EVENT_KEY` | — | from site's admin → events, shown once. Without it picks stay here |
| `SITE_HOOK` | `http://site:8080` | site inside the network |
| `GITHUB_TOKEN` | — | optional, no scopes needed: lifts GitHub's limit from 60 to 5000 lookups an hour |
| `GITHUB_API` | `https://api.github.com` | |
| `DEMO` | — | `1`: no Caddy in front, pick who you are |

## How it talks to the outside

- **Members' sites:** one GET of the exact address they sent, when they send it, when they
  press "check again" (at most every 30 s), and about once an hour after. 2 MB read at most,
  5 redirects, 20 s. Requests only go to public internet addresses: the dialer refuses
  private, loopback and link-local ones, so an address can't reach anything on the club's
  network. User-Agent names the event.
- **GitHub:** `GET /repos/<owner>/<name>` when a site is sent. Not found or private → the form
  says so. Rate-limited or down → the site is accepted anyway.
- **site:** answers `GET /_event/entries` (shipped, not hidden sites, for portfolios) and gets
  `POST /_site/report` with `X-Event-Key` for picks. Caddy keeps `/_event/*` and `/_site/*`
  off the internet.

## Data

`website.db` (SQLite, in `DATA_DIR`): `sites` (one per handle: address, repo, host, the
member's one-liner, the page's title and description, last check, when it shipped, hidden) and
`picks`. No emails. The infra backup container copies it hourly.

## Files

| file | what |
|---|---|
| `main.go` | settings, routes, security headers |
| `pages.go` | gallery, sending, a site's page, hide/remove, picks, about |
| `check.go` | the live check, GitHub lookup, address parsing, the public-only HTTP client |
| `club.go` | hourly checks, picks to site, `/_event/entries` |
| `store.go` | the SQLite schema and queries |
| `starter.go`, `starter/` | the starter, served as files and as `evil-website.zip` |
| `demo.go` | `DEMO=1` visitor picker |
| `templates/`, `static/` | pages, `website.css`, `website.js` (peek previews) |
