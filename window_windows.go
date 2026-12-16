package main

import (
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// chooseFolder shows the Windows folder dialog; an empty result means it was cancelled.
func chooseFolder() (string, error) {
	cmd := exec.Command("powershell", "-NoProfile", "-STA", "-Command",
		`[Console]::OutputEncoding=[Text.Encoding]::UTF8; Add-Type -AssemblyName System.Windows.Forms; `+
			`$o=New-Object System.Windows.Forms.Form -Property @{TopMost=$true}; `+
			`$d=New-Object System.Windows.Forms.FolderBrowserDialog; `+
			`if($d.ShowDialog($o) -eq 'OK'){[Console]::Write($d.SelectedPath)}`)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	out, err := cmd.Output()
	return strings.TrimSpace(string(out)), err
}

// openWindow shows the page as its own app window using Edge (part of Windows) or Chrome.
func openWindow(link string) {
	for _, root := range []string{os.Getenv("ProgramFiles(x86)"), os.Getenv("ProgramFiles"), os.Getenv("LocalAppData")} {
		for _, exe := range []string{`Microsoft\Edge\Application\msedge.exe`, `Google\Chrome\Application\chrome.exe`} {
			p := filepath.Join(root, exe)
			if _, err := os.Stat(p); root == "" || err != nil {
				continue
			}
			cmd := exec.Command(p, "--app="+link, "--user-data-dir="+filepath.Join(configDir(), "window"),
				"--no-first-run", "--no-default-browser-check", "--window-size=720,820")
			if cmd.Start() == nil {
				go cmd.Wait()
				return
			}
		}
	}
	openPath(link)
}

// alreadyRunning reopens the window of a running copy, so a second launch does not start another.
func alreadyRunning(uiAddr string, files []string) bool {
	saved, err := os.ReadFile(filepath.Join(configDir(), "instance"))
	if err != nil {
		return false
	}
	link := strings.TrimSpace(string(saved))
	base, token, ok := strings.Cut(link, "/#")
	if !ok || base != "http://"+uiAddr {
		return false
	}
	req, err := http.NewRequest("GET", base+"/api/state", nil)
	if err != nil {
		return false
	}
	req.Header.Set("X-Token", token)
	res, err := (&http.Client{Timeout: time.Second}).Do(req)
	if err != nil {
		return false
	}
	res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return false
	}
	handOver(base, token, files)
	openWindow(link)
	return true
}

// runWindow opens the window and quits the program once it has been closed.
func runWindow(a *App, link string) {
	a.pickFolder = chooseFolder
	if err := os.WriteFile(filepath.Join(configDir(), "instance"), []byte(link), 0o600); err != nil {
		log.Println(err)
	}
	openWindow(link)
	last := time.Now()
	for now := range time.Tick(time.Second) {
		if now.Sub(last) > 30*time.Second {
			a.awake() // the computer was asleep; give the window time to report again
		}
		last = now
		if a.windowClosed() {
			return
		}
	}
}
