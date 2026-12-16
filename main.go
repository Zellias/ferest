// Ferest: send files between computers on the same local network (Windows / macOS).
package main

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

//go:embed ui.html
var page []byte

//go:embed fonts
var fonts embed.FS

const (
	discoveryPort = 47820
	transferPort  = 47821
	uiPort        = 47822
	multicastIP   = "239.255.77.77"
	askTimeout    = 2 * time.Minute
	maxRequests   = 5
	maxFiles      = 5000
)

type Beacon struct {
	Ask  bool   `json:"ask,omitempty"` // "please answer me now"
	App  string `json:"app"`
	ID   string `json:"id"`
	Name string `json:"name"`
	OS   string `json:"os"`
	Port int    `json:"port"`
}

type Peer struct {
	Beacon
	IP     string `json:"ip"`
	Manual bool   `json:"manual"`
	seen   time.Time
}

type FileMeta struct {
	Name string `json:"name"` // may contain "/" when a folder is sent
	Size int64  `json:"size"`
}

// Request is another computer asking to connect; the user has to approve it.
type Request struct {
	ID    string `json:"id"`
	Code  string `json:"code"` // shown on both screens so the user can tell it is the right one
	From  string `json:"from"`
	IP    string `json:"ip"`
	peer  Beacon
	reply chan bool
}

// link is an approved connection; files sent over it need no further approval.
type link struct {
	key, ip string
	port    int
}

// Incoming is an accepted transfer that is being received.
type Incoming struct {
	ID     string `json:"id"`
	From   string `json:"from"`
	Total  int64  `json:"total"`
	Done   int64  `json:"done"`
	Count  int    `json:"count"`
	Saved  int    `json:"saved"`
	Status string `json:"status"` // active, done, failed
	files  []FileMeta
	dir    string // fixed when the transfer starts
	used   []bool
	ip     string
	busy   int
	last   time.Time
}

// outgoing is a transfer this computer is sending.
type outgoing struct {
	base    string
	session string
	files   []FileMeta
}

type App struct {
	id, uiToken string
	cfgMu       sync.RWMutex
	cfg         Settings
	cfgFile     string                 // empty: do not save
	pickFolder  func() (string, error) // nil without a window
	update      Update
	port        int
	client      *http.Client

	mu       sync.Mutex
	peers    map[string]*Peer
	requests map[string]*Request
	links    map[string]*link // by computer id
	scanning bool
	udp      *net.UDPConn
	notify   func()            // draws attention to the window; may be nil
	saved    func(file string) // told about every received file; may be nil
	lastSeen time.Time
	bye      bool
	in       map[string]*Incoming
	out      map[string]*outgoing
}

func newApp(name, dir string) *App {
	return &App{
		id: token(8), cfg: Settings{Name: name, Dir: dir, AutoUpdate: true}, uiToken: token(16), lastSeen: time.Now(),
		// No overall timeout: large files take long. No proxy: traffic stays on the LAN.
		client: &http.Client{Transport: &http.Transport{
			DialContext: (&net.Dialer{Timeout: 5 * time.Second}).DialContext,
		}},
		peers:    map[string]*Peer{},
		requests: map[string]*Request{},
		links:    map[string]*link{},
		in:       map[string]*Incoming{},
		out:      map[string]*outgoing{},
	}
}

