package main

import (
	"bufio"
	"bytes"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"
)

// fakeChrome speaks just enough DevTools: /json/version, then a WebSocket that answers the
// commands screenshot sends and fires Page.loadEventFired after Page.navigate.
func fakeChrome(t *testing.T, picture []byte, navigated *string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Host != "localhost" {
			http.Error(w, "Host header is specified and is not an IP address or localhost", 500)
			return
		}
		if r.URL.Path == "/json/version" {
			io.WriteString(w, `{"webSocketDebuggerUrl":"ws://localhost/devtools/browser/abc"}`)
			return
		}
		sum := sha1.Sum([]byte(r.Header.Get("Sec-WebSocket-Key") + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
		c, rw, _ := w.(http.Hijacker).Hijack()
		defer c.Close()
		rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: " + base64.StdEncoding.EncodeToString(sum[:]) + "\r\n\r\n")
		rw.Flush()
		send := func(v any) {
			b, _ := json.Marshal(v)
			h := []byte{0x81}
			if len(b) < 126 {
				h = append(h, byte(len(b)))
			} else if len(b) < 1<<16 {
				h = append(h, 126, byte(len(b)>>8), byte(len(b)))
			} else {
				h = append(h, 127)
				h = binary.BigEndian.AppendUint64(h, uint64(len(b)))
			}
			rw.Write(append(h, b...))
			rw.Flush()
		}
		br := bufio.NewReader(rw)
		for {
			var h [2]byte
			if _, err := io.ReadFull(br, h[:]); err != nil {
				return
			}
			if h[1]&0x80 == 0 {
				t.Error("client frames must be masked")
				return
			}
			n := int(h[1] & 0x7f)
			if n == 126 {
				var b [2]byte
				io.ReadFull(br, b[:])
				n = int(binary.BigEndian.Uint16(b[:]))
			}
			var mask [4]byte
			io.ReadFull(br, mask[:])
			p := make([]byte, n)
			io.ReadFull(br, p)
			for i := range p {
				p[i] ^= mask[i%4]
			}
			var m struct {
				ID     int64
				Method string
				Params map[string]any
			}
			json.Unmarshal(p, &m)
			result := map[string]any{}
			switch m.Method {
			case "Target.createBrowserContext":
				result["browserContextId"] = "ctx"
			case "Target.createTarget":
				result["targetId"] = "tab"
			case "Target.attachToTarget":
				result["sessionId"] = "sess"
			case "Page.navigate":
				*navigated, _ = m.Params["url"].(string)
				send(map[string]any{"id": m.ID, "result": result})
				send(map[string]any{"method": "Page.loadEventFired", "sessionId": "sess", "params": map[string]any{}})
				continue
			case "Page.captureScreenshot":
				result["data"] = base64.StdEncoding.EncodeToString(picture)
			}
			send(map[string]any{"id": m.ID, "result": result})
		}
	}))
}

func TestScreenshot(t *testing.T) {
	a, wd := newWorld(t)
	h := a.routes()
	wd.setPage("/", goodPage)
	picture := bytes.Repeat([]byte("jpeg"), 40000) // 160 KB: the 64-bit length frame
	navigated := ""
	chrome := fakeChrome(t, picture, &navigated)
	defer chrome.Close()
	a.shotURL = chrome.URL

	send(h, "nyx", "https://nyx.example.com/", "nyx/site", "own")
	if w := do(h, "GET", "/quests/website/s/nyx/shot.jpg", "", nil); w.Code != 404 {
		t.Fatalf("no screenshot yet: %d", w.Code)
	}
	select {
	case job := <-a.shots: // sending it queued a screenshot
		a.takeShot(t.Context(), job[0], job[1])
	default:
		t.Fatal("sending a live site should queue a screenshot")
	}
	if navigated != "https://nyx.example.com/" {
		t.Fatalf("chrome went to %q", navigated)
	}
	w := do(h, "GET", "/quests/website/s/nyx/shot.jpg", "", nil)
	if w.Code != 200 || !bytes.Equal(w.Body.Bytes(), picture) || w.Header().Get("Content-Type") != "image/jpeg" {
		t.Fatalf("shot: %d, %d bytes", w.Code, w.Body.Len())
	}
	if b := do(h, "GET", "/quests/website/", "", nil).Body.String(); !strings.Contains(b, "/s/nyx/shot.jpg?v=") || !strings.Contains(b, "▶ live") {
		t.Fatal("the card should show the screenshot, and a live peek for a framable site")
	}

	// a live site with no picture gets one at the next round, even if it was checked just now
	a.db.db.Exec(`UPDATE sites SET shot = NULL`)
	a.checkAll(t.Context(), time.Hour)
	if len(a.shots) != 1 {
		t.Fatalf("queued %d screenshots, want 1", len(a.shots))
	}
	<-a.shots

	// a new address drops the old picture; removing the site deletes it
	send(h, "nyx", "https://nyx.example.com/other/", "nyx/site", "own")
	if w := do(h, "GET", "/quests/website/s/nyx/shot.jpg", "nyx", nil); w.Code != 404 {
		t.Fatalf("old picture for a new address: %d", w.Code)
	}
	do(h, "POST", "/quests/website/s/nyx/remove", "nyx", url.Values{})
	if _, err := os.Stat(a.shotPath("nyx")); !os.IsNotExist(err) {
		t.Fatalf("removed site's picture: %v", err)
	}
}
