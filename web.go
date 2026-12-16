package main

// "Browser mode": a phone without the app scans a QR code and sends or receives
// files in its browser. It is off until the user turns it on, is reachable only
// through a secret address, and, unlike the rest of Ferest, is not encrypted
// (browsers would refuse a home-made certificate).

import (
	_ "embed"
	"encoding/base64"
	"mime"
	"net"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"time"
)

//go:embed web.html
var webPage []byte

const (
	webPort = 47823
	webIdle = 15 * time.Minute
)

type webShare struct {
	URL   string    `json:"url"`
	QR    string    `json:"qr"` // an image as a data: address
	Files []*staged `json:"files"`
	token string
	dir   string // copies of the files offered for download
	srv   *http.Server
	used  time.Time
	busy  int
}

func localIP() net.IP {
	var fallback net.IP
	for _, n := range localNets() {
		if ip := n.IP.To4(); ip != nil && ip.IsPrivate() {
			// Home networks first: virtual adapters usually sit in the other ranges.
			if ip[0] == 192 {
				return ip
			}
			fallback = ip
		}
	}
	return fallback
}

func (a *App) startWeb() error {
	a.webMu.Lock()
	defer a.webMu.Unlock()
	if a.web != nil {
		return nil
	}
	ip := localIP()
	if ip == nil {
		return http.ErrServerClosed
	}
	l, err := listen("", webPort)
	if err != nil {
		return err
	}
	dir, err := os.MkdirTemp("", "ferest-web-*")
	if err != nil {
		l.Close()
		return err
	}
	s := &webShare{token: token(8), dir: dir, used: time.Now(), Files: []*staged{}}
	s.URL = "http://" + net.JoinHostPort(ip.String(), strconv.Itoa(l.Addr().(*net.TCPAddr).Port)) + "/w/" + s.token
	svg, err := qrSVG(s.URL)
	if err != nil {
		l.Close()
		return err
	}
	s.QR = "data:image/svg+xml;base64," + base64.StdEncoding.EncodeToString([]byte(svg))
	s.srv = &http.Server{Handler: a.webHandler(s), ReadHeaderTimeout: 10 * time.Second}
	go s.srv.Serve(l)
	a.web = s
	go func() {
		for range time.Tick(30 * time.Second) {
			a.webMu.Lock()
			current, idle := a.web == s, s.busy == 0 && time.Since(s.used) > webIdle
			a.webMu.Unlock()
			if !current {
				return
			}
			if idle {
				a.stopWeb()
				return
			}
		}
	}()
	return nil
}

func (a *App) stopWeb() {
	a.webMu.Lock()
	s := a.web
	a.web = nil
	a.webMu.Unlock()
	if s != nil {
		s.srv.Close()
		os.RemoveAll(s.dir)
	}
}

// webState is a copy safe to show on the page.
func (a *App) webState() *webShare {
	a.webMu.Lock()
	defer a.webMu.Unlock()
	if a.web == nil {
		return nil
	}
	return &webShare{URL: a.web.URL, QR: a.web.QR, Files: slices.Clone(a.web.Files)}
}

func (a *App) webHandler(s *webShare) http.Handler {
	mux := http.NewServeMux()
	base := "/w/" + s.token
	// Every request keeps the mode alive; a running transfer never times out.
	track := func(pattern string, h http.HandlerFunc) {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			a.webMu.Lock()
			s.used, s.busy = time.Now(), s.busy+1
			a.webMu.Unlock()
			defer func() {
				a.webMu.Lock()
				s.used, s.busy = time.Now(), s.busy-1
				a.webMu.Unlock()
			}()
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("Referrer-Policy", "no-referrer")
			h(w, r)
		})
	}
	track("GET "+base, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write(webPage)
	})
	track("GET "+base+"/state", func(w http.ResponseWriter, r *http.Request) {
		a.webMu.Lock()
		files := slices.Clone(s.Files)
		a.webMu.Unlock()
		writeJSON(w, map[string]any{"name": a.settings().Name, "files": files})
	})
	track("GET "+base+"/files/{id}", func(w http.ResponseWriter, r *http.Request) {
		a.webMu.Lock()
		var f *staged
		for _, x := range s.Files {
			if x.ID == r.PathValue("id") {
				f = x
			}
		}
		a.webMu.Unlock()
		if f == nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": path.Base(f.Name)}))
		http.ServeFile(w, r, f.path)
	})
	track("POST "+base+"/upload", func(w http.ResponseWriter, r *http.Request) {
		name, ok := cleanName(path.Base(r.URL.Query().Get("name")))
		if !ok || r.ContentLength < 0 {
			http.Error(w, "bad file", http.StatusBadRequest)
			return
		}
		meta := FileMeta{Name: name, Size: r.ContentLength}
		t := &Incoming{ID: token(16), From: "مرورگر", Total: meta.Size, Count: 1, Status: "active",
			dir: a.settings().Dir, busy: 1, last: time.Now()}
		a.mu.Lock()
		a.in[t.ID] = t
		a.mu.Unlock()
		err := a.save(t.dir, "browser", meta, 0, a.counted(t, r.Body))
		a.finished(t, err)
		if err != nil {
			http.Error(w, "could not save file", http.StatusInternalServerError)
			return
		}
		writeJSON(w, map[string]bool{"ok": true})
	})
	track("POST "+base+"/text", func(w http.ResponseWriter, r *http.Request) {
		if text, ok := readText(w, r); ok {
			a.receiveText("مرورگر", text)
			writeJSON(w, map[string]bool{"ok": true})
		}
	})
	return mux
}

func (a *App) apiWebStart(w http.ResponseWriter, r *http.Request) {
	if err := a.startWeb(); err != nil {
		http.Error(w, "no network", http.StatusServiceUnavailable)
		return
	}
	writeJSON(w, map[string]bool{"ok": true})
}

func (a *App) apiWebStop(w http.ResponseWriter, r *http.Request) {
	a.stopWeb()
	writeJSON(w, map[string]bool{"ok": true})
}

// apiWebAdd offers a file for download: either a queued one (staged=id) or one
// streamed from the page.
func (a *App) apiWebAdd(w http.ResponseWriter, r *http.Request) {
	a.webMu.Lock()
	s := a.web
	a.webMu.Unlock()
	if s == nil {
		http.Error(w, "browser mode is off", http.StatusConflict)
		return
	}
	var f *staged
	if id := r.URL.Query().Get("staged"); id != "" {
		if src := a.stagedFile(id); src != nil {
			c := *src
			f = &c
		}
	} else if name, ok := cleanName(r.URL.Query().Get("name")); ok {
		id := token(8)
		file := filepath.Join(s.dir, id)
		if a.receiveTemp(file, r) == nil {
			if info, err := os.Stat(file); err == nil {
				f = &staged{ID: id, Name: name, Size: info.Size(), path: file}
			}
		}
	}
	if f == nil {
		http.Error(w, "bad file", http.StatusBadRequest)
		return
	}
	a.webMu.Lock()
	s.Files = append(s.Files, f)
	a.webMu.Unlock()
	writeJSON(w, map[string]bool{"ok": true})
}

func (a *App) receiveTemp(file string, r *http.Request) error {
	f, err := os.OpenFile(file, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, err = f.ReadFrom(r.Body)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(file)
	}
	return err
}