func token(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return hex.EncodeToString(b)
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

func (a *App) beacon() Beacon {
	return Beacon{App: "ferest", ID: a.id, Name: a.settings().Name, OS: runtime.GOOS, Port: a.port}
}

// ---------- discovery ----------

func (a *App) addPeer(b Beacon, ip string, manual bool) {
	if b.App != "ferest" || b.ID == a.id || b.ID == "" || b.Port < 1 || b.Port > 65535 {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if old, ok := a.peers[b.ID]; ok {
		manual = manual || old.Manual
		if !manual && old.IP != ip && time.Since(old.seen) < 5*time.Second {
			return // same computer heard on a second network card
		}
	} else if len(a.peers) >= 200 {
		return
	}
	a.peers[b.ID] = &Peer{Beacon: b, IP: ip, Manual: manual, seen: time.Now()}
}

func broadcastTargets() []*net.UDPAddr {
	out := []*net.UDPAddr{
		{IP: net.ParseIP(multicastIP), Port: discoveryPort},
		{IP: net.IPv4bcast, Port: discoveryPort},
	}
	for _, n := range localNets() {
		bc := make(net.IP, 4)
		ip4 := n.IP.To4()
		for i := range bc {
			bc[i] = ip4[i] | ^n.Mask[len(n.Mask)-4+i]
		}
		out = append(out, &net.UDPAddr{IP: bc, Port: discoveryPort})
	}
	return out
}

// onLAN reports whether ip belongs to one of the given local networks.
func onLAN(ip net.IP, nets []*net.IPNet) bool {
	return len(nets) == 0 || slices.ContainsFunc(nets, func(n *net.IPNet) bool { return n.Contains(ip) })
}

// lan is one network card and its IPv4 networks.
type lan struct {
	ifi  *net.Interface // nil when the system does not let us name it
	nets []*net.IPNet
}

func localNets() (out []*net.IPNet) {
	for _, l := range lans() {
		out = append(out, l.nets...)
	}
	return
}

func (a *App) discover() {
	group := &net.UDPAddr{IP: net.ParseIP(multicastIP), Port: discoveryPort}
	var conns []*net.UDPConn
	for _, l := range lans() {
		if c, err := net.ListenMulticastUDP("udp4", l.ifi, group); err == nil {
			conns = append(conns, c)
		}
	}
	// No network yet, or no multicast: broadcasts can still be heard.
	if len(conns) == 0 {
		if c, err := net.ListenUDP("udp4", &net.UDPAddr{Port: discoveryPort}); err == nil {
			conns = append(conns, c)
		}
	}
	if len(conns) == 0 {
		log.Println("Auto-discovery unavailable; add computers by IP address.")
	}
	for _, c := range conns {
		go func() {
			buf := make([]byte, 2048)
			for {
				n, from, err := c.ReadFromUDP(buf)
				if err != nil {
					return
				}
				var b Beacon
				// With a VPN on, the same computer is also heard through the tunnel,
				// from an address that cannot be connected to.
				if json.Unmarshal(buf[:n], &b) != nil || !onLAN(from.IP, localNets()) {
					continue
				}
				a.addPeer(b, from.IP.String(), false)
				if b.Ask && b.App == "ferest" && b.ID != a.id {
					a.announce(false, &net.UDPAddr{IP: from.IP, Port: discoveryPort})
				}
			}
		}()
	}

	send, err := net.ListenUDP("udp4", nil)
	if err != nil {
		return
	}
	a.mu.Lock()
	a.udp = send
	a.mu.Unlock()
	for first := 0; ; first++ {
		a.announce(first == 0, broadcastTargets()...)
		a.refresh()
		// Some routers drop broadcasts: if nothing showed up, look address by address once.
		if first == 2 {
			a.mu.Lock()
			alone := len(a.peers) == 0
			a.mu.Unlock()
			if alone {
				go a.scan()
			}
		}
		time.Sleep(2 * time.Second)
	}
}

func (a *App) announce(ask bool, to ...*net.UDPAddr) {
	a.mu.Lock()
	c := a.udp
	a.mu.Unlock()
	if c == nil {
		return
	}
	b := a.beacon()
	b.Ask = ask
	msg, _ := json.Marshal(b)
	for _, t := range to {
		c.WriteToUDP(msg, t)
	}
}

// refresh keeps computers found by probing listed, and drops connections to vanished ones.
func (a *App) refresh() {
	a.mu.Lock()
	var stale []string
	for id, p := range a.peers {
		age := time.Since(p.seen)
		if (p.Manual || a.links[id] != nil) && age > 4*time.Second {
			stale = append(stale, net.JoinHostPort(p.IP, strconv.Itoa(p.Port)))
		}
		if age > 30*time.Second {
			delete(a.peers, id)
			delete(a.links, id)
		}
	}
	a.mu.Unlock()
	for _, addr := range stale {
		go a.probe(addr)
	}
}

// scanTargets lists the other addresses of the local /24 networks (not VPN tunnels).
func scanTargets() []string {
	var out []string
	seen := map[string]bool{}
	for _, n := range localNets() {
		if !n.IP.IsPrivate() {
			continue
		}
		own := n.IP.To4()
		for h := 1; h < 255; h++ {
			ip := net.IPv4(own[0], own[1], own[2], byte(h)).String()
			if ip != own.String() && !seen[ip] {
				seen[ip] = true
				out = append(out, ip)
			}
		}
	}
	return out
}

// scan asks everyone to answer and also knocks on each local address.
func (a *App) scan() {
	a.mu.Lock()
	if a.scanning {
		a.mu.Unlock()
		return
	}
	a.scanning = true
	a.mu.Unlock()

	a.announce(true, broadcastTargets()...)
	var wg sync.WaitGroup
	slots := make(chan struct{}, 64)
	for _, ip := range scanTargets() {
		slots <- struct{}{}
		wg.Add(1)
		go func() {
			defer func() { <-slots; wg.Done() }()
			a.probe(net.JoinHostPort(ip, strconv.Itoa(transferPort)))
		}()
	}
	wg.Wait()

	a.mu.Lock()
	a.scanning = false
	a.mu.Unlock()
}

func (a *App) probe(addr string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "GET", "http://"+addr+"/info", nil)
	if err != nil {
		return err
	}
	res, err := a.client.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	var b Beacon
	if err := json.NewDecoder(io.LimitReader(res.Body, 2048)).Decode(&b); err != nil || b.App != "ferest" {
		return errors.New("not a ferest computer")
	}
	host, _, _ := net.SplitHostPort(addr)
	a.addPeer(b, host, true)
	return nil
}

// ---------- receiving side (reachable from the network) ----------

func (a *App) peerHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /info", func(w http.ResponseWriter, r *http.Request) { writeJSON(w, a.beacon()) })
	mux.HandleFunc("POST /connect", a.handleConnect)
	mux.HandleFunc("POST /disconnect", a.handleDisconnect)
	mux.HandleFunc("POST /offer", a.handleOffer)
	mux.HandleFunc("POST /upload", a.handleUpload)
	return mux
}

