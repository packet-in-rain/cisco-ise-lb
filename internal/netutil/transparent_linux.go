//go:build linux

package netutil

import (
	"context"
	"fmt"
	"net"
	"syscall"
)

const (
	ipFreebind          = 15 // IP_FREEBIND
	ipTransparent       = 19 // IP_TRANSPARENT
	ipBindAddressNoPort = 24 // IP_BIND_ADDRESS_NO_PORT
)

// ListenUDP binds a UDP socket with optional IP_FREEBIND (for binding VRRP VIP on BACKUP)
// and IP_TRANSPARENT.
func ListenUDP(bindAddr string, freebind, transparent bool) (*net.UDPConn, error) {
	lc := net.ListenConfig{
		Control: func(network, address string, c syscall.RawConn) error {
			var sockErr error
			err := c.Control(func(fd uintptr) {
				if e := syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_REUSEADDR, 1); e != nil {
					sockErr = fmt.Errorf("setsockopt SO_REUSEADDR: %w", e)
					return
				}
				if freebind {
					if e := syscall.SetsockoptInt(int(fd), syscall.IPPROTO_IP, ipFreebind, 1); e != nil {
						sockErr = fmt.Errorf("setsockopt IP_FREEBIND: %w", e)
						return
					}
				}
				if transparent {
					if e := syscall.SetsockoptInt(int(fd), syscall.IPPROTO_IP, ipTransparent, 1); e != nil {
						sockErr = fmt.Errorf("setsockopt IP_TRANSPARENT (requires CAP_NET_ADMIN): %w", e)
						return
					}
				}
			})
			if err != nil {
				return err
			}
			return sockErr
		},
	}

	pc, err := lc.ListenPacket(context.Background(), "udp4", bindAddr)
	if err != nil {
		return nil, err
	}
	conn, ok := pc.(*net.UDPConn)
	if !ok {
		pc.Close()
		return nil, fmt.Errorf("expected *net.UDPConn, got %T", pc)
	}
	return conn, nil
}

// ListenTCP binds a TCP listener with optional IP_FREEBIND for VRRP VIP readiness.
func ListenTCP(bindAddr string, freebind bool) (net.Listener, error) {
	lc := net.ListenConfig{
		Control: func(network, address string, c syscall.RawConn) error {
			var sockErr error
			err := c.Control(func(fd uintptr) {
				if e := syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_REUSEADDR, 1); e != nil {
					sockErr = fmt.Errorf("setsockopt SO_REUSEADDR: %w", e)
					return
				}
				if freebind {
					if e := syscall.SetsockoptInt(int(fd), syscall.IPPROTO_IP, ipFreebind, 1); e != nil {
						sockErr = fmt.Errorf("setsockopt IP_FREEBIND: %w", e)
						return
					}
				}
			})
			if err != nil {
				return err
			}
			return sockErr
		},
	}
	return lc.Listen(context.Background(), "tcp4", bindAddr)
}

// DialTransparentUDP opens an upstream UDP socket to an ISE node.
// When transparent is true, binds the non-local NAD/Switch IP via IP_TRANSPARENT
// so Cisco ISE sees the real switch IP without inbound SNAT.
// When transparent is false (e.g. same-subnet fallback), binds localBindIP if valid
// so Cisco ISE replies back to the registered LB real IP instead of bypassing over Layer 2.
func DialTransparentUDP(clientIP, localBindIP net.IP, backendAddr *net.UDPAddr, transparent bool) (*net.UDPConn, error) {
	if !transparent {
		var laddr *net.UDPAddr
		if ip := selectFallbackLocalIP(localBindIP, backendAddr.IP); ip != nil {
			laddr = &net.UDPAddr{IP: ip, Port: 0}
		}
		return net.DialUDP("udp4", laddr, backendAddr)
	}
	ip4 := clientIP.To4()
	if ip4 == nil {
		return nil, fmt.Errorf("transparent UDP requires IPv4 client IP, got %v", clientIP)
	}
	d := net.Dialer{
		LocalAddr: &net.UDPAddr{IP: ip4, Port: 0},
		Control: func(network, address string, c syscall.RawConn) error {
			var sockErr error
			err := c.Control(func(fd uintptr) {
				if e := syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_REUSEADDR, 1); e != nil {
					sockErr = fmt.Errorf("setsockopt SO_REUSEADDR: %w", e)
					return
				}
				if e := syscall.SetsockoptInt(int(fd), syscall.IPPROTO_IP, ipTransparent, 1); e != nil {
					sockErr = fmt.Errorf("setsockopt IP_TRANSPARENT (requires CAP_NET_ADMIN): %w", e)
					return
				}
			})
			if err != nil {
				return err
			}
			return sockErr
		},
	}
	c, err := d.Dial("udp4", backendAddr.String())
	if err != nil {
		return nil, err
	}
	uc, ok := c.(*net.UDPConn)
	if !ok {
		c.Close()
		return nil, fmt.Errorf("expected *net.UDPConn, got %T", c)
	}
	return uc, nil
}

// DialTransparentTCP opens an upstream TCP socket to an ISE node for TACACS+ (TCP 49).
// When transparent is true, preserves the real switch Source IP via IP_TRANSPARENT + IP_BIND_ADDRESS_NO_PORT.
// When transparent is false (e.g. same-subnet fallback), binds localBindIP if valid.
func DialTransparentTCP(ctx context.Context, clientIP, localBindIP net.IP, backendAddr string, transparent bool) (net.Conn, error) {
	if !transparent {
		var d net.Dialer
		host, _, _ := net.SplitHostPort(backendAddr)
		if ip := selectFallbackLocalIP(localBindIP, net.ParseIP(host)); ip != nil {
			d.LocalAddr = &net.TCPAddr{IP: ip, Port: 0}
		}
		return d.DialContext(ctx, "tcp4", backendAddr)
	}
	ip4 := clientIP.To4()
	if ip4 == nil {
		return nil, fmt.Errorf("transparent TCP requires IPv4 client IP, got %v", clientIP)
	}
	d := net.Dialer{
		LocalAddr: &net.TCPAddr{IP: ip4, Port: 0},
		Control: func(network, address string, c syscall.RawConn) error {
			var sockErr error
			err := c.Control(func(fd uintptr) {
				if e := syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_REUSEADDR, 1); e != nil {
					sockErr = fmt.Errorf("setsockopt SO_REUSEADDR: %w", e)
					return
				}
				if e := syscall.SetsockoptInt(int(fd), syscall.IPPROTO_IP, ipTransparent, 1); e != nil {
					sockErr = fmt.Errorf("setsockopt IP_TRANSPARENT (requires CAP_NET_ADMIN): %w", e)
					return
				}
				// Best effort: IP_BIND_ADDRESS_NO_PORT prevents ephemeral port exhaustion across transparent sockets.
				_ = syscall.SetsockoptInt(int(fd), syscall.IPPROTO_IP, ipBindAddressNoPort, 1)
			})
			if err != nil {
				return err
			}
			return sockErr
		},
	}
	return d.DialContext(ctx, "tcp4", backendAddr)
}
