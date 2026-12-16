//go:build !windows

package main

const hasShellMenu = false

// macOS gets its right-click entry from the app bundle, Android from its manifest.
func setShellMenu(bool) error { return nil }
