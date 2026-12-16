package main

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestSettings(t *testing.T) {
	file := filepath.Join(t.TempDir(), "config.json")
	def := Settings{Name: "pc", Dir: "/d", AutoUpdate: true}.withMaps()
	if got := loadSettings(file, def); !reflect.DeepEqual(got, def) {
		t.Fatalf("no file: %+v", got)
	}
	a := newApp("pc", "/d")
	a.cfg, a.cfgFile = def, file
	a.change(func(s *Settings) { s.Name, s.AutoUpdate = "علی", false })
	if got := loadSettings(file, def); !reflect.DeepEqual(got, Settings{Name: "علی", Dir: "/d"}.withMaps()) {
		t.Errorf("saved: %+v", got)
	}
	for in, want := range map[string]string{"  Ali \n": "Ali", "a‮b": "ab", strings.Repeat("x", 50): strings.Repeat("x", 30), " ": ""} {
		if got, _ := cleanNick(in); got != want {
			t.Errorf("cleanNick(%q) = %q", in, got)
		}
	}
}

func TestUpdate(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want bool
	}{{"v1.1.0", "1.0.0", true}, {"v1.0.0", "1.0.0", false}, {"v1.0.10", "1.0.9", true}, {"v1.0.0", "1.1.0", false}} {
		if newer(c.a, c.b) != c.want {
			t.Errorf("newer(%s, %s)", c.a, c.b)
		}
	}

	body := []byte("new program")
	sum := sha256.Sum256(body)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write(body) }))
	defer srv.Close()
	old := downloadPrefix
	downloadPrefix = srv.URL + "/"
	defer func() { downloadPrefix = old }()

	good := asset{Name: "Ferest.exe", URL: srv.URL + "/f", Digest: "sha256:" + hex.EncodeToString(sum[:])}
	got, err := download(good)
	if err != nil {
		t.Fatal(err)
	}
	os.Remove(got)
	for name, bad := range map[string]asset{
		"wrong checksum": {URL: good.URL, Digest: "sha256:00"},
		"no checksum":    {URL: good.URL},
		"other address":  {URL: "https://example.com/f", Digest: good.Digest},
	} {
		if _, err := download(bad); err == nil {
			t.Error("accepted:", name)
		}
	}
}
