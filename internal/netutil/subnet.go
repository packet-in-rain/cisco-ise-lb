package netutil

import (
	"net"
	"strings"
)

// ShouldUseTransparent decides whether to spoof the client's real IP via IP_TRANSPARENT.
// When sameSubnetFallback is true, requests from clients inside the same local subnet as the
// Cisco ISE backend (either configuredCIDR or any non-loopback local interface subnet containing
// the backend/local/vip IP) automatically fall back to non-transparent proxying from node.local_ip,
// preventing ISE from bypassing the LB gateway over Layer 2.
func ShouldUseTransparent(transparentEnabled, sameSubnetFallback bool, configuredCIDR, localIPStr, vipStr string, clientIP, backendIP net.IP) bool {
	if !transparentEnabled {
		return false
	}
	if !sameSubnetFallback {
		return true
	}
	return shouldUseTransparentWithAddrs(configuredCIDR, localIPStr, vipStr, clientIP, backendIP, localInterfaceIPNets())
}

func shouldUseTransparentWithAddrs(configuredCIDR, localIPStr, vipStr string, clientIP, backendIP net.IP, ifaceNets []*net.IPNet) bool {
	cIP := clientIP.To4()
	if cIP == nil {
		return true
	}

	if cidr := strings.TrimSpace(configuredCIDR); cidr != "" {
		if _, ipNet, err := net.ParseCIDR(cidr); err == nil && ipNet.Contains(cIP) {
			return false
		}
	}

	bIP := backendIP.To4()
	lIP := net.ParseIP(strings.TrimSpace(localIPStr)).To4()
	vIP := net.ParseIP(strings.TrimSpace(vipStr)).To4()

	for _, ipNet := range ifaceNets {
		if ipNet == nil || ipNet.IP == nil || ipNet.IP.IsLoopback() {
			continue
		}
		if !ipNet.Contains(cIP) {
			continue
		}
		if (bIP != nil && ipNet.Contains(bIP)) ||
			(lIP != nil && ipNet.Contains(lIP)) ||
			(vIP != nil && ipNet.Contains(vIP)) {
			return false
		}
	}
	return true
}

func localInterfaceIPNets() []*net.IPNet {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return nil
	}
	out := make([]*net.IPNet, 0, len(addrs))
	for _, a := range addrs {
		if ipNet, ok := a.(*net.IPNet); ok && ipNet.IP != nil {
			out = append(out, ipNet)
		}
	}
	return out
}

// selectFallbackLocalIP returns localBindIP as IPv4 if it is safe to bind when dialing backendIP
// without IP_TRANSPARENT (avoiding loopback/non-loopback mismatch).
func selectFallbackLocalIP(localBindIP, backendIP net.IP) net.IP {
	lIP := localBindIP.To4()
	if lIP == nil || lIP.IsUnspecified() {
		return nil
	}
	bIP := backendIP.To4()
	if bIP != nil && lIP.IsLoopback() != bIP.IsLoopback() {
		return nil
	}
	return lIP
}
