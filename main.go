// Ferest: send files between computers on the same local network (Windows / macOS).
package main

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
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
	V    int    `json:"v"` // protocol version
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
	Mod  int64  `json:"mod,omitempty"` // modification time, lets a broken transfer continue
}

// Request is another computer asking to connect; the user has to approve it.
type Request struct {
	ID    string `json:"id"`
	Code  string `json:"code"` // shown on both screens so the user can tell it is the right one
	From  string `json:"from"`
	IP    string `json:"ip"`
	peer  Beacon
	reply chan answer
}

type answer struct{ yes, remember bool }

// link is an approved connection; files sent over it need no further approval.
type link struct {
	id, ip string
	port   int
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
	peer    string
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
	cert        tls.Certificate
	webMu       sync.Mutex
	web         *webShare

	mu       sync.Mutex
	clients  map[string]*http.Client
	hellos   map[string]*hello
	pending  map[string]string // devices being asked, with the code to show
	paused   map[string]bool   // remembered devices not to reconnect on our own
	tried    map[string]time.Time
	parts    map[string]bool // partial files being written
	outbox   []*staged
	draft    string // text handed to us to be sent
	texts    []Message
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
	a := &App{
		cfg: Settings{Name: name, Dir: dir, AutoUpdate: true}.withMaps(), uiToken: token(16), lastSeen: time.Now(),
		clients:  map[string]*http.Client{},
		hellos:   map[string]*hello{},
		pending:  map[string]string{},
		paused:   map[string]bool{},
		tried:    map[string]time.Time{},
		parts:    map[string]bool{},
		peers:    map[string]*Peer{},
		requests: map[string]*Request{},
		links:    map[string]*link{},
		in:       map[string]*Incoming{},
		out:      map[string]*outgoing{},
	}
	cert, _, err := newIdentity()
	if err != nil {
		log.Fatal(err)
	}
	a.setIdentity(cert)
	return a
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
	return Beacon{App: "ferest", ID: a.id, Name: a.settings().Name, OS: runtime.GOOS, Port: a.port, V: protocol}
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
		a.autoConnect()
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
	req, err := http.NewRequestWithContext(ctx, "GET", "https://"+addr+"/info", nil)
	if err != nil {
		return err
	}
	client := a.newClient("")
	defer client.CloseIdleConnections()
	res, err := client.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	var b Beacon
	if err := json.NewDecoder(io.LimitReader(res.Body, 2048)).Decode(&b); err != nil || b.App != "ferest" {
		return errors.New("not a ferest computer")
	}
	host, _, _ := net.SplitHostPort(addr)
	b.ID = fingerprint(res.TLS.PeerCertificates[0].Raw)
	a.addPeer(b, host, true)
	return nil
}

// ---------- receiving side (reachable from the network) ----------

func (a *App) peerHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /info", func(w http.ResponseWriter, r *http.Request) { writeJSON(w, a.beacon()) })
	mux.HandleFunc("POST /hello", a.handleHello)
	mux.HandleFunc("POST /connect", a.handleConnect)
	mux.HandleFunc("POST /text", a.handleText)
	mux.HandleFunc("POST /disconnect", a.handleDisconnect)
	mux.HandleFunc("POST /offer", a.handleOffer)
	mux.HandleFunc("POST /upload", a.handleUpload)
	return mux
}

// linked returns the id of the sender if it is a connected device.
func (a *App) linked(r *http.Request) string {
	id := senderID(r)
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.links[id] != nil {
		return id
	}
	return ""
}

