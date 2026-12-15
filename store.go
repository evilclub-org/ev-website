package main

import (
	"database/sql"
	"errors"
	"net/url"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

// One site per member: sending it again replaces it. A site is in the gallery once it has
// shipped (answered over https), and stays there if it goes down later, marked as such, until
// its owner fixes or removes it. Linking to evilclub.org is optional: site's ship-site quest
// asks for it, the gallery doesn't.
const schema = `
CREATE TABLE IF NOT EXISTS sites (
  handle   TEXT PRIMARY KEY COLLATE NOCASE,
  url      TEXT NOT NULL,                 -- the live page, https
  repo     TEXT NOT NULL,                 -- owner/name on GitHub
  host     TEXT NOT NULL,                 -- pages | vercel | own | other
  note     TEXT NOT NULL DEFAULT '',      -- the member's own one-liner
  title    TEXT NOT NULL DEFAULT '',      -- the page's <title>
  about    TEXT NOT NULL DEFAULT '',      -- its meta description, else the repo's
  state    TEXT NOT NULL,                 -- live | down
  problem  TEXT NOT NULL DEFAULT '',      -- what the last check found wrong, in words
  since    INTEGER NOT NULL,              -- state unchanged since
  checked  INTEGER NOT NULL,
  shipped  INTEGER,                       -- first time it was live; NULL = not yet
  hidden   TEXT NOT NULL DEFAULT '',      -- '' | owner | admin
  at       INTEGER NOT NULL,              -- sent (or last sent again)
  linked   INTEGER NOT NULL DEFAULT 0,    -- the page mentions evilclub.org
  framable INTEGER NOT NULL DEFAULT 0,    -- it lets other pages show it in a frame
  shot     INTEGER                        -- when its screenshot was taken; NULL = none yet
);
CREATE TABLE IF NOT EXISTS picks (       -- admins' picks; each becomes an award once site has it
  id       INTEGER PRIMARY KEY,
  handle   TEXT NOT NULL COLLATE NOCASE,
  title    TEXT NOT NULL,                 -- "most evil", "best built"
  note     TEXT NOT NULL DEFAULT '',
  reported INTEGER NOT NULL DEFAULT 0,
  at       INTEGER NOT NULL,
  UNIQUE (handle, title)
);
`

type store struct {
	db  *sql.DB
	now func() time.Time
}

func openStore(path string) (*store, error) {
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, err
	}
	if err := migrate(db); err != nil {
		db.Close()
		return nil, err
	}
	return &store{db: db, now: time.Now}, nil
}

// migrate brings a database from before the link to evilclub.org became optional: it gains
// linked, framable and shot, and a site that was up without the link ships.
func migrate(db *sql.DB) error {
	has := map[string]bool{}
	rows, err := db.Query(`SELECT name FROM pragma_table_info('sites')`)
	if err != nil {
		return err
	}
	for rows.Next() {
		var n string
		rows.Scan(&n)
		has[n] = true
	}
	rows.Close()
	if has["linked"] {
		return nil
	}
	for _, q := range []string{
		`ALTER TABLE sites ADD COLUMN linked INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE sites ADD COLUMN framable INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE sites ADD COLUMN shot INTEGER`,
		`UPDATE sites SET linked = 1 WHERE state = 'live'`,
		`UPDATE sites SET state = 'live', problem = '', shipped = coalesce(shipped, checked) WHERE state = 'nolink'`,
	} {
		if _, err := db.Exec(q); err != nil {
			return err
		}
	}
	return nil
}

type site struct {
	Handle, URL, Repo, Host string
	Note, Title, About      string
	State, Problem          string
	Since, Checked          time.Time
	Shipped                 time.Time // zero = not yet
	Hidden                  string
	At                      time.Time
	Linked, Framable        bool
	Shot                    time.Time // zero = no screenshot yet
	Picks                   []pick
}

// Name is what the site is called: its title, else its address.
func (s site) Name() string {
	if s.Title != "" {
		return s.Title
	}
	return s.Domain()
}

// Domain is the address without https:// and a trailing slash: "nyx.github.io/home".
func (s site) Domain() string {
	return strings.TrimSuffix(strings.TrimPrefix(s.URL, "https://"), "/")
}

// Blurb is the one-liner the member wrote, else what the page says about itself.
func (s site) Blurb() string {
	if s.Note != "" {
		return s.Note
	}
	return s.About
}

// RepoURL is the repo on GitHub.
func (s site) RepoURL() string { return "https://github.com/" + s.Repo }