func (a *App) handleConnect(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Peer Beacon `json:"peer"`
		Code string `json:"code"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&req); err != nil ||
		req.Peer.App != "ferest" || req.Peer.ID == "" || req.Peer.ID == a.id || len(req.Code) > 8 ||
		req.Peer.Port < 1 || req.Peer.Port > 65535 {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	if utf8.RuneCountInString(req.Peer.Name) > 60 {
		req.Peer.Name = string([]rune(req.Peer.Name)[:60])
	}
	ip, _, _ := net.SplitHostPort(r.RemoteAddr)
	q := &Request{ID: token(16), Code: req.Code, From: req.Peer.Name, IP: ip, peer: req.Peer, reply: make(chan bool, 1)}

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
	case yes := <-q.reply:
		if !yes {
			http.Error(w, "rejected", http.StatusForbidden)
			return
		}
		a.mu.Lock()
		l := a.links[req.Peer.ID]
		a.mu.Unlock()
		if l == nil {
			http.Error(w, "gone", http.StatusGone)
			return
		}
		writeJSON(w, map[string]string{"key": l.key})
	case <-time.After(askTimeout):
		http.Error(w, "no answer", http.StatusRequestTimeout)
	case <-r.Context().Done():
	}
}

// answer resolves a connection request. Accepting stores the link before replying.
func (a *App) answer(id string, yes bool) bool {
	a.mu.Lock()
	q, ok := a.requests[id]
	if !ok {
		a.mu.Unlock()
		return false
	}
	delete(a.requests, id)
	if yes {
		a.links[q.peer.ID] = &link{key: token(16), ip: q.IP, port: q.peer.Port}
	}
	a.mu.Unlock()
	if yes {
		a.addPeer(q.peer, q.IP, true)
	}
	q.reply <- yes
	return true
}

// linked returns the id of the computer whose connection key the request carries.
func (a *App) linked(r *http.Request) string {
	id, key := r.Header.Get("X-Ferest-ID"), r.Header.Get("X-Ferest-Key")
	a.mu.Lock()
	defer a.mu.Unlock()
	if l := a.links[id]; l != nil && subtle.ConstantTimeCompare([]byte(l.key), []byte(key)) == 1 {
		return id
	}
	return ""
}

func (a *App) handleDisconnect(w http.ResponseWriter, r *http.Request) {
	if id := a.linked(r); id != "" {
		a.mu.Lock()
		delete(a.links, id)
		a.mu.Unlock()
	}
	writeJSON(w, map[string]bool{"ok": true})
}

// handleOffer registers the file list of a transfer from a connected computer.
func (a *App) handleOffer(w http.ResponseWriter, r *http.Request) {
	from := a.linked(r)
	if from == "" {
		http.Error(w, "not connected", http.StatusUnauthorized)
		return
	}
	var req struct {
		Files []FileMeta `json:"files"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 2<<20)).Decode(&req); err != nil ||
		len(req.Files) == 0 || len(req.Files) > maxFiles {
		http.Error(w, "bad offer", http.StatusBadRequest)
		return
	}
	for _, f := range req.Files {
		if _, ok := cleanName(f.Name); !ok || f.Size < 0 || f.Size > 1<<50 {
			http.Error(w, "bad file", http.StatusBadRequest)
			return
		}
	}
	ip, _, _ := net.SplitHostPort(r.RemoteAddr)
	id := token(16)
	t := &Incoming{ID: id, Count: len(req.Files), Status: "active",
		files: req.Files, dir: a.settings().Dir, used: make([]bool, len(req.Files)), ip: ip, last: time.Now()}
	for _, f := range req.Files {
		t.Total += f.Size
	}
	a.mu.Lock()
	if p := a.peers[from]; p != nil {
		t.From = p.Name
	}
	a.in[id] = t
	a.mu.Unlock()
	writeJSON(w, map[string]string{"session": id})
}

