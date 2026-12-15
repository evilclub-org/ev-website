package main

// Screenshots. Many sites refuse to be shown in a frame (X-Frame-Options, frame-ancestors), so
// the gallery shows a picture of each one instead, taken by a headless Chromium in its own
// container ("shot"). That container sits on an internal Docker network with no way out except
// the proxy below, which runs here and only dials public internet addresses: whatever a
// member's page asks for, Chrome can't reach site, auth, norway or anything else on the LAN.
//
// We drive Chrome over its DevTools protocol: one WebSocket, a handful of JSON commands.

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const shotW, shotH = 1280, 800

// ---- the proxy Chrome browses through

// proxy is an HTTP proxy for Chrome: CONNECT for https, plain requests for http. Ports 80
// and 443 only, public addresses only (outside's dialer refuses the rest).
func proxy() http.Handler {
	dial := outside.Transport.(*http.Transport).DialContext
	plain := &http.Transport{Proxy: nil, DialContext: dial, ResponseHeaderTimeout: 15 * time.Second}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodConnect {
			_, port, err := net.SplitHostPort(r.Host)
			if err != nil || port != "443" {
				http.Error(w, "https on 443 only", http.StatusForbidden)
				return
			}
			ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
			up, err := dial(ctx, "tcp", r.Host)
			cancel()
			if err != nil {
				http.Error(w, "can't reach it", http.StatusBadGateway)
				return
			}
			hj, ok := w.(http.Hijacker)
			if !ok {
				up.Close()
				return
			}
			down, buf, err := hj.Hijack()
			if err != nil {
				up.Close()
				return
			}
			down.Write([]byte("HTTP/1.1 200 Connection established\r\n\r\n"))
			deadline := time.Now().Add(2 * time.Minute)
			up.SetDeadline(deadline)
			down.SetDeadline(deadline)
			go func() { io.Copy(up, buf); up.Close() }()
			io.Copy(down, up)
			down.Close()
			return
		}
		if r.URL.Scheme != "http" || r.URL.Port() != "" && r.URL.Port() != "80" {
			http.Error(w, "http on 80 only", http.StatusForbidden)
			return
		}
		r.RequestURI = ""
		r.Header.Del("Proxy-Connection")
		res, err := plain.RoundTrip(r)
		if err != nil {
			http.Error(w, "can't reach it", http.StatusBadGateway)
			return
		}
		defer res.Body.Close()
		for k, v := range res.Header {
			w.Header()[k] = v
		}
		w.WriteHeader(res.StatusCode)
		io.Copy(w, io.LimitReader(res.Body, 20<<20))
	})
}

// ---- a minimal WebSocket client (RFC 6455): enough for DevTools

type wsConn struct {
	c  net.Conn
	br *bufio.Reader
	mu sync.Mutex // writes
}