// HostName says where it lives, in words.
func (s site) HostName() string { return hostNames[s.Host] }

var hostNames = map[string]string{"pages": "GitHub Pages", "vercel": "Vercel", "own": "their own server", "other": "somewhere else"}

func (s site) Mine(handle string) bool { return handle != "" && strings.EqualFold(s.Handle, handle) }

func (s site) IsShipped() bool { return !s.Shipped.IsZero() }

// StateWord is the last check, in words; DotKind colours its light (kit's k-dot-*).
func (s site) StateWord() string {
	if s.State == "live" {
		return "live"
	}
	return "not answering"
}

func (s site) DotKind() string {
	if s.State == "live" {
		return "up"
	}
	return "down"
}

// ShotV changes when the screenshot does, so browsers fetch the new one.
func (s site) ShotV() int64 { return s.Shot.Unix() }

const siteCols = `handle, url, repo, host, note, title, about, state, problem, since, checked, shipped, hidden, at, linked, framable, shot`

func scanSite(row interface{ Scan(...any) error }) (site, error) {
	var s site
	var since, checked, at int64
	var shipped, shot sql.NullInt64
	err := row.Scan(&s.Handle, &s.URL, &s.Repo, &s.Host, &s.Note, &s.Title, &s.About, &s.State, &s.Problem,
		&since, &checked, &shipped, &s.Hidden, &at, &s.Linked, &s.Framable, &shot)
	s.Since, s.Checked, s.At = time.Unix(since, 0), time.Unix(checked, 0), time.Unix(at, 0)
	if shipped.Valid {
		s.Shipped = time.Unix(shipped.Int64, 0)
	}
	if shot.Valid {
		s.Shot = time.Unix(shot.Int64, 0)
	}
	return s, err
}

