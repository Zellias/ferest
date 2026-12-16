package main

import (
	"testing"
	"time"
)

func TestWindowClosed(t *testing.T) {
	a := newApp("A", t.TempDir())
	if a.windowClosed() {
		t.Fatal("closed right after start")
	}
	a.goodbye()
	a.lastSeen = time.Now().Add(-5 * time.Second)
	if !a.windowClosed() {
		t.Error("goodbye ignored")
	}
	a.awake() // a reload says goodbye and then reports again
	a.lastSeen = time.Now().Add(-5 * time.Second)
	if a.windowClosed() {
		t.Error("closed while the window is open")
	}
	a.lastSeen = time.Now().Add(-4 * time.Minute)
	a.in["x"] = &Incoming{busy: 1}
	if a.windowClosed() {
		t.Error("closed during a transfer")
	}
}
