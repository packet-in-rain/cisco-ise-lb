package cluster

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"strings"
	"time"

	"iselb/internal/balancer"
	"iselb/internal/config"
)

const tokenHeader = "X-ISELB-Token"

type SnapshotPayload struct {
	NodeID      string                       `json:"node_id"`
	IsMaster    bool                         `json:"is_master"`
	UptimeSec   int64                        `json:"uptime_sec"`
	Sessions    []balancer.SessionEntry      `json:"sessions"`
	Maintenance []balancer.MaintenanceUpdate `json:"maintenance"`
}

type DeltaPayload struct {
	NodeID      string                       `json:"node_id"`
	IsMaster    bool                         `json:"is_master"`
	Sessions    []balancer.SessionEntry      `json:"sessions,omitempty"`
	Maintenance []balancer.MaintenanceUpdate `json:"maintenance,omitempty"`
}

type DeltaAck struct {
	NodeID   string `json:"node_id"`
	IsMaster bool   `json:"is_master"`
	Merged   int    `json:"merged"`
}

type PeerSync struct {
	cfg            *config.Config
	registry       *balancer.Registry
	startedAt      time.Time
	onRemoteConfig func(settings config.ClusterSettings) error

	server *http.Server
	client *http.Client
	ln     net.Listener
}

func (p *PeerSync) SetConfigApplier(fn func(settings config.ClusterSettings) error) {
	p.onRemoteConfig = fn
}

func NewPeerSync(cfg *config.Config, reg *balancer.Registry, startedAt time.Time) *PeerSync {
	return &PeerSync{
		cfg:       cfg,
		registry:  reg,
		startedAt: startedAt,
		client: &http.Client{
			Timeout: 3 * time.Second,
		},
	}
}

func (p *PeerSync) Start(ctx context.Context) error {
	if !p.cfg.Peer.Enabled {
		return nil
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/peer/v1/snapshot", p.requireAuth(p.handleSnapshot))
	mux.HandleFunc("/peer/v1/delta", p.requireAuth(p.handleDelta))
	mux.HandleFunc("/peer/v1/config", p.requireAuth(p.handleRemoteConfig))

	ln, err := net.Listen("tcp4", p.cfg.Peer.ListenAddr)
	if err != nil {
		return fmt.Errorf("listen peer sync on %s: %w", p.cfg.Peer.ListenAddr, err)
	}
	p.ln = ln
	p.server = &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
	}

	log.Printf("[PEER-SYNC] listening on %s -> remote %s", ln.Addr(), p.cfg.Peer.RemoteAddr)

	go func() {
		if err := p.server.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Printf("[PEER-SYNC] server error: %v", err)
		}
	}()

	go p.syncLoop(ctx)
	go func() {
		<-ctx.Done()
		shutCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = p.Close(shutCtx)
	}()
	return nil
}

func (p *PeerSync) BoundAddr() string {
	if p.ln == nil {
		return ""
	}
	return p.ln.Addr().String()
}

func (p *PeerSync) Close(ctx context.Context) error {
	if p.server != nil {
		return p.server.Shutdown(ctx)
	}
	return nil
}

func (p *PeerSync) requireAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		tok := r.Header.Get(tokenHeader)
		if subtle.ConstantTimeCompare([]byte(tok), []byte(p.cfg.Peer.Secret)) != 1 {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		next(w, r)
	}
}

func (p *PeerSync) handleSnapshot(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	payload := SnapshotPayload{
		NodeID:      p.cfg.Node.ID,
		IsMaster:    p.registry.IsVRRPMaster(),
		UptimeSec:   int64(time.Since(p.startedAt).Seconds()),
		Sessions:    p.registry.Sticky().AllActive(),
		Maintenance: p.registry.AllMaintenanceStates(),
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(payload)
}

func (p *PeerSync) handleDelta(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	defer r.Body.Close()
	body, err := io.ReadAll(io.LimitReader(r.Body, 8*1024*1024))
	if err != nil {
		http.Error(w, "bad body", http.StatusBadRequest)
		return
	}
	var delta DeltaPayload
	if err := json.Unmarshal(body, &delta); err != nil {
		http.Error(w, "invalid json", http.StatusBadRequest)
		return
	}

	merged := p.registry.Sticky().Merge(delta.Sessions)
	p.registry.MergeMaintenance(delta.Maintenance)

	p.registry.UpdatePeerStatus(balancer.PeerStatus{
		Enabled:      true,
		RemoteAddr:   p.cfg.Peer.RemoteAddr,
		PeerID:       delta.NodeID,
		Alive:        true,
		PeerIsMaster: delta.IsMaster,
		LastSync:     time.Now(),
	})

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(DeltaAck{
		NodeID:   p.cfg.Node.ID,
		IsMaster: p.registry.IsVRRPMaster(),
		Merged:   merged,
	})
}

func (p *PeerSync) handleRemoteConfig(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if p.onRemoteConfig == nil {
		http.Error(w, "remote config apply is not enabled on peer", http.StatusNotImplemented)
		return
	}
	defer r.Body.Close()
	body, err := io.ReadAll(io.LimitReader(r.Body, 2*1024*1024))
	if err != nil {
		http.Error(w, "bad body", http.StatusBadRequest)
		return
	}
	var settings config.ClusterSettings
	if err := json.Unmarshal(body, &settings); err != nil {
		http.Error(w, "invalid json: "+err.Error(), http.StatusBadRequest)
		return
	}
	if err := p.onRemoteConfig(settings); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"status": "applied", "node_id": p.cfg.Node.ID})
}