func wsDial(ctx context.Context, raw string) (*wsConn, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "ws" {
		return nil, fmt.Errorf("bad devtools address %q", raw)
	}
	c, err := (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, "tcp", u.Host)
	if err != nil {
		return nil, err
	}
	k := make([]byte, 16)
	rand.Read(k)
	key := base64.StdEncoding.EncodeToString(k)
	// Chrome only takes DevTools connections that say they're for localhost
	fmt.Fprintf(c, "GET %s HTTP/1.1\r\nHost: localhost\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: %s\r\nSec-WebSocket-Version: 13\r\n\r\n", u.RequestURI(), key)
	br := bufio.NewReader(c)
	res, err := http.ReadResponse(br, nil)
	if err != nil {
		c.Close()
		return nil, err
	}
	res.Body.Close()
	sum := sha1.Sum([]byte(key + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
	if res.StatusCode != http.StatusSwitchingProtocols || res.Header.Get("Sec-WebSocket-Accept") != base64.StdEncoding.EncodeToString(sum[:]) {
		c.Close()
		return nil, fmt.Errorf("devtools refused the websocket: %s", res.Status)
	}
	return &wsConn{c: c, br: br}, nil
}

// write sends one masked frame (clients must mask).
func (w *wsConn) write(op byte, p []byte) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	h := []byte{0x80 | op}
	switch n := len(p); {
	case n < 126:
		h = append(h, 0x80|byte(n))
	case n < 1<<16:
		h = append(h, 0x80|126, byte(n>>8), byte(n))
	default:
		h = append(h, 0x80|127)
		h = binary.BigEndian.AppendUint64(h, uint64(n))
	}
	mask := make([]byte, 4)
	rand.Read(mask)
	h = append(h, mask...)
	body := make([]byte, len(p))
	for i := range p {
		body[i] = p[i] ^ mask[i%4]
	}
	_, err := w.c.Write(append(h, body...))
	return err
}

// read returns the next whole text message, answering pings on the way.
func (w *wsConn) read() ([]byte, error) {
	var msg []byte
	for {
		var h [2]byte
		if _, err := io.ReadFull(w.br, h[:]); err != nil {
			return nil, err
		}
		fin, op := h[0]&0x80 != 0, h[0]&0x0f
		n := uint64(h[1] & 0x7f)
		switch n {
		case 126:
			var b [2]byte
			if _, err := io.ReadFull(w.br, b[:]); err != nil {
				return nil, err
			}
			n = uint64(binary.BigEndian.Uint16(b[:]))
		case 127:
			var b [8]byte
			if _, err := io.ReadFull(w.br, b[:]); err != nil {
				return nil, err
			}
			n = binary.BigEndian.Uint64(b[:])
		}
		if n > 64<<20 {
			return nil, errors.New("devtools message too big")
		}
		p := make([]byte, n)
		if _, err := io.ReadFull(w.br, p); err != nil {
			return nil, err
		}
		switch op {
		case 0x8:
			return nil, io.EOF
		case 0x9:
			w.write(0xA, p)
			continue
		case 0xA:
			continue
		}
		msg = append(msg, p...)
		if fin {
			return msg, nil
		}
	}
}

func (w *wsConn) Close() error { return w.c.Close() }

// ---- DevTools

type cdp struct {
	ws      *wsConn
	mu      sync.Mutex
	next    int64
	waiting map[int64]chan cdpMsg
	events  chan cdpMsg
	done    chan struct{}
}

type cdpMsg struct {
	ID        int64           `json:"id"`
	Method    string          `json:"method"`
	SessionID string          `json:"sessionId"`
	Params    json.RawMessage `json:"params"`
	Result    json.RawMessage `json:"result"`
	Error     *struct {
		Message string `json:"message"`
	} `json:"error"`
}

func newCDP(ws *wsConn) *cdp {
	c := &cdp{ws: ws, waiting: map[int64]chan cdpMsg{}, events: make(chan cdpMsg, 64), done: make(chan struct{})}
	go func() {
		defer close(c.done)
		for {
			b, err := ws.read()
			if err != nil {
				return
			}
			var m cdpMsg
			if json.Unmarshal(b, &m) != nil {
				continue
			}
			if m.ID != 0 {
				c.mu.Lock()
				ch := c.waiting[m.ID]
				delete(c.waiting, m.ID)
				c.mu.Unlock()
				if ch != nil {
					ch <- m
				}
				continue
			}
			select {
			case c.events <- m:
			default: // nobody needs old events
			}
		}
	}()
	return c
}

// call sends one command (to a page when session is set) and waits for its answer.
func (c *cdp) call(ctx context.Context, session, method string, params, out any) error {
	c.mu.Lock()
	c.next++
	id := c.next
	ch := make(chan cdpMsg, 1)
	c.waiting[id] = ch
	c.mu.Unlock()
	msg := map[string]any{"id": id, "method": method, "params": params}
	if params == nil {
		msg["params"] = map[string]any{}
	}
	if session != "" {
		msg["sessionId"] = session
	}
	b, _ := json.Marshal(msg)
	if err := c.ws.write(0x1, b); err != nil {
		return err
	}
	select {
	case m := <-ch:
		if m.Error != nil {
			return fmt.Errorf("%s: %s", method, m.Error.Message)
		}
		if out != nil {
			return json.Unmarshal(m.Result, out)
		}
		return nil
	case <-c.done:
		return errors.New("devtools went away")
	case <-ctx.Done():
		return ctx.Err()
	}
}

// screenshot loads raw in a fresh, cookie-less browser context at 1280×800 and returns a JPEG.
func (a *app) screenshot(ctx context.Context, raw string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	// where Chrome's browser-wide socket is; it answers only to Host: localhost
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, a.shotURL+"/json/version", nil)
	req.Host = "localhost"
	res, err := a.web.Do(req)
	if err != nil {
		return nil, err
	}
	var ver struct {
		WS string `json:"webSocketDebuggerUrl"`
	}
	err = json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&ver)
	res.Body.Close()
	if err != nil {
		return nil, err
	}
	wsu, err := url.Parse(ver.WS)
	if err != nil {
		return nil, err
	}
	base, _ := url.Parse(a.shotURL)
	wsu.Host = base.Host // Chrome says localhost; it's the shot container from here
	ws, err := wsDial(ctx, wsu.String())
	if err != nil {
		return nil, err
	}
	defer ws.Close()
	c := newCDP(ws)

	var bc struct {
		ID string `json:"browserContextId"`
	}
	if err := c.call(ctx, "", "Target.createBrowserContext", map[string]any{"disposeOnDetach": true}, &bc); err != nil {
		return nil, err
	}
	defer c.call(context.Background(), "", "Target.disposeBrowserContext", map[string]any{"browserContextId": bc.ID}, nil)
	var tg struct {
		ID string `json:"targetId"`
	}
	if err := c.call(ctx, "", "Target.createTarget", map[string]any{"url": "about:blank", "browserContextId": bc.ID, "width": shotW, "height": shotH}, &tg); err != nil {
		return nil, err
	}
	var at struct {
		Session string `json:"sessionId"`
	}
	if err := c.call(ctx, "", "Target.attachToTarget", map[string]any{"targetId": tg.ID, "flatten": true}, &at); err != nil {
		return nil, err
	}
	s := at.Session
	steps := []struct {
		method string
		params any
	}{
		{"Emulation.setDeviceMetricsOverride", map[string]any{"width": shotW, "height": shotH, "deviceScaleFactor": 1, "mobile": false}},
		{"Browser.setDownloadBehavior", map[string]any{"behavior": "deny", "browserContextId": bc.ID}},
		{"Page.enable", nil},
	}
	for _, st := range steps {
		sess := s
		if strings.HasPrefix(st.method, "Browser.") {
			sess = ""
		}
		if err := c.call(ctx, sess, st.method, st.params, nil); err != nil {
			return nil, err
		}
	}
	var nav struct {
		ErrorText string `json:"errorText"`
	}
	if err := c.call(ctx, s, "Page.navigate", map[string]any{"url": raw}, &nav); err != nil {
		return nil, err
	}
	if nav.ErrorText != "" {
		return nil, errors.New(nav.ErrorText)
	}
	// the load event, or 20 seconds, whichever comes first; then a moment for fonts and fades
	wait := time.NewTimer(20 * time.Second)
	defer wait.Stop()