func (a *App) handleDisconnect(w http.ResponseWriter, r *http.Request) {
	if id := a.linked(r); id != "" {
		a.mu.Lock()
		delete(a.links, id)
		a.paused[id] = true // their user ended it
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
	offsets := make([]int64, len(req.Files))
	for i, f := range req.Files {
		offsets[i] = partial(t.dir, from, f)
	}
	writeJSON(w, map[string]any{"session": id, "offsets": offsets})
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

func (a *App) counted(t *Incoming, r io.Reader) io.Reader { return io.TeeReader(r, counter{a, t}) }

// finished records the outcome of one file of a transfer.
func (a *App) finished(t *Incoming, err error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	t.busy--
	t.last = time.Now()
	if err != nil {
		t.Status = "failed"
		log.Println("receive failed:", err)
	} else if t.Saved++; t.Saved == t.Count {
		t.Status = "done"
	}
}

func (a *App) handleUpload(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	idx, err := strconv.Atoi(q.Get("index"))
	ip, _, _ := net.SplitHostPort(r.RemoteAddr)
	offset, _ := strconv.ParseInt(q.Get("offset"), 10, 64)
	from := a.linked(r)

	a.mu.Lock()
	t := a.in[q.Get("session")]
	if from == "" || t == nil || t.ip != ip || t.Status == "done" || err != nil || idx < 0 || idx >= len(t.files) || t.used[idx] {
		a.mu.Unlock()
		http.Error(w, "not allowed", http.StatusForbidden)
		return
	}
	t.used[idx] = true
	t.busy++
	t.Status = "active"
	meta := t.files[idx]
	t.Done += max(0, min(offset, meta.Size))
	a.mu.Unlock()

	err = a.save(t.dir, from, meta, offset, a.counted(t, r.Body))
	a.finished(t, err)
	if err != nil {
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
		writeJSON(w, map[string]bool{"ok": a.answer(q.Get("id"), q.Get("accept") == "1", q.Get("remember") == "1")})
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
	api("POST /api/forget", a.apiForget)
	api("POST /api/share", a.apiShare)
	api("POST /api/outbox/clear", a.apiOutboxClear)
	api("POST /api/text", a.apiText)
	api("POST /api/text/open", a.apiOpenLink)
	api("POST /api/text/dismiss", a.apiDismiss)
	api("POST /api/web/start", a.apiWebStart)
	api("POST /api/web/stop", a.apiWebStop)
	api("POST /api/web/add", a.apiWebAdd)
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
	cfg, web := a.settings(), a.webState()
	a.mu.Lock()
	defer a.mu.Unlock()
	type row struct {
		*Peer
		Connected bool   `json:"connected"`
		Waiting   bool   `json:"waiting"`
		Code      string `json:"code"`
	}
	peers := []row{}
	for id, p := range a.peers {
		if time.Since(p.seen) > 8*time.Second && a.links[id] == nil {
			continue
		}
		code, waiting := a.pending[id]
		peers = append(peers, row{p, a.links[id] != nil, waiting, code})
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
	trusted := map[string]string{}
	maps.Copy(trusted, cfg.Remember)
	maps.Copy(trusted, cfg.Trusted)
	writeJSON(w, map[string]any{"trusted": trusted, "texts": a.texts, "outbox": a.outbox, "draft": a.draft, "web": web,
		"canShellMenu": hasShellMenu, "shellMenu": cfg.ShellMenu, "name": cfg.Name, "dir": cfg.Dir, "autoUpdate": cfg.AutoUpdate,
		"version": version, "platform": runtime.GOOS, "update": a.update, "canChooseFolder": a.pickFolder != nil,
		"peers": peers, "requests": requests, "scanning": a.scanning, "incoming": in})
}

// request builds a call to a connected computer, carrying the connection key.
func (a *App) request(ctx context.Context, l *link, path string, body io.Reader) *http.Request {
	hr, _ := http.NewRequestWithContext(ctx, "POST", "https://"+net.JoinHostPort(l.ip, strconv.Itoa(l.port))+path, body)
	return hr
}

func (a *App) disconnect(ctx context.Context, id string) {
	a.mu.Lock()
	l := a.links[id]
	delete(a.links, id)
	a.paused[id] = true
	a.mu.Unlock()
	if l != nil {
		ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		if res, err := a.client(id).Do(a.request(ctx, l, "/disconnect", nil)); err == nil {
			res.Body.Close()
		}
	}
}

func (a *App) apiDisconnect(w http.ResponseWriter, r *http.Request) {
	a.disconnect(r.Context(), r.URL.Query().Get("peer"))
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
	base := "https://" + net.JoinHostPort(l.ip, strconv.Itoa(l.port))
	body, _ := json.Marshal(map[string]any{"files": req.Files})
	res, err := a.client(req.Peer).Do(a.request(r.Context(), l, "/offer", strings.NewReader(string(body))))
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
		Session string  `json:"session"`
		Offsets []int64 `json:"offsets"`
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&ok); err != nil {
		http.Error(w, "bad answer", http.StatusBadGateway)
		return
	}
	id := token(16)
	a.mu.Lock()
	a.out[id] = &outgoing{peer: req.Peer, base: base, session: ok.Session, files: req.Files}
	a.mu.Unlock()
	writeJSON(w, map[string]any{"id": id, "offsets": ok.Offsets})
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
	offset, _ := strconv.ParseInt(q.Get("offset"), 10, 64)
	if offset < 0 || offset > size {
		http.Error(w, "bad offset", http.StatusBadRequest)
		return
	}
	// The data comes from the page, or from a file on this device queued earlier.
	var body io.Reader = r.Body
	if id := q.Get("staged"); id != "" {
		s := a.stagedFile(id)
		if s == nil {
			http.Error(w, "file is gone", http.StatusGone)
			return
		}
		f, err := os.Open(s.path)
		if err != nil {
			http.Error(w, "file is gone", http.StatusGone)
			return
		}
		defer f.Close()
		if info, err := f.Stat(); err != nil || info.Size() != size {
			http.Error(w, "file changed", http.StatusConflict)
			return
		}
		if _, err := f.Seek(offset, io.SeekStart); err != nil {
			http.Error(w, "cannot read", http.StatusInternalServerError)
			return
		}
		// Count the bytes, so the page can show progress for files it does not read itself.
		body = io.LimitReader(f, size-offset)
	}
	if size == offset {
		body = http.NoBody
	}
	u := o.base + "/upload?" + url.Values{"session": {o.session}, "index": {strconv.Itoa(idx)}, "offset": {strconv.FormatInt(offset, 10)}}.Encode()
	hr, _ := http.NewRequestWithContext(r.Context(), "POST", u, body)
	hr.ContentLength = size - offset
	hr.Header.Set("Content-Type", "application/octet-stream")
	res, err := a.client(o.peer).Do(hr)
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
		ShellMenu  *bool   `json:"shellMenu"`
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
	if req.ShellMenu != nil && setShellMenu(*req.ShellMenu) != nil {
		http.Error(w, "could not change the menu", http.StatusInternalServerError)
		return
	}
	err := a.change(func(s *Settings) {
		if req.ShellMenu != nil {
			s.ShellMenu = *req.ShellMenu
		}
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

const isAndroid = runtime.GOOS == "android"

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

	uiAddr := net.JoinHostPort("127.0.0.1", strconv.Itoa(uiPort))
	files := flag.Args()
	if !*noBrowser && alreadyRunning(uiAddr, files) {
		return
	}
	var uiL net.Listener
	if !*noBrowser {
		var err error
		if uiL, err = net.Listen("tcp", uiAddr); err != nil {
			// Explorer starts one copy per selected file: give the first one time to get ready.
			for range 30 {
				time.Sleep(100 * time.Millisecond)
				if alreadyRunning(uiAddr, files) {
					return
				}
			}
		}
	}

	a := newApp(*name, *dir)
	if !*noBrowser {
		a.cfgFile = filepath.Join(configDir(), "config.json")
		a.cfg = loadSettings(a.cfgFile, a.cfg)
		if cert, err := loadIdentity(filepath.Join(configDir(), "identity.pem")); err == nil {
			a.setIdentity(cert)
		} else {
			log.Println("identity:", err)
		}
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
	if uiL == nil {
		if uiL, err = listen("127.0.0.1", uiPort); err != nil {
			log.Fatal(err)
		}
	}

	go func() {
		s := &http.Server{Handler: a.peerHandler(), TLSConfig: a.serverTLS(), ReadHeaderTimeout: 10 * time.Second}
		log.Fatal(s.ServeTLS(peerL, "", ""))
	}()
	go a.discover()
	go a.expire()
	go cleanParts(a.settings().Dir)
	a.share(files)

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
