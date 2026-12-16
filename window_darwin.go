package main

/*
#cgo CFLAGS: -x objective-c -fobjc-arc
#cgo LDFLAGS: -framework Cocoa -framework WebKit
#include <stdlib.h>
void ferestRun(const char *url);
void ferestAttention(void);
char *ferestChooseFolder(void);
*/
import "C"

import (
	"runtime"
	"unsafe"
)

// Cocoa only works on the process's first thread.
func init() { runtime.LockOSThread() }

func alreadyRunning(string, []string) bool { return false } // macOS itself reopens a running app

var running *App

//export ferestOpenFile
func ferestOpenFile(path *C.char) {
	p := C.GoString(path)
	go running.share([]string{p})
}

// runWindow shows the app window and returns only when the app quits.
func runWindow(a *App, link string) {
	running = a
	a.notify = func() { C.ferestAttention() }
	a.pickFolder = func() (string, error) {
		p := C.ferestChooseFolder()
		if p == nil {
			return "", nil
		}
		defer C.free(unsafe.Pointer(p))
		return C.GoString(p), nil
	}
	url := C.CString(link)
	defer C.free(unsafe.Pointer(url))
	C.ferestRun(url)
}