// PushConfig replicates validated cluster settings to the peer load balancer over X-ISELB-Token.
func (p *PeerSync) PushConfig(ctx context.Context, settings config.ClusterSettings) error {
	if !p.cfg.Peer.Enabled {
		return nil
	}
	raw, err := json.Marshal(settings)
	if err != nil {
		return err
	}
	reqCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, p.remoteBaseURL()+"/peer/v1/config", bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set(tokenHeader, p.cfg.Peer.Secret)
	req.Header.Set("Content-Type", "application/json")

	resp, err := p.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("peer rejected config (HTTP %d): %s", resp.StatusCode, strings.TrimSpace(string(msg)))
	}
	return nil
}

func (p *PeerSync) remoteBaseURL() string {
	addr := strings.TrimSpace(p.cfg.Peer.RemoteAddr)
	if strings.HasPrefix(addr, "http://") || strings.HasPrefix(addr, "https://") {
		return strings.TrimRight(addr, "/")
	}
	return "http://" + addr
}

func (p *PeerSync) PullSnapshot(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.remoteBaseURL()+"/peer/v1/snapshot", nil)
	if err != nil {
		return err
	}
	req.Header.Set(tokenHeader, p.cfg.Peer.Secret)

	resp, err := p.client.Do(req)
	if err != nil {
		p.markPeerDown(err)
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		err := fmt.Errorf("peer snapshot HTTP %d", resp.StatusCode)
		p.markPeerDown(err)
		return err
	}

	var snap SnapshotPayload
	if err := json.NewDecoder(io.LimitReader(resp.Body, 16*1024*1024)).Decode(&snap); err != nil {
		p.markPeerDown(err)
		return err
	}
	p.registry.Sticky().Merge(snap.Sessions)
	p.registry.MergeMaintenance(snap.Maintenance)
	p.registry.UpdatePeerStatus(balancer.PeerStatus{
		Enabled:      true,
		RemoteAddr:   p.cfg.Peer.RemoteAddr,
		PeerID:       snap.NodeID,
		Alive:        true,
		PeerIsMaster: snap.IsMaster,
		LastSync:     time.Now(),
	})
	return nil
}

func (p *PeerSync) PushDelta(ctx context.Context) error {
	sessions, maint := p.registry.DrainDeltas()
	payload := DeltaPayload{
		NodeID:      p.cfg.Node.ID,
		IsMaster:    p.registry.IsVRRPMaster(),
		Sessions:    sessions,
		Maintenance: maint,
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.remoteBaseURL()+"/peer/v1/delta", bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set(tokenHeader, p.cfg.Peer.Secret)
	req.Header.Set("Content-Type", "application/json")

	resp, err := p.client.Do(req)
	if err != nil {
		p.markPeerDown(err)
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		err := fmt.Errorf("peer delta HTTP %d", resp.StatusCode)
		p.markPeerDown(err)
		return err
	}
	var ack DeltaAck
	_ = json.NewDecoder(resp.Body).Decode(&ack)
	p.registry.UpdatePeerStatus(balancer.PeerStatus{
		Enabled:      true,
		RemoteAddr:   p.cfg.Peer.RemoteAddr,
		PeerID:       ack.NodeID,
		Alive:        true,
		PeerIsMaster: ack.IsMaster,
		LastSync:     time.Now(),
	})
	return nil
}

func (p *PeerSync) markPeerDown(err error) {
	cur := p.registry.PeerStatus()
	cur.Enabled = true
	cur.RemoteAddr = p.cfg.Peer.RemoteAddr
	cur.Alive = false
	cur.LastError = err.Error()
	p.registry.UpdatePeerStatus(cur)
}

func (p *PeerSync) syncLoop(ctx context.Context) {
	wasAlive := false
	_ = p.PullSnapshot(ctx)
	wasAlive = p.registry.PeerStatus().Alive

	ticker := time.NewTicker(p.cfg.Peer.SyncInterval.Duration)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-p.registry.ImmediateSyncChan():
			_ = p.PushDelta(ctx)
		case <-ticker.C:
			if !wasAlive {
				if err := p.PullSnapshot(ctx); err == nil {
					wasAlive = true
				}
			}
			if err := p.PushDelta(ctx); err != nil {
				wasAlive = false
			} else {
				wasAlive = true
			}
		}
	}
}