type counter struct {
	a *App
	t *Incoming
}

func (c counter) Write(p []byte) (int, error) {
	c.a.mu.Lock()
	c.t.Done += int64(len(p))
	c.t.last = time.Now()
	c.a.mu.Unlock()
	return len(p), nil
}

func (a *App) handleUpload(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	idx, err := strconv.Atoi(q.Get("index"))
	ip, _, _ := net.SplitHostPort(r.RemoteAddr)

	a.mu.Lock()
	t := a.in[q.Get("session")]
	if t == nil || t.ip != ip || t.Status == "done" || err != nil || idx < 0 || idx >= len(t.files) || t.used[idx] {
		a.mu.Unlock()
		http.Error(w, "not allowed", http.StatusForbidden)
		return
	}
	t.used[idx] = true
	t.busy++
	t.Status = "active"
	meta := t.files[idx]
	a.mu.Unlock()

	err = a.save(t.dir, meta, io.TeeReader(r.Body, counter{a, t}))

	a.mu.Lock()
	t.busy--
	t.last = time.Now()
	if err != nil {
		t.Status = "failed"
	} else if t.Saved++; t.Saved == t.Count {
		t.Status = "done"
	}
	a.mu.Unlock()

	if err != nil {
		log.Println("receive failed:", err)
		http.Error(w, "could not save file", http.StatusInternalServerError)
		return
	}
	writeJSON(w, map[string]bool{"ok": true})
}

var reserved = []string{"CON", "PRN", "AUX", "NUL", "COM1", "COM2", "COM3", "COM4", "COM5", "COM6", "COM7", "COM8", "COM9",
	"LPT1", "LPT2", "LPT3", "LPT4", "LPT5", "LPT6", "LPT7", "LPT8", "LPT9"}

