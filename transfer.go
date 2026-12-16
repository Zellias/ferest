package main

// Saving received files. A file that carries its modification time can be
// continued after a broken connection: its partial copy has a predictable name.

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"
)

const partAge = 7 * 24 * time.Hour

func partName(from string, m FileMeta) string {
	sum := sha256.Sum256(fmt.Appendf(nil, "%s\x00%s\x00%d\x00%d", from, m.Name, m.Size, m.Mod))
	return ".ferest-" + hex.EncodeToString(sum[:12]) + ".part"
}

// partial reports how much of a file is already here from an earlier attempt.
func partial(dir, from string, m FileMeta) int64 {
	if m.Mod <= 0 {
		return 0
	}
	info, err := os.Lstat(filepath.Join(dir, partName(from, m)))
	if err != nil || !info.Mode().IsRegular() || info.Size() > m.Size {
		return 0
	}
	return info.Size()
}

// cleanParts forgets partial files nobody came back for.
func cleanParts(dir string) {
	found, _ := os.ReadDir(dir)
	for _, e := range found {
		if info, err := e.Info(); err == nil && strings.HasPrefix(e.Name(), ".ferest-") &&
			strings.HasSuffix(e.Name(), ".part") && time.Since(info.ModTime()) > partAge {
			os.Remove(filepath.Join(dir, e.Name()))
		}
	}
}

// save writes one file under dir without ever overwriting an existing one.
// offset is how much of it an earlier attempt already delivered.
func (a *App) save(dir, from string, meta FileMeta, offset int64, body io.Reader) error {
	name, ok := cleanName(meta.Name)
	if !ok || offset < 0 || offset > meta.Size {
		return errors.New("bad file")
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

	tmp, keep := ".ferest-"+token(6)+".part", false
	if meta.Mod > 0 {
		resumable := partName(from, meta)
		full := filepath.Join(dir, resumable)
		a.mu.Lock()
		if !a.parts[full] { // the same file may be arriving twice at once
			a.parts[full] = true
			tmp, keep = resumable, true
			defer func() {
				a.mu.Lock()
				delete(a.parts, full)
				a.mu.Unlock()
			}()
		}
		a.mu.Unlock()
	}
	flags := os.O_WRONLY | os.O_CREATE | os.O_TRUNC
	if offset > 0 {
		info, err := root.Lstat(tmp)
		if err != nil || !keep || !info.Mode().IsRegular() || info.Size() != offset {
			return errors.New("nothing to continue")
		}
		flags = os.O_WRONLY | os.O_APPEND
	} else if info, err := root.Lstat(tmp); err == nil && !info.Mode().IsRegular() {
		return errors.New("bad partial file")
	}
	f, err := root.OpenFile(tmp, flags, 0o644)
	if err != nil {
		return err
	}
	if !keep {
		defer root.Remove(tmp) // no-op after a successful rename
	}

	want := meta.Size - offset
	n, err := io.Copy(f, io.LimitReader(body, want+1))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if n > want {
		root.Remove(tmp)
		return errors.New("more data than announced")
	}
	if err != nil {
		return err
	}
	if n != want {
		return fmt.Errorf("size mismatch: got %d, want %d", offset+n, meta.Size)
	}

	ext := path.Ext(name)
	stem := strings.TrimSuffix(name, ext)
	final := name
	a.mu.Lock() // so two transfers cannot pick the same free name
	defer a.mu.Unlock()
	for i := 1; ; i++ {
		if _, err := root.Lstat(final); errors.Is(err, fs.ErrNotExist) {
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
