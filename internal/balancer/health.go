package balancer

import (
	"context"
	"fmt"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"iselb/internal/radius"
)

var probeSeq atomic.Uint32

// StartHealthChecks launches independent RADIUS (Access-Request + Message-Authenticator)
// and TACACS+ (TCP 49) health-check loops for every configured Cisco ISE backend.
func (r *Registry) StartHealthChecks(ctx context.Context) {
	if !r.cfg.HealthCheck.IsEnabled() {
		r.AddEvent("warn", "health", "Active health checks are disabled in configuration")
		return
	}
	// Run an immediate initial check asynchronously so dashboard reflects real latency immediately.
	go r.CheckAllOnce(ctx)

	for _, b := range r.backends {
		backend := b
		go r.runBackendHealthLoop(ctx, backend)
	}
}

func (r *Registry) CheckAllOnce(ctx context.Context) {
	radEn := r.cfg.Listeners.IsRadiusEnabled()
	tacEn := r.cfg.Listeners.IsTacacsEnabled()
	var wg sync.WaitGroup
	for _, b := range r.backends {
		if radEn {
			wg.Add(1)
			go func(bs *BackendState) {
				defer wg.Done()
				r.checkRadiusOnce(ctx, bs)
			}(b)
		}
		if tacEn {
			wg.Add(1)
			go func(bs *BackendState) {
				defer wg.Done()
				r.checkTacacsOnce(ctx, bs)
			}(b)
		}
	}
	wg.Wait()
}

func (r *Registry) runBackendHealthLoop(ctx context.Context, b *BackendState) {
	radEn := r.cfg.Listeners.IsRadiusEnabled()
	tacEn := r.cfg.Listeners.IsTacacsEnabled()
	ticker := time.NewTicker(r.cfg.HealthCheck.Interval.Duration)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			var wg sync.WaitGroup
			if radEn {
				wg.Add(1)
				go func() {
					defer wg.Done()
					r.checkRadiusOnce(ctx, b)
				}()
			}
			if tacEn {
				wg.Add(1)
				go func() {
					defer wg.Done()
					r.checkTacacsOnce(ctx, b)
				}()
			}
			wg.Wait()
		}
	}
}

func (r *Registry) checkRadiusOnce(ctx context.Context, b *BackendState) {
	start := time.Now()
	err := r.probeRADIUS(ctx, b)
	latencyMS := float64(time.Since(start).Microseconds()) / 1000.0
	r.applyProbeResult(b, ServiceRADIUS, err == nil, latencyMS, err)
}

func (r *Registry) checkTacacsOnce(ctx context.Context, b *BackendState) {
	start := time.Now()
	err := r.probeTACACS(ctx, b)
	latencyMS := float64(time.Since(start).Microseconds()) / 1000.0
	r.applyProbeResult(b, ServiceTACACS, err == nil, latencyMS, err)
}

func (r *Registry) probeRADIUS(ctx context.Context, b *BackendState) error {
	secret := r.cfg.EffectiveRadiusSecret(b.Config)
	id := uint8(probeSeq.Add(1) & 0xFF)
	nasIP := net.ParseIP(r.cfg.Node.LocalIP)
	pkt, reqAuth, err := radius.BuildHealthProbeRequest(
		id,
		secret,
		r.cfg.HealthCheck.RadiusUsername,
		r.cfg.HealthCheck.RadiusPassword,
		nasIP,
	)
	if err != nil {
		return err
	}

	target := fmt.Sprintf("%s:%d", b.Config.IP, b.Config.RadiusAuthPort)
	var d net.Dialer
	if ip := net.ParseIP(r.cfg.Node.LocalIP); ip != nil && !ip.IsUnspecified() && !ip.IsLoopback() {
		d.LocalAddr = &net.UDPAddr{IP: ip, Port: 0}
	}
	probeCtx, cancel := context.WithTimeout(ctx, r.cfg.HealthCheck.Timeout.Duration)
	defer cancel()

	conn, err := d.DialContext(probeCtx, "udp4", target)
	if err != nil {
		return fmt.Errorf("dial radius %s: %w", target, err)
	}
	defer conn.Close()

	deadline := time.Now().Add(r.cfg.HealthCheck.Timeout.Duration)
	if dl, ok := probeCtx.Deadline(); ok && dl.Before(deadline) {
		deadline = dl
	}
	_ = conn.SetDeadline(deadline)

	if _, err := conn.Write(pkt); err != nil {
		return fmt.Errorf("write radius probe: %w", err)
	}

	buf := make([]byte, radius.MaxPacketLen)
	n, err := conn.Read(buf)
	if err != nil {
		return fmt.Errorf("read radius probe reply: %w", err)
	}
	if _, err := radius.VerifyHealthProbeResponse(buf[:n], id, reqAuth, secret); err != nil {
		return err
	}
	return nil
}

func (r *Registry) probeTACACS(ctx context.Context, b *BackendState) error {
	target := fmt.Sprintf("%s:%d", b.Config.IP, b.Config.TacacsPort)
	d := net.Dialer{
		Timeout: r.cfg.HealthCheck.Timeout.Duration,
	}
	if ip := net.ParseIP(r.cfg.Node.LocalIP); ip != nil && !ip.IsUnspecified() && !ip.IsLoopback() {
		d.LocalAddr = &net.TCPAddr{IP: ip, Port: 0}
	}
	probeCtx, cancel := context.WithTimeout(ctx, r.cfg.HealthCheck.Timeout.Duration)
	defer cancel()

	conn, err := d.DialContext(probeCtx, "tcp4", target)
	if err != nil {
		return fmt.Errorf("dial tacacs %s: %w", target, err)
	}
	_ = conn.Close()
	return nil
}

func (r *Registry) applyProbeResult(b *BackendState, service string, ok bool, latencyMS float64, probeErr error) {
	now := time.Now()
	failThresh := r.cfg.HealthCheck.FailThreshold
	riseThresh := r.cfg.HealthCheck.RiseThreshold

	b.mu.Lock()
	var h *ServiceHealth
	if service == ServiceTACACS {
		h = &b.tacacsHealth
	} else {
		h = &b.radiusHealth
	}

	h.LastCheck = now
	var transition string
	if ok {
		h.LatencyMS = latencyMS
		h.LastError = ""
		h.ConsecutiveFails = 0
		h.ConsecutivePasses++
		if !h.Up && h.ConsecutivePasses >= riseThresh {
			h.Up = true
			h.LastChange = now
			transition = "UP"
		}
	} else {
		h.ConsecutivePasses = 0
		h.ConsecutiveFails++
		if probeErr != nil {
			h.LastError = probeErr.Error()
		}
		if h.Up && h.ConsecutiveFails >= failThresh {
			h.Up = false
			h.LastChange = now
			transition = "DOWN"
		}
	}
	b.mu.Unlock()

	if transition == "DOWN" {
		r.AddEvent("error", "health", fmt.Sprintf("Backend %s (%s): %s service DOWN (%d/%d failures): %s",
			b.Config.Name, b.Config.IP, serviceLabel(service), failThresh, failThresh, probeErr))
	} else if transition == "UP" {
		r.AddEvent("info", "health", fmt.Sprintf("Backend %s (%s): %s service RECOVERED (%d/%d passes, %.1f ms)",
			b.Config.Name, b.Config.IP, serviceLabel(service), riseThresh, riseThresh, latencyMS))
	}
}

func serviceLabel(service string) string {
	if service == ServiceTACACS {
		return "TACACS+"
	}
	return "RADIUS"
}
