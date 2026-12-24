package proxy

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"iselb/internal/balancer"
	"iselb/internal/config"
	"iselb/internal/netutil"
	"iselb/internal/radius"
)

type upstreamFlow struct {
	key        string
	clientAddr *net.UDPAddr
	backend    *balancer.BackendState
	conn       *net.UDPConn
	lastUsed   atomic.Int64
	closed     atomic.Bool
}

type RadiusProxy struct {
	cfg      *config.Config
	registry *balancer.Registry
	isAcct   bool
	label    string
	bindAddr string

	frontConn *net.UDPConn
	flowsMu   sync.Mutex
	flows     map[string]*upstreamFlow

	closeOnce sync.Once
}

func NewRadiusProxy(cfg *config.Config, reg *balancer.Registry, isAcct bool) *RadiusProxy {
	port := cfg.Listeners.RadiusAuthPort
	label := "RADIUS-AUTH"
	if isAcct {
		port = cfg.Listeners.RadiusAcctPort
		label = "RADIUS-ACCT"
	}
	return &RadiusProxy{
		cfg:      cfg,
		registry: reg,
		isAcct:   isAcct,
		label:    label,
		bindAddr: fmt.Sprintf("%s:%d", cfg.Listeners.BindIP, port),
		flows:    make(map[string]*upstreamFlow),
	}
}

func (p *RadiusProxy) Start(ctx context.Context) error {
	// Freebind allows binding the floating VRRP VIP even while node is in BACKUP state.
	conn, err := netutil.ListenUDP(p.bindAddr, true, false)
	if err != nil {
		return fmt.Errorf("listen %s on %s: %w", p.label, p.bindAddr, err)
	}
	_ = conn.SetReadBuffer(4 * 1024 * 1024)
	_ = conn.SetWriteBuffer(4 * 1024 * 1024)
	p.frontConn = conn

	log.Printf("[%s] listening on %s (transparent_source_ip=%v)", p.label, conn.LocalAddr(), p.cfg.Node.TransparentSourceIP)

	go p.readLoop(ctx)
	go p.reapIdleFlows(ctx)
	go func() {
		<-ctx.Done()
		_ = p.Close()
	}()
	return nil
}

func (p *RadiusProxy) BoundAddr() string {
	if p.frontConn == nil {
		return ""
	}
	return p.frontConn.LocalAddr().String()
}

func (p *RadiusProxy) Close() error {
	var err error
	p.closeOnce.Do(func() {
		if p.frontConn != nil {
			err = p.frontConn.Close()
		}
		p.flowsMu.Lock()
		for k, f := range p.flows {
			f.closed.Store(true)
			_ = f.conn.Close()
			delete(p.flows, k)
		}
		p.flowsMu.Unlock()
	})
	return err
}

func (p *RadiusProxy) readLoop(ctx context.Context) {
	buf := make([]byte, radius.MaxPacketLen+64)
	for {
		n, clientAddr, err := p.frontConn.ReadFromUDP(buf)
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return
			}
			log.Printf("[%s] read error: %v", p.label, err)
			continue
		}
		if n < radius.MinPacketLen {
			continue
		}

		pkt := make([]byte, n)
		copy(pkt, buf[:n])
		p.handleDatagram(clientAddr, pkt)
	}
}

func (p *RadiusProxy) handleDatagram(clientAddr *net.UDPAddr, pkt []byte) {
	meta, err := radius.ParseMetadata(pkt)
	var key, keyType, username string
	if err == nil {
		key, keyType = radius.ExtractPersistenceKey(meta, clientAddr.IP)
		username = meta.UserName
	} else {
		key = "ip:" + clientAddr.IP.String()
		keyType = "source-ip"
	}

	backend, _, _ := p.registry.Select(balancer.ServiceRADIUS, key, keyType, clientAddr.IP.String(), username)
	if backend == nil {
		log.Printf("[%s] no eligible ISE backend for %s (key=%s)", p.label, clientAddr, key)
		return
	}

	if p.isAcct {
		backend.RadiusAcctPackets.Add(1)
	} else {
		backend.RadiusAuthPackets.Add(1)
	}

	targetPort := backend.Config.RadiusAuthPort
	if p.isAcct {
		targetPort = backend.Config.RadiusAcctPort
	}
	backendAddr := &net.UDPAddr{
		IP:   net.ParseIP(backend.Config.IP),
		Port: targetPort,
	}

	flow, err := p.getOrCreateFlow(clientAddr, backend, backendAddr)
	if err != nil {
		backend.Errors.Add(1)
		log.Printf("[%s] upstream socket error (%s -> %s): %v", p.label, clientAddr, backendAddr, err)
		return
	}
	flow.lastUsed.Store(time.Now().UnixNano())

	if _, err := flow.conn.Write(pkt); err != nil {
		backend.Errors.Add(1)
		p.removeFlow(flow)
		log.Printf("[%s] upstream write error (%s -> %s): %v", p.label, clientAddr, backendAddr, err)
	}
}

