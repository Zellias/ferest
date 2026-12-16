//go:build !android

package main

import "net"

// lans lists the real network cards and their IPv4 networks; VPN tunnels (point-to-point) are left out.
func lans() []lan {
	var out []lan
	ifaces, _ := net.Interfaces()
	for _, i := range ifaces {
		if i.Flags&net.FlagUp == 0 || i.Flags&(net.FlagLoopback|net.FlagPointToPoint) != 0 {
			continue
		}
		l := lan{ifi: &i}
		addrs, _ := i.Addrs()
		for _, ad := range addrs {
			if n, ok := ad.(*net.IPNet); ok && n.IP.To4() != nil && !n.IP.IsLinkLocalUnicast() {
				l.nets = append(l.nets, n)
			}
		}
		if len(l.nets) > 0 {
			out = append(out, l)
		}
	}
	return out
}
