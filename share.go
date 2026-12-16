package main

// Things handed to Ferest from outside the page (right-click, "open with",
// Android's share button), and short texts sent between devices.

import (
	"context"
	"encoding/json"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

const maxText = 20000

// staged is a file on this device that is waiting to be sent.
type staged struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Size int64  `json:"size"`
	Mod  int64  `json:"mod"`
	path string
}

func stage(file, name string, info fs.FileInfo) *staged {
	return &staged{ID: token(8), Name: name, Size: info.Size(), Mod: info.ModTime().UnixMilli(), path: file}
}

// share queues files and folders for sending.
func (a *App) share(paths []string) {
	var found []*staged
	for _, p := range paths {
		p, err := filepath.Abs(p)
		if err != nil {
			continue
		}
		base := filepath.Dir(p)
		filepath.WalkDir(p, func(file string, d fs.DirEntry, err error) error {
			if err != nil || !d.Type().IsRegular() || len(found) >= maxFiles {
				return nil
			}
			info, err := d.Info()
			rel, rerr := filepath.Rel(base, file)
			if err == nil && rerr == nil {
				found = append(found, stage(file, filepath.ToSlash(rel), info))
			}
			return nil
		})
	}
	if len(found) == 0 {
		return
	}
	a.mu.Lock()
	for _, f := range found {
		if len(a.outbox) < maxFiles && !slices.ContainsFunc(a.outbox, func(o *staged) bool { return o.path == f.path }) {
			a.outbox = append(a.outbox, f)
		}
	}
	a.mu.Unlock()
	if a.notify != nil {
		a.notify()
	}
}

func (a *App) stagedFile(id string) *staged {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, f := range a.outbox {
		if f.ID == id {
			return f
		}
	}
	return nil
}

func (a *App) apiShare(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Paths []string `json:"paths"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	a.share(req.Paths)
	writeJSON(w, map[string]bool{"ok": true})
}

// apiOutboxClear forgets the queued files (the files themselves are not touched).
func (a *App) apiOutboxClear(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	a.outbox, a.draft = nil, ""
	a.mu.Unlock()
	writeJSON(w, map[string]bool{"ok": true})
}

// ---------- texts and links ----------

type Message struct {
	ID   string `json:"id"`
	From string `json:"from"`
	Text string `json:"text"`
	Link bool   `json:"link"`
}

func isLink(s string) bool {
	u, err := url.Parse(s)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != "" && !strings.ContainsAny(s, " \n\r\t\"")
}

func (a *App) receiveText(from, text string) {
	a.mu.Lock()
	a.texts = append(a.texts, Message{ID: token(8), From: from, Text: text, Link: isLink(text)})
	if len(a.texts) > 20 {
		a.texts = a.texts[1:]
	}
	a.mu.Unlock()
	if a.notify != nil {
		a.notify()
	}
}

func readText(w http.ResponseWriter, r *http.Request) (string, bool) {
	var req struct {
		Text string `json:"text"`
	}
	err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<18)).Decode(&req)
	text := strings.TrimSpace(req.Text)
	if err != nil || text == "" || len([]rune(text)) > maxText {
		http.Error(w, "bad text", http.StatusBadRequest)
		return "", false
	}
	return text, true
}

func (a *App) handleText(w http.ResponseWriter, r *http.Request) {
	from := a.linked(r)
	if from == "" {
		http.Error(w, "not connected", http.StatusUnauthorized)
		return
	}
	text, ok := readText(w, r)
	if !ok {
		return
	}
	a.mu.Lock()
	name := ""
	if p := a.peers[from]; p != nil {
		name = p.Name
	}
	a.mu.Unlock()
	a.receiveText(name, text)
	writeJSON(w, map[string]bool{"ok": true})
}

func (a *App) apiText(w http.ResponseWriter, r *http.Request) {
	text, ok := readText(w, r)
	if !ok {
		return
	}
	id := r.URL.Query().Get("peer")
	a.mu.Lock()
	l := a.links[id]
	a.mu.Unlock()
	if l == nil {
		http.Error(w, "not connected", http.StatusUnauthorized)
		return
	}
	body, _ := json.Marshal(map[string]string{"text": text})
	res, err := a.client(l.id).Do(a.request(context.WithoutCancel(r.Context()), l, "/text", strings.NewReader(string(body))))
	if err != nil {
		http.Error(w, "unreachable", http.StatusBadGateway)
		return
	}
	res.Body.Close()
	w.WriteHeader(res.StatusCode)
}

// apiOpenLink opens a received web address, only when the user clicks it.
func (a *App) apiOpenLink(w http.ResponseWriter, r *http.Request) {
	id := r.URL.Query().Get("id")
	a.mu.Lock()
	link := ""
	for _, m := range a.texts {
		if m.ID == id && m.Link {
			link = m.Text
		}
	}
	a.mu.Unlock()
	if link == "" {
		http.Error(w, "not a link", http.StatusNotFound)
		return
	}
	if isAndroid {
		os.Stdout.WriteString("LINK " + link + "\n")
	} else {
		openPath(link)
	}
	writeJSON(w, map[string]bool{"ok": true})
}

func (a *App) apiDismiss(w http.ResponseWriter, r *http.Request) {
	id := r.URL.Query().Get("id")
	a.mu.Lock()
	a.texts = slices.DeleteFunc(a.texts, func(m Message) bool { return m.ID == id })
	a.mu.Unlock()
	writeJSON(w, map[string]bool{"ok": true})
}