func (p *RadiusProxy) getOrCreateFlow(clientAddr *net.UDPAddr, backend *balancer.BackendState, backendAddr *net.UDPAddr) (*upstreamFlow, error) {
	flowKey := clientAddr.String() + "->" + backendAddr.String()

	p.flowsMu.Lock()
	if existing, ok := p.flows[flowKey]; ok && !existing.closed.Load() {
		p.flowsMu.Unlock()
		return existing, nil
	}
	p.flowsMu.Unlock()

	useTransparent := netutil.ShouldUseTransparent(
		p.cfg.Node.TransparentSourceIP,
		p.cfg.Node.IsSameSubnetFallback(),
		p.cfg.Node.LocalSubnet,
		p.cfg.Node.LocalIP,
		p.cfg.Node.VIP,
		clientAddr.IP,
		backendAddr.IP,
	)
	if p.cfg.Node.TransparentSourceIP && !useTransparent {
		log.Printf("[%s] same-subnet client %s -> using LB local_ip %s fallback toward %s", p.label, clientAddr.IP, p.cfg.Node.LocalIP, backendAddr.IP)
	}
	upConn, err := netutil.DialTransparentUDP(clientAddr.IP, net.ParseIP(p.cfg.Node.LocalIP), backendAddr, useTransparent)
	if err != nil {
		return nil, err
	}
	_ = upConn.SetReadBuffer(512 * 1024)

	flow := &upstreamFlow{
		key:        flowKey,
		clientAddr: &net.UDPAddr{IP: append(net.IP(nil), clientAddr.IP...), Port: clientAddr.Port},
		backend:    backend,
		conn:       upConn,
	}
	flow.lastUsed.Store(time.Now().UnixNano())

	p.flowsMu.Lock()
	// Re-check in case another goroutine created it concurrently.
	if existing, ok := p.flows[flowKey]; ok && !existing.closed.Load() {
		p.flowsMu.Unlock()
		_ = upConn.Close()
		return existing, nil
	}
	p.flows[flowKey] = flow
	p.flowsMu.Unlock()

	go p.upstreamReadLoop(flow)
	return flow, nil
}

func (p *RadiusProxy) upstreamReadLoop(flow *upstreamFlow) {
	defer p.removeFlow(flow)
	buf := make([]byte, radius.MaxPacketLen+64)
	timeout := p.cfg.Listeners.UDPSessionTimeout.Duration
	for {
		_ = flow.conn.SetReadDeadline(time.Now().Add(timeout))
		n, err := flow.conn.Read(buf)
		if err != nil {
			if ne, ok := err.(net.Error); ok && ne.Timeout() {
				if time.Since(time.Unix(0, flow.lastUsed.Load())) >= timeout {
					return
				}
				continue
			}
			return
		}
		flow.lastUsed.Store(time.Now().UnixNano())
		flow.backend.RadiusReplies.Add(1)
		if _, err := p.frontConn.WriteToUDP(buf[:n], flow.clientAddr); err != nil {
			if !errors.Is(err, net.ErrClosed) {
				flow.backend.Errors.Add(1)
			}
			return
		}
	}
}

func (p *RadiusProxy) removeFlow(flow *upstreamFlow) {
	if flow.closed.Swap(true) {
		return
	}
	_ = flow.conn.Close()
	p.flowsMu.Lock()
	if cur, ok := p.flows[flow.key]; ok && cur == flow {
		delete(p.flows, flow.key)
	}
	p.flowsMu.Unlock()
}

func (p *RadiusProxy) reapIdleFlows(ctx context.Context) {
	timeout := p.cfg.Listeners.UDPSessionTimeout.Duration
	interval := timeout / 2
	if interval < 2*time.Second {
		interval = 2 * time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			cutoff := time.Now().Add(-timeout).UnixNano()
			var stale []*upstreamFlow
			p.flowsMu.Lock()
			for _, f := range p.flows {
				if f.lastUsed.Load() < cutoff {
					stale = append(stale, f)
				}
			}
			p.flowsMu.Unlock()
			for _, f := range stale {
				p.removeFlow(f)
			}
		}
	}
}
