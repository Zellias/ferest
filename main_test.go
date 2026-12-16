package main

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

func node(t *testing.T, name string) (*App, *httptest.Server, *httptest.Server) {
	a := newApp(name, t.TempDir())
	peer := httptest.NewUnstartedServer(a.peerHandler())
	peer.TLS = a.serverTLS()
	peer.StartTLS()
	a.port = peer.Listener.Addr().(*net.TCPAddr).Port
	ui := httptest.NewUnstartedServer(nil)
	ui.Config.Handler = a.uiHandler(ui.Listener.Addr().String(), func() {})
	ui.Start()
	t.Cleanup(func() { peer.Close(); ui.Close() })
	return a, peer, ui
}

func call(t *testing.T, a *App, ui *httptest.Server, path string, body []byte) (int, map[string]string) {
	req, _ := http.NewRequest("POST", ui.URL+path, bytes.NewReader(body))
	req.Header.Set("X-Token", a.uiToken)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Error(err)
		return 0, nil
	}
	defer res.Body.Close()
	out := map[string]string{}
	json.NewDecoder(res.Body).Decode(&out)
	return res.StatusCode, out
}

func answerWhenAsked(b *App, yes bool) {
	for range 500 {
		b.mu.Lock()
		var id string
		for k := range b.requests {
			id = k
		}
		b.mu.Unlock()
		if id != "" {
			b.answer(id, yes, false)
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestTransfer(t *testing.T) {
	a, _, aui := node(t, "A")
	b, _, _ := node(t, "B")
	if err := a.probe("127.0.0.1:" + strconv.Itoa(b.port)); err != nil {
		t.Fatal(err)
	}

	big := make([]byte, 20<<20)
	rand.Read(big)
	data := [][]byte{big, []byte("سلام"), {}, []byte("second")}
	files := []FileMeta{{Name: "big.bin", Size: int64(len(big))}, {Name: "پوشه/متن.txt", Size: 8}, {Name: "empty"}, {Name: "big.bin", Size: 6}}
	offer, _ := json.Marshal(map[string]any{"peer": b.id, "files": files})

	connect := "/api/connect?peer=" + b.id
	if code, _ := call(t, a, aui, "/api/offer", offer); code != http.StatusUnauthorized {
		t.Fatalf("offer before connecting: got %d", code)
	}
	go answerWhenAsked(b, false)
	if code, _ := call(t, a, aui, connect, nil); code != http.StatusForbidden {
		t.Fatalf("rejected request: got %d", code)
	}

	go answerWhenAsked(b, true)
	if code, _ := call(t, a, aui, connect, nil); code != 200 {
		t.Fatalf("connect: %d", code)
	}
	if a.links[b.id] == nil || b.links[a.id] == nil {
		t.Fatal("link missing on one side")
	}
	code, res := call(t, a, aui, "/api/offer", offer)
	if code != 200 {
		t.Fatalf("offer: %d", code)
	}
	for i, d := range data {
		q := url.Values{"id": {res["id"]}, "index": {strconv.Itoa(i)}}
		if code, _ := call(t, a, aui, "/api/send?"+q.Encode(), d); code != 200 {
			t.Fatalf("file %d: %d", i, code)
		}
	}
	for name, want := range map[string][]byte{"big.bin": big, "پوشه/متن.txt": data[1], "empty": {}, "big (1).bin": data[3]} {
		got, err := os.ReadFile(filepath.Join(b.settings().Dir, name))
		if err != nil || !bytes.Equal(got, want) {
			t.Errorf("%s: wrong content (%v)", name, err)
		}
	}
	// A finished session cannot be reused.
	q := url.Values{"id": {res["id"]}, "index": {"0"}}
	if code, _ := call(t, a, aui, "/api/send?"+q.Encode(), big); code == 200 {
		t.Error("replay accepted")
	}

	// Disconnecting ends the permission on both sides.
	call(t, a, aui, "/api/disconnect?peer="+b.id, nil)
	if len(a.links) != 0 || len(b.links) != 0 {
		t.Error("link survived disconnect")
	}
	if code, _ := call(t, a, aui, "/api/offer", offer); code != http.StatusUnauthorized {
		t.Errorf("offer after disconnect: %d", code)
	}
}

func TestProtection(t *testing.T) {
	a, peer, ui := node(t, "A")

	stranger := newApp("S", t.TempDir()).newClient("")
	off, _ := stranger.Post(peer.URL+"/offer", "application/json", bytes.NewReader([]byte(`{"files":[{"name":"x","size":1}]}`)))
	if off.StatusCode != http.StatusUnauthorized {
		t.Errorf("offer from a stranger: %d", off.StatusCode)
	}

	res, _ := stranger.Post(peer.URL+"/upload?session=nope&index=0", "", nil)
	if res.StatusCode != http.StatusForbidden {
		t.Errorf("upload without permission: %d", res.StatusCode)
	}
	res, _ = http.Get(ui.URL + "/api/state")
	if res.StatusCode != http.StatusForbidden {
		t.Errorf("ui without token: %d", res.StatusCode)
	}
	req, _ := http.NewRequest("GET", ui.URL+"/api/state", nil)
	req.Header.Set("X-Token", a.uiToken)
	req.Host = "evil.example"
	res, _ = http.DefaultClient.Do(req)
	io.Copy(io.Discard, res.Body)
	if res.StatusCode != http.StatusForbidden {
		t.Errorf("foreign host: %d", res.StatusCode)
	}

	for in, want := range map[string]string{
		"../../etc/passwd": "", `..\x`: "", "/etc/passwd": "etc/passwd",
		"a:b?.txt": "a_b_.txt", "CON.txt": "_CON.txt", "x. ": "x",
	} {
		if got, _ := cleanName(in); got != want {
			t.Errorf("cleanName(%q) = %q, want %q", in, got, want)
		}
	}

	// A short body must not leave a file behind.
	if err := a.save(a.settings().Dir, "x", FileMeta{Name: "half.bin", Size: 100}, 0, bytes.NewReader([]byte("abc"))); err == nil {
		t.Error("truncated file accepted")
	}
	if left, _ := os.ReadDir(a.settings().Dir); len(left) != 0 {
		t.Errorf("leftovers: %v", left)
	}
}