// cleanName turns a sender-supplied path into one that is safe on both Windows and macOS.
func cleanName(name string) (string, bool) {
	var parts []string
	for _, p := range strings.Split(strings.ReplaceAll(name, `\`, "/"), "/") {
		if p == "" || p == "." {
			continue
		}
		if p == ".." {
			return "", false
		}
		p = strings.Map(func(r rune) rune {
			if r < 32 || strings.ContainsRune(`<>:"|?*`, r) {
				return '_'
			}
			return r
		}, p)
		p = strings.TrimRight(p, ". ")
		if p == "" {
			p = "_"
		}
		stem, _, _ := strings.Cut(p, ".")
		if slices.Contains(reserved, strings.ToUpper(strings.TrimSpace(stem))) {
			p = "_" + p
		}
		parts = append(parts, p)
	}
	if len(parts) == 0 || len(parts) > 32 {
		return "", false
	}
	return strings.Join(parts, "/"), true
}

// save writes one file under dir without ever overwriting an existing one.
func (a *App) save(dir string, meta FileMeta, body io.Reader) error {
	name, ok := cleanName(meta.Name)
	if !ok {
		return errors.New("bad name")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	// os.Root refuses any path or symlink that would leave the download folder.
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	if d := path.Dir(name); d != "." {
		if err := root.MkdirAll(d, 0o755); err != nil {
			return err
		}
	}
	tmp := path.Join(path.Dir(name), ".ferest-"+token(6)+".part")
	f, err := root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return err
	}
	defer root.Remove(tmp) // no-op after a successful rename

	n, err := io.Copy(f, io.LimitReader(body, meta.Size+1))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if n != meta.Size {
		return fmt.Errorf("size mismatch: got %d, want %d", n, meta.Size)
	}

	ext := path.Ext(name)
	stem := strings.TrimSuffix(name, ext)
	final := name
	a.mu.Lock() // so two transfers cannot pick the same free name
	defer a.mu.Unlock()
	for i := 1; ; i++ {
		if _, err := root.Lstat(final); errors.Is(err, os.ErrNotExist) {
			break
		} else if err != nil {
			return err
		}
		final = fmt.Sprintf("%s (%d)%s", stem, i, ext)
	}
	if err := root.Rename(tmp, final); err != nil {
		return err
	}
	if a.saved != nil {
		a.saved(filepath.Join(dir, filepath.FromSlash(final)))
	}
	return nil
}

// expire marks transfers whose sender went quiet between files.
func (a *App) expire() {
	for range time.Tick(10 * time.Second) {
		a.mu.Lock()
		for id, t := range a.in {
			if t.busy == 0 && t.Status == "active" && time.Since(t.last) > time.Minute {
				t.Status = "failed"
			}
			if t.busy == 0 && time.Since(t.last) > 10*time.Minute {
				delete(a.in, id)
			}
		}
		a.mu.Unlock()
	}
}

// ---------- local UI (only reachable from this computer) ----------

func (a *App) uiHandler(host string, quit func()) http.Handler {
	mux := http.NewServeMux()
	mux.Handle("GET /fonts/", http.FileServerFS(fonts))
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		w.Write(page)
	})
	api := func(pattern string, h http.HandlerFunc) {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("X-Token") != a.uiToken {
				http.Error(w, "forbidden", http.StatusForbidden)
				return
			}
			h(w, r)
		})
	}
	api("GET /api/state", func(w http.ResponseWriter, r *http.Request) {
		a.awake()
		a.apiState(w, r)
	})
	api("POST /api/bye", func(w http.ResponseWriter, r *http.Request) { a.goodbye() })
	api("POST /api/answer", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		writeJSON(w, map[string]bool{"ok": a.answer(q.Get("id"), q.Get("accept") == "1")})
	})
	api("POST /api/settings", a.apiSettings)
	api("POST /api/choose-folder", a.apiChooseFolder)
	api("POST /api/update/check", func(w http.ResponseWriter, r *http.Request) {
		a.checkUpdate()
		writeJSON(w, map[string]bool{"ok": true})
	})
	api("POST /api/update/install", func(w http.ResponseWriter, r *http.Request) {
		go a.installUpdate()
		writeJSON(w, map[string]bool{"ok": true})
	})
	api("POST /api/scan", func(w http.ResponseWriter, r *http.Request) {
		go a.scan()
		writeJSON(w, map[string]bool{"ok": true})
	})
	api("POST /api/connect", a.apiConnect)
	api("POST /api/disconnect", a.apiDisconnect)
	api("POST /api/offer", a.apiOffer)
	api("POST /api/send", a.apiSend)
	api("POST /api/open", func(w http.ResponseWriter, r *http.Request) {
		dir := a.settings().Dir
		os.MkdirAll(dir, 0o755)
		openPath(dir)
		writeJSON(w, map[string]bool{"ok": true})
	})
	api("POST /api/quit", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]bool{"ok": true})
		go func() { time.Sleep(300 * time.Millisecond); quit() }()
	})
	// Checking Host blocks DNS-rebinding pages from reaching the UI.
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Host != host {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		mux.ServeHTTP(w, r)
	})
}

