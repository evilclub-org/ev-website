package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"time"
)

// upkeep looks at every site about once an hour, and sends new picks to site every few
// minutes, or right away when an admin picks one. One loop, so nothing is sent twice at once.
func (a *app) upkeep() {
	for {
		a.checkAll(context.Background(), 55*time.Minute)
		if err := a.reportPicks(); err != nil {
			log.Printf("picks: %v", err)
		}
		select {
		case <-a.wake:
		case <-time.After(10 * time.Minute):
		}
	}
}

// nudge wakes upkeep; a wake already waiting is enough.
func (a *app) nudge() {
	select {
	case a.wake <- struct{}{}:
	default:
	}
}

// checkAll looks again at every site not checked within the last `every`.
func (a *app) checkAll(ctx context.Context, every time.Duration) {
	list, err := a.db.all()
	if err != nil {
		log.Printf("checks: %v", err)
		return
	}
	for _, s := range list {
		if a.db.now().Sub(s.Checked) < every {
			if s.State == "live" && s.Shot.IsZero() {
				a.queueShot(s.Handle, s.URL) // up, but no picture yet (just started, or new)
			}
			continue
		}
		c := a.checkLive(ctx, s.URL)
		if err := a.db.checked(s.Handle, s.URL, c); err != nil {
			log.Printf("checks: @%s: %v", s.Handle, err)
		}
		if c.State != s.State {
			log.Printf("checks: @%s's site went from %s to %s", s.Handle, s.State, c.State)
		}
		// a fresh picture once a day, or when it came back up
		if c.State == "live" && (a.db.now().Sub(s.Shot) > 23*time.Hour || s.State != "live") {
			a.queueShot(s.Handle, s.URL)
		}
	}
}

// queueShot asks for a screenshot soon; a full queue just skips it until the next round.
func (a *app) queueShot(handle, url string) {
	if a.shotURL == "" {
		return
	}
	select {
	case a.shots <- [2]string{handle, url}:
	default:
	}
}

// shooter takes the queued screenshots, one after another.
func (a *app) shooter() {
	for job := range a.shots {
		a.takeShot(context.Background(), job[0], job[1])
	}
}

// reportPicks sends site the picks it hasn't had yet. site skips repeats, and an admin
// confirms each one in admin → awards before it shows on a portfolio.
func (a *app) reportPicks() error {
	if a.key == "" {
		return nil // newApp said so in the log
	}
	list, err := a.db.picks(true)
	if err != nil || len(list) == 0 {
		return err
	}
	type placing struct {
		Handle string `json:"handle"`
		Title  string `json:"title"`
		Note   string `json:"note"`
	}
	out := []placing{}
	for _, p := range list {
		out = append(out, placing{p.Handle, p.Title, p.Note})
	}
	if err := a.ask("/_site/report", map[string]any{"placings": out}, nil); err != nil {
		return err
	}
	return a.db.reported(list)
}

func (a *app) ask(path string, body, out any) error {
	raw, _ := json.Marshal(body)
	req, err := http.NewRequest(http.MethodPost, a.site+path, bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Event-Key", a.key)
	res, err := a.web.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("%s: %s", path, res.Status)
	}
	if out == nil {
		return nil
	}
	return json.NewDecoder(io.LimitReader(res.Body, 4<<20)).Decode(out)
}

// entries is what site shows on members' portfolios: their shipped site, with any picks.
//
//	GET /_event/entries → [{"handle": "nyx", "title": "nyx's corner", "note": "shipped · most evil", "url": "/events/website/s/nyx"}]
func (a *app) entries(w http.ResponseWriter, r *http.Request) {
	list, err := a.db.gallery("", false)
	if err != nil {
		a.fail(w, r, err)
		return
	}
	type entry struct {
		Handle string `json:"handle"`
		Title  string `json:"title"`
		Note   string `json:"note"`
		URL    string `json:"url"`
	}
	out := []entry{}
	for _, s := range list {
		note := "shipped " + s.Shipped.Format("Jan 2006")
		for _, p := range s.Picks {
			note += " · " + p.Title
		}
		out = append(out, entry{Handle: s.Handle, Title: s.Name(), Note: note, URL: a.base + "/s/" + s.Handle})
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(out)
}
