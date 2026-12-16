package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func pair(t *testing.T, a *App, aui string, b *App, remember bool) {
	t.Helper()
	if err := a.probe("127.0.0.1:" + strconv.Itoa(b.port)); err != nil {
		t.Fatal(err)
	}
	go func() {
		for range 500 {
			b.mu.Lock()
			var id, code string
			for k, q := range b.requests {
				id, code = k, q.Code
			}
			b.mu.Unlock()
			a.mu.Lock()
			shown := a.pending[b.id]
			a.mu.Unlock()
			if id != "" {
				if shown != code || len(code) != 4 {
					t.Errorf("codes differ: %q and %q", shown, code)
				}
				b.answer(id, true, remember)
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	}()
	if code := a.connect(t.Context(), b.id); code != 200 {
		t.Fatalf("connect: %d", code)
	}
}

func TestIdentity(t *testing.T) {
	file := filepath.Join(t.TempDir(), "identity.pem")
	one, err := loadIdentity(file)
	if err != nil {
		t.Fatal(err)
	}
	two, _ := loadIdentity(file)
	if fingerprint(one.Certificate[0]) != fingerprint(two.Certificate[0]) {
		t.Error("identity changed between runs")
	}
	a, _, _ := node(t, "A")
	b, bs, _ := node(t, "B")
	if _, err := a.client(a.id).Get(bs.URL + "/info"); err == nil {
		t.Error("another device was accepted in place of the expected one")
	}
	res, err := a.client(b.id).Get(bs.URL + "/info")
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	// Skipping the hello step is refused.
	res, err = a.client(b.id).Post(bs.URL+"/connect", "application/json", strings.NewReader(`{"peer":{"app":"ferest","port":1},"nonce":"00"}`))
	if err != nil {
		t.Fatal(err)
	}
	if res.StatusCode != http.StatusBadRequest {
		t.Errorf("connect without hello: %d", res.StatusCode)
	}
}

func TestTrust(t *testing.T) {
	a, _, aui := node(t, "A")
	b, _, _ := node(t, "B")
	pair(t, a, aui.URL, b, true)
	if b.settings().Trusted[a.id] != "A" || a.settings().Remember[b.id] != "B" {
		t.Fatalf("not remembered: %v %v", b.settings().Trusted, a.settings().Remember)
	}
	if a.settings().Trusted[b.id] != "" {
		t.Error("the asking side must not start trusting the other one")
	}
	// After a restart there are no links, and no question is asked.
	a.links, b.links = map[string]*link{}, map[string]*link{}
	a.tried = map[string]time.Time{}
	a.autoConnect()
	for i := 0; ; i++ {
		a.mu.Lock()
		ok := a.links[b.id] != nil
		a.mu.Unlock()
		if ok {
			break
		}
		if i > 500 {
			t.Fatal("did not reconnect")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !a.idle() {
		t.Error("a remembered device must not hold back updates")
	}
	// Forgetting ends the trust.
	call(t, a, aui, "/api/forget?peer="+b.id, nil)
	if len(a.settings().Remember) != 0 || len(a.links) != 0 || len(b.links) != 0 {
		t.Error("still remembered or connected")
	}
}

type broken struct {
	io.Reader
}

func (b broken) Read(p []byte) (int, error) {
	n, err := b.Reader.Read(p)
	if err == io.EOF {
		err = io.ErrUnexpectedEOF
	}
	return n, err
}

func TestResume(t *testing.T) {
	a, _, aui := node(t, "A")
	b, _, _ := node(t, "B")
	pair(t, a, aui.URL, b, false)
	dir := b.settings().Dir
	data := bytes.Repeat([]byte("0123456789"), 1000)
	meta := FileMeta{Name: "d/video.bin", Size: int64(len(data)), Mod: 1700000000000}
	if err := b.save(dir, a.id, meta, 0, broken{bytes.NewReader(data[:4000])}); err == nil {
		t.Fatal("broken transfer accepted")
	}
	if got := partial(dir, a.id, meta); got != 4000 {
		t.Fatalf("partial: %d", got)
	}
	if partial(dir, "someone else", meta) != 0 {
		t.Error("another sender may continue the file")
	}
	offer, _ := json.Marshal(map[string]any{"peer": b.id, "files": []FileMeta{meta}})
	req, _ := http.NewRequest("POST", aui.URL+"/api/offer", bytes.NewReader(offer))
	req.Header.Set("X-Token", a.uiToken)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		ID      string
		Offsets []int64
	}
	json.NewDecoder(res.Body).Decode(&got)
	res.Body.Close()
	if len(got.Offsets) != 1 || got.Offsets[0] != 4000 {
		t.Fatalf("offsets: %v", got.Offsets)
	}
	q := url.Values{"id": {got.ID}, "index": {"0"}, "offset": {"4000"}}
	if code, _ := call(t, a, aui, "/api/send?"+q.Encode(), data[4000:]); code != 200 {
		t.Fatalf("send: %d", code)
	}
	if saved, _ := os.ReadFile(filepath.Join(dir, "d", "video.bin")); !bytes.Equal(saved, data) {
		t.Error("wrong content after resume")
	}
	if left, _ := filepath.Glob(filepath.Join(dir, ".ferest-*")); len(left) != 0 {
		t.Errorf("leftovers: %v", left)
	}
	if err := b.save(dir, a.id, meta, 5, bytes.NewReader(data[5:])); err == nil {
		t.Error("continued a file that is not there")
	}
}

func TestShareAndText(t *testing.T) {
	a, _, aui := node(t, "A")
	b, _, _ := node(t, "B")
	pair(t, a, aui.URL, b, false)

	src := filepath.Join(t.TempDir(), "album")
	os.MkdirAll(src, 0o755)
	os.WriteFile(filepath.Join(src, "one.txt"), []byte("one"), 0o644)
	a.share([]string{src, src})
	if len(a.outbox) != 1 || a.outbox[0].Name != "album/one.txt" {
		t.Fatalf("outbox: %+v", a.outbox)
	}
	s := a.outbox[0]
	offer, _ := json.Marshal(map[string]any{"peer": b.id, "files": []FileMeta{{Name: s.Name, Size: s.Size, Mod: s.Mod}}})
	code, res := 0, map[string]string{}
	req, _ := http.NewRequest("POST", aui.URL+"/api/offer", bytes.NewReader(offer))
	req.Header.Set("X-Token", a.uiToken)
	r, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	json.NewDecoder(r.Body).Decode(&out)
	res["id"], _ = out["id"].(string)
	code, _ = call(t, a, aui, "/api/send?id="+res["id"]+"&index=0&staged="+s.ID, nil)
	if code != 200 {
		t.Fatalf("send queued file: %d", code)
	}
	if got, _ := os.ReadFile(filepath.Join(b.settings().Dir, "album", "one.txt")); string(got) != "one" {
		t.Errorf("content: %q", got)
	}

	if code, _ := call(t, a, aui, "/api/text?peer="+b.id, []byte(`{"text":"https://example.com/x"}`)); code != 200 {
		t.Fatalf("text: %d", code)
	}
	if len(b.texts) != 1 || !b.texts[0].Link || b.texts[0].From != "A" {
		t.Errorf("texts: %+v", b.texts)
	}
	for _, bad := range []string{"file:///etc/passwd", "javascript:alert(1)", "http://a b"} {
		if isLink(bad) {
			t.Error("treated as a link:", bad)
		}
	}
}

func TestBrowserMode(t *testing.T) {
	if localIP() == nil {
		t.Skip("no local network")
	}
	a, _, aui := node(t, "A")
	if code, _ := call(t, a, aui, "/api/web/start", nil); code != 200 {
		t.Fatalf("start: %d", code)
	}
	defer a.stopWeb()
	address := a.webState().URL
	u, _ := url.Parse(address)
	local := "http://127.0.0.1:" + u.Port() + u.Path

	get := func(link string) (int, []byte) {
		res, err := http.Get(link)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		body, _ := io.ReadAll(res.Body)
		return res.StatusCode, body
	}
	if code, _ := get("http://127.0.0.1:" + u.Port() + "/w/guess"); code != 404 {
		t.Errorf("wrong secret: %d", code)
	}
	res, err := http.Post(local+"/upload?name="+url.QueryEscape("../../عکس.jpg"), "", strings.NewReader("pixels"))
	if err != nil || res.StatusCode != 200 {
		t.Fatalf("upload: %v %v", err, res.Status)
	}
	if got, _ := os.ReadFile(filepath.Join(a.settings().Dir, "عکس.jpg")); string(got) != "pixels" {
		t.Errorf("upload content: %q", got)
	}
	if code, _ := call(t, a, aui, "/api/web/add?name=report.pdf", []byte("pdf")); code != 200 {
		t.Fatalf("add: %d", code)
	}
	if code, body := get(local + "/files/" + a.webState().Files[0].ID); code != 200 || string(body) != "pdf" {
		t.Errorf("download: %d %q", code, body)
	}
	a.stopWeb()
	if _, err := http.Get(local); err == nil {
		t.Error("still reachable after stop")
	}
}