func (a *App) apiState(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	defer a.mu.Unlock()
	type row struct {
		*Peer
		Connected bool `json:"connected"`
	}
	peers := []row{}
	for id, p := range a.peers {
		if time.Since(p.seen) > 8*time.Second && a.links[id] == nil {
			continue
		}
		peers = append(peers, row{p, a.links[id] != nil})
	}
	slices.SortFunc(peers, func(x, y row) int { return strings.Compare(x.Name+x.ID, y.Name+y.ID) })
	requests := []*Request{}
	for _, q := range a.requests {
		requests = append(requests, q)
	}
	slices.SortFunc(requests, func(x, y *Request) int { return strings.Compare(x.ID, y.ID) })
	in := []*Incoming{}
	for _, t := range a.in {
		in = append(in, t)
	}
	slices.SortFunc(in, func(x, y *Incoming) int { return strings.Compare(x.ID, y.ID) })
	cfg := a.settings()
	writeJSON(w, map[string]any{"name": cfg.Name, "dir": cfg.Dir, "autoUpdate": cfg.AutoUpdate,
		"version": version, "platform": runtime.GOOS, "update": a.update, "canChooseFolder": a.pickFolder != nil,
		"peers": peers, "requests": requests, "scanning": a.scanning, "incoming": in})
}

// apiConnect asks the other computer to connect and waits for its user to answer.
func (a *App) apiConnect(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	a.mu.Lock()
	p := a.peers[q.Get("peer")]
	var id, ip string
	var port int
	if p != nil {
		id, ip, port = p.ID, p.IP, p.Port
	}
	a.mu.Unlock()
	if p == nil {
		http.Error(w, "computer is gone", http.StatusNotFound)
		return
	}
	body, _ := json.Marshal(map[string]any{"peer": a.beacon(), "code": q.Get("code")})
	hr, _ := http.NewRequestWithContext(r.Context(), "POST",
		"http://"+net.JoinHostPort(ip, strconv.Itoa(port))+"/connect", strings.NewReader(string(body)))
	res, err := a.client.Do(hr)
	if err != nil {
		http.Error(w, "unreachable", http.StatusBadGateway)
		return
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		w.WriteHeader(res.StatusCode)
		return
	}
	var ok struct {
		Key string `json:"key"`
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, 2048)).Decode(&ok); err != nil || ok.Key == "" {
		http.Error(w, "bad answer", http.StatusBadGateway)
		return
	}
	a.mu.Lock()
	a.links[id] = &link{key: ok.Key, ip: ip, port: port}
	a.mu.Unlock()
	writeJSON(w, map[string]bool{"ok": true})
}

// request builds a call to a connected computer, carrying the connection key.
func (a *App) request(ctx context.Context, l *link, path string, body io.Reader) *http.Request {
	hr, _ := http.NewRequestWithContext(ctx, "POST", "http://"+net.JoinHostPort(l.ip, strconv.Itoa(l.port))+path, body)
	hr.Header.Set("X-Ferest-ID", a.id)
	hr.Header.Set("X-Ferest-Key", l.key)
	return hr
}

