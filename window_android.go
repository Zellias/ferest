package main

// The Android app is a thin Java shell around this program. They talk over
// standard input/output: the shell reports the network, this side asks the
// shell to do what only an Android app may do.

import (
	"bufio"
	"context"
	"encoding/base64"
	"fmt"
	"net"
	"os"
	"strings"
	"sync"
)

var shell struct {
	sync.Mutex
	nets []*net.IPNet
	dns  string
}

func parseNets(s string) (out []*net.IPNet) {
	for _, c := range strings.Split(s, ",") {
		if ip, n, err := net.ParseCIDR(strings.TrimSpace(c)); err == nil && ip.To4() != nil {
			out = append(out, &net.IPNet{IP: ip.To4(), Mask: n.Mask})
		}
	}
	return
}

func tell(key, value string) {
	shell.Lock()
	defer shell.Unlock()
	switch key {
	case "NET":
		shell.nets = parseNets(value)
	case "DNS":
		shell.dns = value
	}
}

// Android does not let apps list network cards from native code.
func lans() []lan {
	shell.Lock()
	defer shell.Unlock()
	if len(shell.nets) == 0 {
		return nil
	}
	return []lan{{nets: shell.nets}}
}

func init() {
	tell("NET", os.Getenv("FEREST_NET"))
	tell("DNS", os.Getenv("FEREST_DNS"))
	// There is no /etc/resolv.conf either, so look names up at the phone's DNS server.
	net.DefaultResolver = &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
		shell.Lock()
		server := shell.dns
		shell.Unlock()
		if server == "" {
			server = "1.1.1.1"
		}
		var d net.Dialer
		return d.DialContext(ctx, network, net.JoinHostPort(server, "53"))
	}}
}

func alreadyRunning(string, []string) bool { return false } // the Java service keeps a single copy

// runWindow gives the page address to the app and runs until the app goes away.
func runWindow(a *App, link string) {
	a.notify = func() { fmt.Println("ATTENTION") }
	// Android's file apps only show what the system has been told about.
	a.saved = func(file string) { fmt.Println("SAVED " + file) }
	fmt.Println("URL " + link)
	in := bufio.NewScanner(os.Stdin)
	for in.Scan() {
		key, value, _ := strings.Cut(in.Text(), " ")
		switch key {
		case "SHARE":
			a.share([]string{value})
		case "SHARETEXT":
			if text, err := base64.StdEncoding.DecodeString(value); err == nil {
				a.mu.Lock()
				a.draft = string(text)
				a.mu.Unlock()
			}
		default:
			tell(key, value)
		}
	}
}
