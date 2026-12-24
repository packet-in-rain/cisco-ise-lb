package netutil

import (
	"net"
	"strings"
)

// IsIPAssignedLocally inspects local network interfaces to detect whether
// this Load Balancer node currently holds the floating VRRP VIP (MASTER state).
func IsIPAssignedLocally(vip string) bool {
	vip = strings.TrimSpace(vip)
	if vip == "" {
		return true
	}
	target := net.ParseIP(vip)
	if target == nil {
		return false
	}
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return false
	}
	for _, a := range addrs {
		var ip net.IP
		switch v := a.(type) {
		case *net.IPNet:
			ip = v.IP
		case *net.IPAddr:
			ip = v.IP
		}
		if ip != nil && ip.Equal(target) {
			return true
		}
	}
	return false
}