loaded:
	for {
		select {
		case m := <-c.events:
			if m.Method == "Page.loadEventFired" && m.SessionID == s {
				break loaded
			}
		case <-wait.C:
			break loaded
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	select {
	case <-time.After(1500 * time.Millisecond):
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	var pic struct {
		Data string `json:"data"`
	}
	if err := c.call(ctx, s, "Page.captureScreenshot", map[string]any{"format": "jpeg", "quality": 75}, &pic); err != nil {
		return nil, err
	}
	return base64.StdEncoding.DecodeString(pic.Data)
}

// ---- keeping the pictures

func (a *app) shotPath(handle string) string {
	return filepath.Join(a.dir, "shots", strings.ToLower(handle)+".jpg")
}

// takeShot photographs a member's site and stores it. One at a time: Chrome is small.
func (a *app) takeShot(ctx context.Context, handle, raw string) {
	if a.shotURL == "" {
		return
	}
	a.shotMu.Lock()
	defer a.shotMu.Unlock()
	b, err := a.screenshot(ctx, raw)
	if err != nil {
		log.Printf("screenshot of @%s's site: %v", handle, err)
		return
	}
	p := a.shotPath(handle)
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		log.Printf("screenshot: %v", err)
		return
	}
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		log.Printf("screenshot: %v", err)
		return
	}
	if err := os.Rename(tmp, p); err != nil {
		log.Printf("screenshot: %v", err)
		return
	}
	a.db.setShot(handle, raw)
}

// shot serves a site's screenshot; the ?v= in its address changes with each new one.
func (a *app) shot(w http.ResponseWriter, r *http.Request) {
	s := a.find(w, r)
	if s == nil {
		return
	}
	if s.Shot.IsZero() { // none yet, or it's of an address the member since replaced
		http.NotFound(w, r)
		return
	}
	f, err := os.Open(a.shotPath(s.Handle))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()
	w.Header().Set("Content-Type", "image/jpeg")
	w.Header().Set("Cache-Control", "public, max-age=86400")
	io.Copy(w, f)
}
