package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

func run(name string, args ...string) error {
	if out, err := exec.Command(name, args...).CombinedOutput(); err != nil {
		return fmt.Errorf("%s: %v: %s", name, err, out)
	}
	return nil
}

const quitAfterUpdate = true

// replaceSelf swaps the running Ferest.app for the one inside the disk image.
func replaceSelf(dmg string) (func() error, error) {
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	app := filepath.Dir(filepath.Dir(filepath.Dir(exe)))
	if !strings.HasSuffix(app, ".app") {
		return nil, errors.New("not running from an app bundle")
	}
	mount, err := os.MkdirTemp("", "ferest-mount-*")
	if err != nil {
		return nil, err
	}
	defer os.Remove(mount)
	if err := run("hdiutil", "attach", dmg, "-nobrowse", "-readonly", "-mountpoint", mount); err != nil {
		return nil, err
	}
	defer run("hdiutil", "detach", mount, "-force")

	staged, old := app+".new", app+".old"
	os.RemoveAll(staged)
	os.RemoveAll(old)
	defer os.RemoveAll(staged)
	if err := run("ditto", filepath.Join(mount, "Ferest.app"), staged); err != nil {
		return nil, err
	}
	if err := run("codesign", "--verify", "--deep", "--strict", staged); err != nil {
		return nil, err
	}
	if err := os.Rename(app, old); err != nil {
		return nil, err
	}
	if err := os.Rename(staged, app); err != nil {
		os.Rename(old, app)
		return nil, err
	}
	os.RemoveAll(old)
	return func() error { return run("open", "-n", app, "--args", "-updated") }, nil
}

func cleanupUpdate() {}
