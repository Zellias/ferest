package main

import (
	"io"
	"os"
	"os/exec"
)

const quitAfterUpdate = true

// replaceSelf swaps Ferest.exe: Windows allows renaming a running program, not overwriting it.
func replaceSelf(file string) (func() error, error) {
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	fresh, old := exe+".new", exe+".old"
	src, err := os.Open(file)
	if err != nil {
		return nil, err
	}
	defer src.Close()
	dst, err := os.OpenFile(fresh, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o755)
	if err != nil {
		return nil, err
	}
	_, err = io.Copy(dst, src)
	if cerr := dst.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(fresh)
		return nil, err
	}
	os.Remove(old)
	if err := os.Rename(exe, old); err != nil {
		return nil, err
	}
	if err := os.Rename(fresh, exe); err != nil {
		os.Rename(old, exe)
		return nil, err
	}
	return func() error { return exec.Command(exe, "-updated").Start() }, nil
}

// cleanupUpdate removes the previous version left behind by an update.
func cleanupUpdate() {
	if exe, err := os.Executable(); err == nil {
		os.Remove(exe + ".old")
	}
}