// gallery is every shipped site, newest first, with its picks. Hidden ones only for admins,
// and for their owner.
func (s *store) gallery(viewer string, admin bool) ([]site, error) {
	rows, err := s.db.Query(`SELECT `+siteCols+` FROM sites
		WHERE shipped IS NOT NULL AND (hidden = '' OR ? OR handle = ?)
		ORDER BY shipped DESC`, admin, viewer)
	if err != nil {
		return nil, err
	}
	list := []site{}
	for rows.Next() {
		x, err := scanSite(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		list = append(list, x)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	picks, err := s.picks(false)
	if err != nil {
		return nil, err
	}
	by := map[string][]pick{}
	for _, p := range picks {
		by[strings.ToLower(p.Handle)] = append(by[strings.ToLower(p.Handle)], p)
	}
	for i := range list {
		list[i].Picks = by[strings.ToLower(list[i].Handle)]
	}
	return list, nil
}

// all is every site, shipped or not, for the hourly checks.
func (s *store) all() ([]site, error) {
	rows, err := s.db.Query(`SELECT ` + siteCols + ` FROM sites ORDER BY checked`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []site{}
	for rows.Next() {
		x, err := scanSite(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, x)
	}
	return out, rows.Err()
}

func (s *store) site(handle string) (*site, error) {
	x, err := scanSite(s.db.QueryRow(`SELECT `+siteCols+` FROM sites WHERE handle = ?`, handle))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	all, err := s.picks(false)
	for _, p := range all {
		if strings.EqualFold(p.Handle, x.Handle) {
			x.Picks = append(x.Picks, p)
		}
	}
	return &x, err
}

// save stores a member's site as they sent it, with what the first check found. Sending a
// different address starts over: it ships again when that one is live. Same address keeps
// when it first shipped, and whether its owner hid it.
func (s *store) save(x site, c check) error {
	now := s.now().Unix()
	var shipped any
	if c.State == "live" {
		shipped = now
	}
	_, err := s.db.Exec(`INSERT INTO sites (`+siteCols+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, '', ?, ?, ?, NULL)
		ON CONFLICT (handle) DO UPDATE SET
		  shot = CASE WHEN sites.url = excluded.url THEN sites.shot ELSE NULL END,
		  linked = excluded.linked, framable = excluded.framable,
		  shipped = CASE WHEN sites.url = excluded.url THEN coalesce(sites.shipped, excluded.shipped) ELSE excluded.shipped END,
		  since = CASE WHEN sites.state = excluded.state AND sites.url = excluded.url THEN sites.since ELSE excluded.since END,
		  hidden = CASE WHEN sites.hidden = 'admin' THEN 'admin' WHEN sites.url = excluded.url THEN sites.hidden ELSE '' END,
		  url = excluded.url, repo = excluded.repo, host = excluded.host, note = excluded.note, title = excluded.title,
		  about = excluded.about, state = excluded.state, problem = excluded.problem, checked = excluded.checked, at = excluded.at`,
		x.Handle, x.URL, x.Repo, x.Host, x.Note, c.Title, c.About, c.State, c.Problem, now, now, shipped, now, c.Linked, c.Framable)
	return err
}

// checked records a later look at the same site. The title and description follow the page,
// but a page that stopped answering keeps the last ones it had.
func (s *store) checked(handle, url string, c check) error {
	now := s.now().Unix()
	_, err := s.db.Exec(`UPDATE sites SET
		  since = CASE WHEN state = ? THEN since ELSE ? END,
		  shipped = CASE WHEN ? = 'live' THEN coalesce(shipped, ?) ELSE shipped END,
		  title = CASE WHEN ? = 'down' THEN title ELSE ? END,
		  about = CASE WHEN ? = 'down' OR ? = '' THEN about ELSE ? END,
		  linked = CASE WHEN ? = 'down' THEN linked ELSE ? END,
		  framable = CASE WHEN ? = 'down' THEN framable ELSE ? END,
		  state = ?, problem = ?, checked = ?
		WHERE handle = ? AND url = ?`,
		c.State, now, c.State, now, c.State, c.Title, c.State, c.About, c.About,
		c.State, c.Linked, c.State, c.Framable, c.State, c.Problem, now, handle, url)
	return err
}

// setShot records a new screenshot of the site at url (a site sent again meanwhile keeps none).
func (s *store) setShot(handle, url string) error {
	_, err := s.db.Exec(`UPDATE sites SET shot = ? WHERE handle = ? AND url = ?`, s.now().Unix(), handle, url)
	return err
}

func (s *store) setHidden(handle, who string) error {
	_, err := s.db.Exec(`UPDATE sites SET hidden = ? WHERE handle = ?`, who, handle)
	return err
}

// remove takes a site out, with its picks that site hasn't heard of yet. Awards site already
// has stay there; an admin removes those in site.
func (s *store) remove(handle string) error {
	return s.tx(func(tx *sql.Tx) error {
		if _, err := tx.Exec(`DELETE FROM sites WHERE handle = ?`, handle); err != nil {
			return err
		}
		_, err := tx.Exec(`DELETE FROM picks WHERE handle = ? AND reported = 0`, handle)
		return err
	})
}

type pick struct {
	ID       int64
	Handle   string
	Title    string
	Note     string
	Reported bool
}

func (s *store) picks(onlyNew bool) ([]pick, error) {
	rows, err := s.db.Query(`SELECT id, handle, title, note, reported FROM picks WHERE NOT ? OR reported = 0 ORDER BY id`, onlyNew)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []pick{}
	for rows.Next() {
		var p pick
		if err := rows.Scan(&p.ID, &p.Handle, &p.Title, &p.Note, &p.Reported); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

func (s *store) addPick(p pick) error {
	_, err := s.db.Exec(`INSERT OR IGNORE INTO picks (handle, title, note, at) VALUES (?, ?, ?, ?)`, p.Handle, p.Title, p.Note, s.now().Unix())
	return err
}

func (s *store) removePick(handle string, id int64) error {
	_, err := s.db.Exec(`DELETE FROM picks WHERE id = ? AND handle = ?`, id, handle)
	return err
}

func (s *store) reported(list []pick) error {
	for _, p := range list {
		if _, err := s.db.Exec(`UPDATE picks SET reported = 1 WHERE id = ?`, p.ID); err != nil {
			return err
		}
	}
	return nil
}

// counts: sites shipped, and how many of those answer right now.
func (s *store) counts() (shipped, live int) {
	s.db.QueryRow(`SELECT count(*), coalesce(sum(state = 'live'), 0) FROM sites WHERE shipped IS NOT NULL AND hidden = ''`).Scan(&shipped, &live)
	return
}

func (s *store) tx(fn func(*sql.Tx) error) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		tx.Rollback()
		return err
	}
	return tx.Commit()
}

// hostOf guesses where a site lives from its address; "" when the address doesn't say.
func hostOf(u *url.URL) string {
	h := strings.ToLower(u.Hostname())
	switch {
	case strings.HasSuffix(h, ".github.io"):
		return "pages"
	case strings.HasSuffix(h, ".vercel.app"):
		return "vercel"
	}
	return ""
}