func (a *App) apiDisconnect(w http.ResponseWriter, r *http.Request) {
	id := r.URL.Query().Get("peer")
	a.mu.Lock()
	l := a.links[id]
	delete(a.links, id)
	a.mu.Unlock()
	if l != nil {
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()
		if res, err := a.client.Do(a.request(ctx, l, "/disconnect", nil)); err == nil {
			res.Body.Close()
		}
	}
	writeJSON(w, map[string]bool{"ok": true})
}

// apiOffer announces the files to a connected computer.
func (a *App) apiOffer(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Peer  string     `json:"peer"`
		Files []FileMeta `json:"files"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 2<<20)).Decode(&req); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	a.mu.Lock()
	l := a.links[req.Peer]
	a.mu.Unlock()
	if l == nil {
		http.Error(w, "not connected", http.StatusUnauthorized)
		return
	}
	base := "http://" + net.JoinHostPort(l.ip, strconv.Itoa(l.port))
	body, _ := json.Marshal(map[string]any{"files": req.Files})
	res, err := a.client.Do(a.request(r.Context(), l, "/offer", strings.NewReader(string(body))))
	if err != nil {
		http.Error(w, "unreachable", http.StatusBadGateway)
		return
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusUnauthorized {
		a.mu.Lock()
		delete(a.links, req.Peer)
		a.mu.Unlock()
	}
	if res.StatusCode != http.StatusOK {
		w.WriteHeader(res.StatusCode)
		return
	}
	var ok struct {
		Session string `json:"session"`
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, 2048)).Decode(&ok); err != nil {
		http.Error(w, "bad answer", http.StatusBadGateway)
		return
	}
	id := token(16)
	a.mu.Lock()
	a.out[id] = &outgoing{base: base, session: ok.Session, files: req.Files}
	a.mu.Unlock()
	writeJSON(w, map[string]string{"id": id})
}

// apiSend streams one file from the browser straight to the other computer (no temp copy).
func (a *App) apiSend(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	idx, err := strconv.Atoi(q.Get("index"))
	a.mu.Lock()
	o := a.out[q.Get("id")]
	a.mu.Unlock()
	if o == nil || err != nil || idx < 0 || idx >= len(o.files) {
		http.Error(w, "unknown transfer", http.StatusNotFound)
		return
	}
	size := o.files[idx].Size
	var body io.Reader = r.Body
	if size == 0 {
		body = http.NoBody
	}
	u := o.base + "/upload?" + url.Values{"session": {o.session}, "index": {strconv.Itoa(idx)}}.Encode()
	hr, _ := http.NewRequestWithContext(r.Context(), "POST", u, body)
	hr.ContentLength = size
	hr.Header.Set("Content-Type", "application/octet-stream")
	res, err := a.client.Do(hr)
	if err != nil {
		http.Error(w, "connection lost", http.StatusBadGateway)
		return
	}
	defer res.Body.Close()
	w.WriteHeader(res.StatusCode)
}

func (a *App) apiSettings(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name       *string `json:"name"`
		AutoUpdate *bool   `json:"autoUpdate"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&req); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	var nick string
	if req.Name != nil {
		var err error
		if nick, err = cleanNick(*req.Name); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
	}
	err := a.change(func(s *Settings) {
		if req.Name != nil {
			s.Name = nick
		}
		if req.AutoUpdate != nil {
			s.AutoUpdate = *req.AutoUpdate
		}
	})
	if err != nil {
		http.Error(w, "could not save", http.StatusInternalServerError)
		return
	}
	a.announce(false, broadcastTargets()...) // others see the new name at once
	writeJSON(w, map[string]bool{"ok": true})
}

