package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// version is set by the release build; "0.0.0" means a development build that never updates itself.
var version = "0.0.0"

var (
	releaseAPI     = "https://api.github.com/repos/Zellias/ferest/releases/latest"
	downloadPrefix = "https://github.com/Zellias/ferest/releases/download/"
	// Updates come from the internet, so unlike LAN traffic they honour the system proxy.
	webClient = &http.Client{Timeout: 10 * time.Minute}
)

const maxDownload = 200 << 20

type asset struct {
	Name   string `json:"name"`
	URL    string `json:"browser_download_url"`
	Digest string `json:"digest"` // "sha256:..."
}

type Update struct {
	Latest string `json:"latest"`
	Status string `json:"status"` // "", checking, current, available, installing, restarting, failed
	Error  string `json:"error"`
	asset  asset
}

func assetName() string {
	if runtime.GOOS == "android" {
		return "Ferest-Android.apk"
	}
	if runtime.GOOS == "darwin" {
		return "Ferest-Mac.dmg"
	}
	return "Ferest.exe"
}

// newer reports whether version tag a (like "v1.2.0") is higher than b.
func newer(a, b string) bool {
	parse := func(v string) (out [3]int) {
		for i, p := range strings.SplitN(strings.TrimPrefix(v, "v"), ".", 3) {
			out[i], _ = strconv.Atoi(p)
		}
		return
	}
	x, y := parse(a), parse(b)
	for i := range x {
		if x[i] != y[i] {
			return x[i] > y[i]
		}
	}
	return false
}

func (a *App) setUpdate(edit func(*Update)) {
	a.mu.Lock()
	edit(&a.update)
	a.mu.Unlock()
}

// latestRelease asks GitHub for the newest version and this system's download.
func latestRelease() (tag string, file asset, err error) {
	req, err := http.NewRequest("GET", releaseAPI, nil)
	if err != nil {
		return "", file, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	res, err := webClient.Do(req)
	if err != nil {
		return "", file, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return "", file, fmt.Errorf("GitHub answered %d", res.StatusCode)
	}
	var rel struct {
		Tag    string  `json:"tag_name"`
		Assets []asset `json:"assets"`
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&rel); err != nil {
		return "", file, err
	}
	for _, f := range rel.Assets {
		if f.Name == assetName() {
			return rel.Tag, f, nil
		}
	}
	return "", file, errors.New("the release has no download for this system")
}

func (a *App) busyUpdating() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.update.Status == "installing" || a.update.Status == "restarting"
}

func (a *App) checkUpdate() {
	if a.busyUpdating() {
		return
	}
	a.setUpdate(func(u *Update) { u.Status, u.Error = "checking", "" })
	tag, file, err := latestRelease()
	a.setUpdate(func(u *Update) {
		switch {
		case err != nil:
			u.Status, u.Error = "failed", "check"
			log.Println("update check:", err)
		case newer(tag, version):
			u.Status, u.Latest, u.asset = "available", tag, file
		default:
			u.Status, u.Latest = "current", tag
		}
	})
}

// download fetches a release file and refuses it unless it matches GitHub's checksum.
func download(file asset) (string, error) {
	want, ok := strings.CutPrefix(file.Digest, "sha256:")
	if !ok || !strings.HasPrefix(file.URL, downloadPrefix) {
		return "", errors.New("release file cannot be verified")
	}
	res, err := webClient.Get(file.URL)
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return "", fmt.Errorf("download answered %d", res.StatusCode)
	}
	out, err := os.CreateTemp("", "ferest-*"+path.Ext(file.Name))
	if err != nil {
		return "", err
	}
	sum := sha256.New()
	_, err = io.Copy(io.MultiWriter(out, sum), io.LimitReader(res.Body, maxDownload))
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err == nil && hex.EncodeToString(sum.Sum(nil)) != want {
		err = errors.New("checksum mismatch")
	}
	if err != nil {
		os.Remove(out.Name())
		return "", err
	}
	return out.Name(), nil
}

// installUpdate replaces the program with the newer release and restarts it.
func (a *App) installUpdate() {
	a.mu.Lock()
	file := a.update.asset
	if a.update.Status != "available" && !(a.update.Status == "failed" && file.URL != "") {
		a.mu.Unlock()
		return
	}
	a.update.Status, a.update.Error = "installing", ""
	a.mu.Unlock()

	restart, err := func() (func() error, error) {
		got, err := download(file)
		if err != nil {
			return nil, err
		}
		defer os.Remove(got)
		return replaceSelf(got)
	}()
	if err == nil {
		a.setUpdate(func(u *Update) { u.Status = "restarting" })
		time.Sleep(2 * time.Second) // let the window show it
		if err = restart(); err == nil {
			if quitAfterUpdate {
				os.Exit(0)
			}
			a.setUpdate(func(u *Update) { u.Status = "available" })
			return
		}
	}
	log.Println("update:", err)
	a.setUpdate(func(u *Update) { u.Status, u.Error = "failed", "install" })
}

// idle means nobody would be interrupted by a restart. Remembered devices
// reconnect by themselves, so they do not hold an update back.
func (a *App) idle() bool {
	cfg, web := a.settings(), a.webState()
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, t := range a.in {
		if t.Status == "active" {
			return false
		}
	}
	for id := range a.links {
		_, trusted := cfg.Trusted[id]
		_, remembered := cfg.Remember[id]
		if !trusted && !remembered {
			return false
		}
	}
	return web == nil && len(a.requests) == 0 && len(a.outbox) == 0
}

// autoUpdate looks for a new release now and every few hours.
func (a *App) autoUpdate() {
	if version == "0.0.0" {
		return
	}
	var checked time.Time
	tried := ""
	for ; ; time.Sleep(time.Minute) {
		if time.Since(checked) > 6*time.Hour {
			checked, tried = time.Now(), ""
			a.checkUpdate()
		}
		a.mu.Lock()
		status, latest := a.update.Status, a.update.Latest
		a.mu.Unlock()
		if status == "available" && latest != tried && a.settings().AutoUpdate && a.idle() {
			tried = latest
			a.installUpdate()
		}
	}
}
