package main

import (
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"unicode"
)

// Settings are the choices the user can change; they survive restarts.
type Settings struct {
	Name       string `json:"name"`
	Dir        string `json:"dir"`
	AutoUpdate bool   `json:"autoUpdate"`
	ShellMenu  bool   `json:"shellMenu"`
	// Device id to name. Trusted devices may connect without asking;
	// remembered ones are connected to whenever they show up.
	Trusted  map[string]string `json:"trusted"`
	Remember map[string]string `json:"remember"`
}

// withMaps returns a copy with its own, non-nil device lists.
func (s Settings) withMaps() Settings {
	trusted, remember := map[string]string{}, map[string]string{}
	maps.Copy(trusted, s.Trusted)
	maps.Copy(remember, s.Remember)
	s.Trusted, s.Remember = trusted, remember
	return s
}

func configDir() string {
	base, err := os.UserConfigDir()
	if err != nil {
		base = os.TempDir()
	}
	dir := filepath.Join(base, "Ferest")
	os.MkdirAll(dir, 0o700)
	return dir
}

// loadSettings returns the saved settings, keeping the given defaults for anything missing.
func loadSettings(file string, s Settings) Settings {
	def := s
	if data, err := os.ReadFile(file); err == nil && json.Unmarshal(data, &s) != nil {
		return def
	}
	s = s.withMaps()
	if s.Name == "" {
		s.Name = def.Name
	}
	if s.Dir == "" {
		s.Dir = def.Dir
	}
	return s
}

func (a *App) settings() Settings {
	a.cfgMu.RLock()
	defer a.cfgMu.RUnlock()
	return a.cfg
}

// change applies an edit and writes it to disk.
func (a *App) change(edit func(*Settings)) error {
	a.cfgMu.Lock()
	defer a.cfgMu.Unlock()
	next := a.cfg.withMaps() // readers may still hold the old lists
	edit(&next)
	if a.cfgFile != "" {
		data, err := json.MarshalIndent(next, "", "  ")
		if err != nil {
			return err
		}
		if err := os.WriteFile(a.cfgFile, data, 0o600); err != nil {
			return err
		}
	}
	a.cfg = next
	return nil
}

// cleanNick tidies a nickname: no control or direction-override characters, at most 30 letters.
func cleanNick(s string) (string, error) {
	s = strings.TrimSpace(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Bidi_Control, r) {
			return -1
		}
		return r
	}, s))
	if r := []rune(s); len(r) > 30 {
		s = strings.TrimSpace(string(r[:30]))
	}
	if s == "" {
		return "", errors.New("empty name")
	}
	return s, nil
}

// writable reports whether files can be created in dir.
func writable(dir string) bool {
	f, err := os.CreateTemp(dir, ".ferest-test-*")
	if err != nil {
		return false
	}
	f.Close()
	return os.Remove(f.Name()) == nil
}
