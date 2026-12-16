package main

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
)

// Android installs the update itself, after asking the user, so this program keeps running.
const quitAfterUpdate = false

func replaceSelf(file string) (func() error, error) {
	dest := filepath.Join(os.Getenv("HOME"), "update.apk")
	src, err := os.Open(file)
	if err != nil {
		return nil, err
	}
	defer src.Close()
	dst, err := os.OpenFile(dest, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return nil, err
	}
	_, err = io.Copy(dst, src)
	if cerr := dst.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return nil, err
	}
	return func() error { fmt.Println("INSTALL " + dest); return nil }, nil
}

func cleanupUpdate() {}
