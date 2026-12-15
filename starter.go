package main

import (
	"archive/zip"
	"bytes"
	"embed"
	"net/http"
	"time"
)

// The starter: a one-file personal site, its README and ship checklist, and a self-host
// folder (Caddy + a Cloudflare Tunnel in docker compose). Served one by one as plain text, and
// together as evil-website.zip.
//
//go:embed all:starter
var starterFS embed.FS

var starterFiles = []string{"index.html", "README.md", "SHIP_CHECKLIST.md", "self-host/compose.yml", "self-host/Caddyfile", "self-host/.env.example"}

const starterZip = "evil-website.zip"

// zipStarter packs the starter into an evil-website/ folder.
func zipStarter() ([]byte, error) {
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	when := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC) // fixed, so the zip is the same every time
	for _, name := range starterFiles {
		b, err := starterFS.ReadFile("starter/" + name)
		if err != nil {
			return nil, err
		}
		w, err := zw.CreateHeader(&zip.FileHeader{Name: "evil-website/" + name, Method: zip.Deflate, Modified: when})
		if err != nil {
			return nil, err
		}
		if _, err := w.Write(b); err != nil {
			return nil, err
		}
	}
	err := zw.Close()
	return buf.Bytes(), err
}

func (a *app) starterFile(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("file")
	if name == starterZip {
		w.Header().Set("Content-Type", "application/zip")
		w.Header().Set("Content-Disposition", `attachment; filename="`+starterZip+`"`)
		w.Write(a.zip)
		return
	}
	for _, f := range starterFiles {
		if f == name {
			b, _ := starterFS.ReadFile("starter/" + f)
			// Plain text, so index.html shows as code here instead of running on this origin.
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.Write(b)
			return
		}
	}
	a.notFound(w, r)
}

type startData struct {
	Zip                       string
	Index, Compose, Caddyfile string
}

func (a *app) start(w http.ResponseWriter, r *http.Request) {
	read := func(n string) string { b, _ := starterFS.ReadFile("starter/" + n); return string(b) }
	d := startData{starterZip, read("index.html"), read("self-host/compose.yml"), read("self-host/Caddyfile")}
	a.ui.Render(w, r, "start", a.page(r, "start here", "start here", d))
}