// apiChooseFolder lets the user pick where received files go. The path comes only
// from the system dialog, never from the page.
func (a *App) apiChooseFolder(w http.ResponseWriter, r *http.Request) {
	if a.pickFolder == nil {
		http.Error(w, "no window", http.StatusNotImplemented)
		return
	}
	dir, err := a.pickFolder()
	if err != nil {
		http.Error(w, "dialog failed", http.StatusInternalServerError)
		return
	}
	if dir != "" {
		if !writable(dir) {
			http.Error(w, "folder is read-only", http.StatusForbidden)
			return
		}
		if err := a.change(func(s *Settings) { s.Dir = dir }); err != nil {
			http.Error(w, "could not save", http.StatusInternalServerError)
			return
		}
	}
	writeJSON(w, map[string]bool{"ok": true})
}

// ---------- startup ----------

func openPath(target string) {
	var cmd *exec.Cmd
	switch {
	case runtime.GOOS == "android":
		fmt.Println("OPEN") // the Java app shows the Downloads folder
		return
	case runtime.GOOS == "darwin":
		cmd = exec.Command("open", target)
	case runtime.GOOS == "windows" && strings.HasPrefix(target, "http"):
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", target)
	case runtime.GOOS == "windows":
		cmd = exec.Command("explorer", target)
	default:
		cmd = exec.Command("xdg-open", target)
	}
	if err := cmd.Start(); err == nil {
		go cmd.Wait()
	}
}

// listen uses the preferred port, or any free one if it is taken.
func listen(host string, port int) (net.Listener, error) {
	l, err := net.Listen("tcp", net.JoinHostPort(host, strconv.Itoa(port)))
	if err != nil {
		l, err = net.Listen("tcp", net.JoinHostPort(host, "0"))
	}
	return l, err
}

func main() {
	host, _ := os.Hostname()
	home, _ := os.UserHomeDir()
	defaultName := strings.TrimSuffix(host, ".local")
	defaultDir := filepath.Join(home, "Downloads", "Ferest")
	// The Android app passes the phone's model and Downloads folder this way.
	if v := os.Getenv("FEREST_NAME"); v != "" {
		defaultName = v
	}
	if v := os.Getenv("FEREST_DIR"); v != "" {
		defaultDir = v
	}
	name := flag.String("name", defaultName, "name shown to other computers")
	dir := flag.String("dir", defaultDir, "folder for received files")
	noBrowser := flag.Bool("no-browser", false, "run without a window and print the page address")
	updated := flag.Bool("updated", false, "set when restarting after an update")
	flag.Parse()
	if *updated {
		time.Sleep(1500 * time.Millisecond) // let the old copy release its ports
	}
	cleanupUpdate()

	if !*noBrowser && alreadyRunning(net.JoinHostPort("127.0.0.1", strconv.Itoa(uiPort))) {
		return
	}

	a := newApp(*name, *dir)
	if !*noBrowser {
		a.cfgFile = filepath.Join(configDir(), "config.json")
		a.cfg = loadSettings(a.cfgFile, a.cfg)
		// Explicit flags win over saved settings.
		flag.Visit(func(f *flag.Flag) {
			switch f.Name {
			case "name":
				a.cfg.Name = *name
			case "dir":
				a.cfg.Dir = *dir
			}
		})
	}

	peerL, err := listen("", transferPort)
	if err != nil {
		log.Fatal(err)
	}
	a.port = peerL.Addr().(*net.TCPAddr).Port
	uiL, err := listen("127.0.0.1", uiPort)
	if err != nil {
		log.Fatal(err)
	}

	go func() {
		s := &http.Server{Handler: a.peerHandler(), ReadHeaderTimeout: 10 * time.Second}
		log.Fatal(s.Serve(peerL))
	}()
	go a.discover()
	go a.expire()

	uiHost := uiL.Addr().String()
	link := "http://" + uiHost + "/#" + a.uiToken
	fmt.Printf("Ferest is running as %q.\nOpen: %s\nReceived files: %s\n", a.settings().Name, link, a.settings().Dir)
	s := &http.Server{Handler: a.uiHandler(uiHost, func() { os.Exit(0) }), ReadHeaderTimeout: 10 * time.Second}
	if *noBrowser {
		log.Fatal(s.Serve(uiL))
	}
	go func() { log.Fatal(s.Serve(uiL)) }()
	go a.autoUpdate()
	runWindow(a, link)
}
