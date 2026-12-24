package proxy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"sync"
	"time"

	"iselb/internal/balancer"
	"iselb/internal/config"
	"iselb/internal/netutil"
)

type TacacsProxy struct {
	cfg       *config.Config
	registry  *balancer.Registry
	bindAddr  string
	listener  net.Listener
	closeOnce sync.Once
}

func NewTacacsProxy(cfg *config.Config, reg *balancer.Registry) *TacacsProxy {
	return &TacacsProxy{
		cfg:      cfg,
		registry: reg,
		bindAddr: fmt.Sprintf("%s:%d", cfg.Listeners.BindIP, cfg.Listeners.TacacsPort),
	}
}

func (p *TacacsProxy) Start(ctx context.Context) error {
	ln, err := netutil.ListenTCP(p.bindAddr, true)
	if err != nil {
		return fmt.Errorf("listen TACACS+ on %s: %w", p.bindAddr, err)
	}
	p.listener = ln
	log.Printf("[TACACS+] listening on %s (transparent_source_ip=%v)", ln.Addr(), p.cfg.Node.TransparentSourceIP)

	go p.acceptLoop(ctx)
	go func() {
		<-ctx.Done()
		_ = p.Close()
	}()
	return nil
}

func (p *TacacsProxy) BoundAddr() string {
	if p.listener == nil {
		return ""
	}
	return p.listener.Addr().String()
}

func (p *TacacsProxy) Close() error {
	var err error
	p.closeOnce.Do(func() {
		if p.listener != nil {
			err = p.listener.Close()
		}
	})
	return err
}

func (p *TacacsProxy) acceptLoop(ctx context.Context) {
	for {
		clientConn, err := p.listener.Accept()
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return
			}
			log.Printf("[TACACS+] accept error: %v", err)
			continue
		}
		go p.handleConn(ctx, clientConn)
	}
}

func (p *TacacsProxy) handleConn(ctx context.Context, clientConn net.Conn) {
	defer clientConn.Close()

	var clientIP net.IP
	if tcpAddr, ok := clientConn.RemoteAddr().(*net.TCPAddr); ok {
		clientIP = tcpAddr.IP
	}
	if tc, ok := clientConn.(*net.TCPConn); ok {
		_ = tc.SetKeepAlive(true)
		_ = tc.SetKeepAlivePeriod(30 * time.Second)
	}

	key := "ip:" + clientIP.String()
	backend, _, _ := p.registry.Select(balancer.ServiceTACACS, key, "source-ip", clientIP.String(), "")
	if backend == nil {
		log.Printf("[TACACS+] no eligible ISE backend for %s", clientIP)
		return
	}

	targetAddr := fmt.Sprintf("%s:%d", backend.Config.IP, backend.Config.TacacsPort)
	dialCtx, cancel := context.WithTimeout(ctx, p.cfg.Listeners.TCPConnectTimeout.Duration)
	defer cancel()

	useTransparent := netutil.ShouldUseTransparent(
		p.cfg.Node.TransparentSourceIP,
		p.cfg.Node.IsSameSubnetFallback(),
		p.cfg.Node.LocalSubnet,
		p.cfg.Node.LocalIP,
		p.cfg.Node.VIP,
		clientIP,
		net.ParseIP(backend.Config.IP),
	)
	if p.cfg.Node.TransparentSourceIP && !useTransparent {
		log.Printf("[TACACS+] same-subnet client %s -> using LB local_ip %s fallback toward %s", clientIP, p.cfg.Node.LocalIP, backend.Config.IP)
	}
	upConn, err := netutil.DialTransparentTCP(dialCtx, clientIP, net.ParseIP(p.cfg.Node.LocalIP), targetAddr, useTransparent)
	if err != nil {
		backend.Errors.Add(1)
		log.Printf("[TACACS+] upstream dial error (%s -> %s): %v", clientIP, targetAddr, err)
		return
	}
	defer upConn.Close()

	if tc, ok := upConn.(*net.TCPConn); ok {
		_ = tc.SetKeepAlive(true)
		_ = tc.SetKeepAlivePeriod(30 * time.Second)
	}

	backend.TacacsConns.Add(1)
	backend.TacacsActiveConns.Add(1)
	defer backend.TacacsActiveConns.Add(-1)

	idleTimeout := p.cfg.Listeners.TCPIdleTimeout.Duration
	if idleTimeout > 0 {
		deadline := time.Now().Add(idleTimeout)
		_ = clientConn.SetDeadline(deadline)
		_ = upConn.SetDeadline(deadline)
	}

	var wg sync.WaitGroup
	wg.Add(2)

	copyDir := func(dst, src net.Conn) {
		defer wg.Done()
		n, _ := io.Copy(dst, src)
		if n > 0 {
			backend.TacacsBytes.Add(uint64(n))
		}
		if tc, ok := dst.(*net.TCPConn); ok {
			_ = tc.CloseWrite()
		}
	}

	go copyDir(upConn, clientConn)
	go copyDir(clientConn, upConn)
	wg.Wait()
}
