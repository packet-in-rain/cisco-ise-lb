//go:build !linux

package netutil

import (
	"context"
	"errors"
	"net"
)

// ListenUDP binds a standard UDP socket on non-Linux hosts (for local lab testing).
func ListenUDP(bindAddr string, freebind, transparent bool) (*net.UDPConn, error) {
	if transparent {
		return nil, errors.New("transparent_source_ip (IP_TRANSPARENT) is only supported on Linux; set transparent_source_ip: false for local lab testing")
	}
	addr, err := net.ResolveUDPAddr("udp4", bindAddr)
	if err != nil {
		return nil, err
	}
	return net.ListenUDP("udp4", addr)
}

// ListenTCP binds a standard TCP listener on non-Linux hosts.
func ListenTCP(bindAddr string, freebind bool) (net.Listener, error) {
	return net.Listen("tcp4", bindAddr)
}

// DialTransparentUDP opens an upstream UDP socket (standard on non-Linux when transparent is false).
func DialTransparentUDP(clientIP, localBindIP net.IP, backendAddr *net.UDPAddr, transparent bool) (*net.UDPConn, error) {
	if transparent {
		return nil, errors.New("transparent_source_ip (IP_TRANSPARENT) is only supported on Linux")
	}
	var laddr *net.UDPAddr
	if ip := selectFallbackLocalIP(localBindIP, backendAddr.IP); ip != nil {
		laddr = &net.UDPAddr{IP: ip, Port: 0}
	}
	return net.DialUDP("udp4", laddr, backendAddr)
}

// DialTransparentTCP opens an upstream TCP socket (standard on non-Linux when transparent is false).
func DialTransparentTCP(ctx context.Context, clientIP, localBindIP net.IP, backendAddr string, transparent bool) (net.Conn, error) {
	if transparent {
		return nil, errors.New("transparent_source_ip (IP_TRANSPARENT) is only supported on Linux")
	}
	var d net.Dialer
	host, _, _ := net.SplitHostPort(backendAddr)
	if ip := selectFallbackLocalIP(localBindIP, net.ParseIP(host)); ip != nil {
		d.LocalAddr = &net.TCPAddr{IP: ip, Port: 0}
	}
	return d.DialContext(ctx, "tcp4", backendAddr)
}
