package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"io"
	"maps"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

type hello struct {
	commit string
	nonce  []byte
	at     time.Time
}

func randomBytes(n int) []byte {
	b := make([]byte, n)
	rand.Read(b)
	return b
}

// handleHello is the first half of a connection request: the two sides exchange random numbers.
func (a *App) handleHello(w http.ResponseWriter, r *http.Request) {
	from := senderID(r)
	var req struct {
		Commit string `json:"commit"`
	}
	if from == "" || from == a.id || json.NewDecoder(http.MaxBytesReader(w, r.Body, 512)).Decode(&req) != nil || len(req.Commit) != 64 {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	h := &hello{commit: req.Commit, nonce: randomBytes(16), at: time.Now()}
	a.mu.Lock()
	maps.DeleteFunc(a.hellos, func(_ string, old *hello) bool { return time.Since(old.at) > 30*time.Second })
	if len(a.hellos) >= 20 && a.hellos[from] == nil {
		a.mu.Unlock()
		http.Error(w, "busy", http.StatusTooManyRequests)
		return
	}
	a.hellos[from] = h
	a.mu.Unlock()
	writeJSON(w, map[string]string{"nonce": hex.EncodeToString(h.nonce)})
}

func (a *App) handleConnect(w http.ResponseWriter, r *http.Request) {
	from := senderID(r)
	var req struct {
		Peer  Beacon `json:"peer"`
		Nonce string `json:"nonce"`
	}
	err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&req)
	nonce, nerr := hex.DecodeString(req.Nonce)
	a.mu.Lock()
	h := a.hellos[from]
	delete(a.hellos, from)
	a.mu.Unlock()
	if err != nil || nerr != nil || from == "" || h == nil || commitment(nonce, from) != h.commit ||
		req.Peer.App != "ferest" || req.Peer.Port < 1 || req.Peer.Port > 65535 {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	req.Peer.ID = from // the key decides who this is, not what it claims
	if utf8.RuneCountInString(req.Peer.Name) > 60 {
		req.Peer.Name = string([]rune(req.Peer.Name)[:60])
	}
	ip, _, _ := net.SplitHostPort(r.RemoteAddr)

	if _, ok := a.settings().Trusted[from]; ok {
		a.accept(req.Peer, ip)
		writeJSON(w, map[string]bool{"remember": true})
		return
	}

	q := &Request{ID: token(16), Code: pairingCode(from, a.id, nonce, h.nonce), From: req.Peer.Name, IP: ip,
		peer: req.Peer, reply: make(chan answer, 1)}
	a.mu.Lock()
	if len(a.requests) >= maxRequests {
		a.mu.Unlock()
		http.Error(w, "busy", http.StatusTooManyRequests)
		return
	}
	a.requests[q.ID] = q
	a.mu.Unlock()
	if a.notify != nil {
		a.notify()
	}
	defer func() {
		a.mu.Lock()
		delete(a.requests, q.ID)
		a.mu.Unlock()
	}()

	select {
	case ans := <-q.reply:
		if !ans.yes {
			http.Error(w, "rejected", http.StatusForbidden)
			return
		}
		writeJSON(w, map[string]bool{"remember": ans.remember})
	case <-time.After(askTimeout):
		http.Error(w, "no answer", http.StatusRequestTimeout)
	case <-r.Context().Done():
	}
}

func (a *App) accept(peer Beacon, ip string) {
	a.mu.Lock()
	a.links[peer.ID] = &link{id: peer.ID, ip: ip, port: peer.Port}
	delete(a.paused, peer.ID)
	a.mu.Unlock()
	a.addPeer(peer, ip, true)
}

// answer resolves a connection request. Accepting stores the link before replying.
// With remember, that device may connect again later without asking.
func (a *App) answer(id string, yes, remember bool) bool {
	a.mu.Lock()
	q, ok := a.requests[id]
	delete(a.requests, id)
	a.mu.Unlock()
	if !ok {
		return false
	}
	if yes {
		if remember {
			a.change(func(s *Settings) { s.Trusted[q.peer.ID] = q.From })
		}
		a.accept(q.peer, q.IP)
	}
	q.reply <- answer{yes, remember}
	return true
}

// connect asks another device to connect and waits for its user. It returns an HTTP status.
func (a *App) connect(ctx context.Context, id string) int {
	a.mu.Lock()
	p := a.peers[id]
	_, waiting := a.pending[id]
	if p == nil || p.V < protocol || waiting {
		a.mu.Unlock()
		if waiting {
			return http.StatusTooManyRequests
		}
		return http.StatusNotFound
	}
	ip, port := p.IP, p.Port
	a.pending[id] = ""
	a.mu.Unlock()
	defer func() {
		a.mu.Lock()
		delete(a.pending, id)
		a.mu.Unlock()
	}()

	base := "https://" + net.JoinHostPort(ip, strconv.Itoa(port))
	client := a.client(id)
	post := func(path string, in, out any) int {
		body, _ := json.Marshal(in)
		req, _ := http.NewRequestWithContext(ctx, "POST", base+path, strings.NewReader(string(body)))
		res, err := client.Do(req)
		if err != nil {
			return http.StatusBadGateway
		}
		defer res.Body.Close()
		if res.StatusCode != http.StatusOK {
			return res.StatusCode
		}
		if json.NewDecoder(io.LimitReader(res.Body, 2048)).Decode(out) != nil {
			return http.StatusBadGateway
		}
		return http.StatusOK
	}

	nonce := randomBytes(16)
	var first struct {
		Nonce string `json:"nonce"`
	}
	if code := post("/hello", map[string]string{"commit": commitment(nonce, a.id)}, &first); code != http.StatusOK {
		return code
	}
	theirs, err := hex.DecodeString(first.Nonce)
	if err != nil || len(theirs) != 16 {
		return http.StatusBadGateway
	}
	a.mu.Lock()
	a.pending[id] = pairingCode(a.id, id, nonce, theirs)
	a.mu.Unlock()

	var ok struct {
		Remember bool `json:"remember"`
	}
	if code := post("/connect", map[string]any{"peer": a.beacon(), "nonce": hex.EncodeToString(nonce)}, &ok); code != http.StatusOK {
		return code
	}
	a.mu.Lock()
	a.links[id] = &link{id: id, ip: ip, port: port}
	name := ""
	if p := a.peers[id]; p != nil {
		name = p.Name
	}
	a.mu.Unlock()
	if ok.Remember {
		a.change(func(s *Settings) { s.Remember[id] = name })
	}
	return http.StatusOK
}

// autoConnect reconnects to remembered devices when they show up.
func (a *App) autoConnect() {
	remember := a.settings().Remember
	a.mu.Lock()
	defer a.mu.Unlock()
	for id, p := range a.peers {
		if _, ok := remember[id]; !ok || a.links[id] != nil || a.paused[id] || time.Since(p.seen) > 8*time.Second ||
			time.Since(a.tried[id]) < 15*time.Second {
			continue
		}
		if _, busy := a.pending[id]; busy {
			continue
		}
		a.tried[id] = time.Now()
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), askTimeout)
			defer cancel()
			// A refusal means the other side no longer trusts us: stop asking.
			if a.connect(ctx, id) == http.StatusForbidden {
				a.pause(id)
			}
		}()
	}
}

func (a *App) pause(id string) {
	a.mu.Lock()
	a.paused[id] = true
	a.mu.Unlock()
}

// apiConnect is the "connect" button.
func (a *App) apiConnect(w http.ResponseWriter, r *http.Request) {
	id := r.URL.Query().Get("peer")
	a.mu.Lock()
	delete(a.paused, id)
	a.mu.Unlock()
	code := a.connect(r.Context(), id)
	if code != http.StatusOK {
		a.pause(id) // the user cancelled or was refused
	}
	w.WriteHeader(code)
}

// apiForget removes a remembered device and disconnects it.
func (a *App) apiForget(w http.ResponseWriter, r *http.Request) {
	id := r.URL.Query().Get("peer")
	a.change(func(s *Settings) { delete(s.Trusted, id); delete(s.Remember, id) })
	a.disconnect(r.Context(), id)
	writeJSON(w, map[string]bool{"ok": true})
}
