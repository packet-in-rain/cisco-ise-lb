package balancer

import (
	"context"
	"fmt"
	"hash/fnv"
	"sync"
	"sync/atomic"
	"time"

	"iselb/internal/config"
	"iselb/internal/netutil"
)

const (
	ServiceRADIUS = "radius"
	ServiceTACACS = "tacacs"
)

type ServiceHealth struct {
	Enabled           bool      `json:"enabled"`
	Up                bool      `json:"up"`
	LatencyMS         float64   `json:"latency_ms"`
	ConsecutiveFails  int       `json:"consecutive_fails"`
	ConsecutivePasses int       `json:"consecutive_passes"`
	LastError         string    `json:"last_error,omitempty"`
	LastCheck         time.Time `json:"last_check"`
	LastChange        time.Time `json:"last_change"`
}

type BackendState struct {
	Config config.BackendConfig

	mu                   sync.RWMutex
	radiusHealth         ServiceHealth
	tacacsHealth         ServiceHealth
	maintenance          bool
	maintenanceUpdatedAt time.Time

	RadiusAuthPackets atomic.Uint64
	RadiusAcctPackets atomic.Uint64
	RadiusReplies     atomic.Uint64
	TacacsConns       atomic.Uint64
	TacacsActiveConns atomic.Int64
	TacacsBytes       atomic.Uint64
	Errors            atomic.Uint64
}

type BackendSnapshot struct {
	ID                   string        `json:"id"`
	Name                 string        `json:"name"`
	IP                   string        `json:"ip"`
	RadiusAuthPort       int           `json:"radius_auth_port"`
	RadiusAcctPort       int           `json:"radius_acct_port"`
	TacacsPort           int           `json:"tacacs_port"`
	Weight               int           `json:"weight"`
	Maintenance          bool          `json:"maintenance"`
	MaintenanceUpdatedAt time.Time     `json:"maintenance_updated_at"`
	RadiusHealth         ServiceHealth `json:"radius_health"`
	TacacsHealth         ServiceHealth `json:"tacacs_health"`
	RadiusAuthPackets    uint64        `json:"radius_auth_packets"`
	RadiusAcctPackets    uint64        `json:"radius_acct_packets"`
	RadiusReplies        uint64        `json:"radius_replies"`
	TacacsConns          uint64        `json:"tacacs_conns"`
	TacacsActiveConns    int64         `json:"tacacs_active_conns"`
	TacacsBytes          uint64        `json:"tacacs_bytes"`
	Errors               uint64        `json:"errors"`
	ActiveStickySessions int           `json:"active_sticky_sessions"`
}

type MaintenanceUpdate struct {
	BackendID   string    `json:"backend_id"`
	Maintenance bool      `json:"maintenance"`
	UpdatedAt   time.Time `json:"updated_at"`
}

type Event struct {
	Timestamp time.Time `json:"timestamp"`
	Level     string    `json:"level"`
	Component string    `json:"component"`
	Message   string    `json:"message"`
}

type PeerStatus struct {
	Enabled      bool      `json:"enabled"`
	RemoteAddr   string    `json:"remote_addr,omitempty"`
	PeerID       string    `json:"peer_id,omitempty"`
	Alive        bool      `json:"alive"`
	PeerIsMaster bool      `json:"peer_is_master"`
	LastSync     time.Time `json:"last_sync"`
	LastError    string    `json:"last_error,omitempty"`
}

type Registry struct {
	cfg      *config.Config
	backends []*BackendState
	byID     map[string]*BackendState
	sticky   *StickyTable

	eventsMu sync.RWMutex
	events   []Event

	deltaMu         sync.Mutex
	dirtySessions   map[string]SessionEntry
	dirtyMaint      map[string]MaintenanceUpdate
	immediateSyncCh chan struct{}

	vrrpMaster atomic.Bool

	peerMu     sync.RWMutex
	peerStatus PeerStatus

	startedAt time.Time
}

func NewRegistry(cfg *config.Config) *Registry {
	now := time.Now()
	r := &Registry{
		cfg:             cfg,
		backends:        make([]*BackendState, 0, len(cfg.Backends)),
		byID:            make(map[string]*BackendState, len(cfg.Backends)),
		sticky:          NewStickyTable(cfg.Persistence.RadiusTTL.Duration, cfg.Persistence.TacacsTTL.Duration, cfg.Persistence.MaxEntries),
		events:          make([]Event, 0, 200),
		dirtySessions:   make(map[string]SessionEntry),
		dirtyMaint:      make(map[string]MaintenanceUpdate),
		immediateSyncCh: make(chan struct{}, 1),
		peerStatus: PeerStatus{
			Enabled:    cfg.Peer.Enabled,
			RemoteAddr: cfg.Peer.RemoteAddr,
		},
		startedAt: now,
	}

	radEn := cfg.Listeners.IsRadiusEnabled()
	tacEn := cfg.Listeners.IsTacacsEnabled()
	for _, bc := range cfg.Backends {
		bs := &BackendState{
			Config: bc,
			radiusHealth: ServiceHealth{
				Enabled:    radEn,
				Up:         radEn,
				LastChange: now,
			},
			tacacsHealth: ServiceHealth{
				Enabled:    tacEn,
				Up:         tacEn,
				LastChange: now,
			},
		}
		r.backends = append(r.backends, bs)
		r.byID[bc.ID] = bs
	}

	r.vrrpMaster.Store(netutil.IsIPAssignedLocally(cfg.Node.VIP))
	r.AddEvent("info", "system", fmt.Sprintf("Node %s started (VIP: %s, ISE backends: %d)", cfg.Node.ID, cfg.Node.VIP, len(cfg.Backends)))
	return r
}

func (r *Registry) Config() *config.Config {
	return r.cfg
}

func (r *Registry) StartedAt() time.Time {
	return r.startedAt
}

func (r *Registry) Backends() []*BackendState {
	return r.backends
}

func (r *Registry) GetBackend(id string) *BackendState {
	return r.byID[id]
}

func (r *Registry) Sticky() *StickyTable {
	return r.sticky
}

func (r *Registry) IsVRRPMaster() bool {
	return r.vrrpMaster.Load()
}

func (r *Registry) SetVRRPMaster(isMaster bool) {
	prev := r.vrrpMaster.Swap(isMaster)
	if prev != isMaster {
		if isMaster {
			r.AddEvent("warn", "vrrp", fmt.Sprintf("VRRP transition: BACKUP -> MASTER (VIP %s active on this node)", r.cfg.Node.VIP))
		} else {
			r.AddEvent("warn", "vrrp", fmt.Sprintf("VRRP transition: MASTER -> BACKUP (VIP %s moved to peer)", r.cfg.Node.VIP))
		}
	}
}

func (r *Registry) StartVRRPWatcher(ctx context.Context) {
	go func() {
		ticker := time.NewTicker(1 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				r.SetVRRPMaster(netutil.IsIPAssignedLocally(r.cfg.Node.VIP))
			}
		}
	}()
}

func (r *Registry) UpdatePeerStatus(st PeerStatus) {
	r.peerMu.Lock()
	prevAlive := r.peerStatus.Alive
	r.peerStatus = st
	r.peerMu.Unlock()

	if st.Enabled && prevAlive != st.Alive {
		if st.Alive {
			r.AddEvent("info", "peer", fmt.Sprintf("Peer load balancer %s (%s) connected, session sync active", st.PeerID, st.RemoteAddr))
		} else {
			r.AddEvent("warn", "peer", fmt.Sprintf("Lost connection to peer load balancer (%s): %s", st.RemoteAddr, st.LastError))
		}
	}
}

func (r *Registry) PeerStatus() PeerStatus {
	r.peerMu.RLock()
	defer r.peerMu.RUnlock()
	return r.peerStatus
}

func (r *Registry) AddEvent(level, component, msg string) {
	r.eventsMu.Lock()
	defer r.eventsMu.Unlock()
	ev := Event{
		Timestamp: time.Now(),
		Level:     level,
		Component: component,
		Message:   msg,
	}
	r.events = append(r.events, ev)
	if len(r.events) > 200 {
		r.events = r.events[len(r.events)-200:]
	}
}

func (r *Registry) Events(limit int) []Event {
	r.eventsMu.RLock()
	defer r.eventsMu.RUnlock()
	if limit <= 0 || limit > len(r.events) {
		limit = len(r.events)
	}
	out := make([]Event, limit)
	// Return newest first.
	for i := 0; i < limit; i++ {
		out[i] = r.events[len(r.events)-1-i]
	}
	return out
}

func (b *BackendState) IsEligible(service string) bool {
	b.mu.RLock()
	defer b.mu.RUnlock()
	if b.maintenance {
		return false
	}
	if service == ServiceTACACS {
		return b.tacacsHealth.Enabled && b.tacacsHealth.Up
	}
	return b.radiusHealth.Enabled && b.radiusHealth.Up
}

func (b *BackendState) IsMaintenance() bool {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.maintenance
}

func (b *BackendState) RadiusHealth() ServiceHealth {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.radiusHealth
}

func (b *BackendState) TacacsHealth() ServiceHealth {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.tacacsHealth
}

func (r *Registry) SetMaintenance(backendID string, enabled bool, actor string) error {
	b := r.byID[backendID]
	if b == nil {
		return fmt.Errorf("backend %q not found", backendID)
	}
	now := time.Now()
	b.mu.Lock()
	changed := b.maintenance != enabled
	b.maintenance = enabled
	b.maintenanceUpdatedAt = now
	b.mu.Unlock()

	upd := MaintenanceUpdate{
		BackendID:   backendID,
		Maintenance: enabled,
		UpdatedAt:   now,
	}
	r.recordDirtyMaintenance(upd)

	if changed {
		if enabled {
			r.AddEvent("warn", "maintenance", fmt.Sprintf("Backend %s (%s) placed in Maintenance (%s) — traffic drained", b.Config.Name, b.Config.IP, actor))
		} else {
			r.AddEvent("info", "maintenance", fmt.Sprintf("Backend %s (%s) resumed from Maintenance (%s)", b.Config.Name, b.Config.IP, actor))
		}
	}
	return nil
}

func (r *Registry) MergeMaintenance(updates []MaintenanceUpdate) {
	for _, u := range updates {
		b := r.byID[u.BackendID]
		if b == nil {
			continue
		}
		b.mu.Lock()
		if u.UpdatedAt.After(b.maintenanceUpdatedAt) {
			changed := b.maintenance != u.Maintenance
			b.maintenance = u.Maintenance
			b.maintenanceUpdatedAt = u.UpdatedAt
			b.mu.Unlock()
			if changed {
				if u.Maintenance {
					r.AddEvent("warn", "peer-sync", fmt.Sprintf("Peer sync: backend %s placed in Maintenance", b.Config.ID))
				} else {
					r.AddEvent("info", "peer-sync", fmt.Sprintf("Peer sync: backend %s resumed from Maintenance", b.Config.ID))
				}
			}
		} else {
			b.mu.Unlock()
		}
	}
}

func (r *Registry) AllMaintenanceStates() []MaintenanceUpdate {
	out := make([]MaintenanceUpdate, 0, len(r.backends))
	for _, b := range r.backends {
		b.mu.RLock()
		out = append(out, MaintenanceUpdate{
			BackendID:   b.Config.ID,
			Maintenance: b.maintenance,
			UpdatedAt:   b.maintenanceUpdatedAt,
		})
		b.mu.RUnlock()
	}
	return out
}

func (r *Registry) recordDirtySession(entry SessionEntry) {
	if !r.cfg.Peer.Enabled {
		return
	}
	r.deltaMu.Lock()
	r.dirtySessions[entry.Protocol+"|"+entry.Key] = entry
	r.deltaMu.Unlock()
}

func (r *Registry) recordDirtyMaintenance(upd MaintenanceUpdate) {
	if !r.cfg.Peer.Enabled {
		return
	}
	r.deltaMu.Lock()
	r.dirtyMaint[upd.BackendID] = upd
	r.deltaMu.Unlock()
	select {
	case r.immediateSyncCh <- struct{}{}:
	default:
	}
}

func (r *Registry) ImmediateSyncChan() <-chan struct{} {
	return r.immediateSyncCh
}

func (r *Registry) DrainDeltas() ([]SessionEntry, []MaintenanceUpdate) {
	r.deltaMu.Lock()
	defer r.deltaMu.Unlock()
	if len(r.dirtySessions) == 0 && len(r.dirtyMaint) == 0 {
		return nil, nil
	}
	sessions := make([]SessionEntry, 0, len(r.dirtySessions))
	for _, s := range r.dirtySessions {
		sessions = append(sessions, s)
	}
	maint := make([]MaintenanceUpdate, 0, len(r.dirtyMaint))
	for _, m := range r.dirtyMaint {
		maint = append(maint, m)
	}
	r.dirtySessions = make(map[string]SessionEntry)
	r.dirtyMaint = make(map[string]MaintenanceUpdate)
	return sessions, maint
}

// Select resolves an ISE backend for the given service and persistence key.
// 1. Reuses an active sticky mapping if target ISE node is still healthy and not in Maintenance.
// 2. Otherwise selects an eligible node via Weighted Rendezvous Hashing (HRW) so LB-1 and LB-2
//    converge deterministically even during cold failover.
// 3. If all non-maintenance nodes are marked DOWN and fail_open_on_all_down is enabled, falls back
//    to non-maintenance backends to prevent a probe-secret typo from causing a total outage.
func (r *Registry) Select(service, key, keyType, clientIP, username string) (*BackendState, bool, bool) {
	if existing, ok := r.sticky.Get(service, key); ok {
		if b := r.byID[existing.BackendID]; b != nil && b.IsEligible(service) {
			updated := r.sticky.Touch(service, key, clientIP, username)
			r.recordDirtySession(updated)
			return b, true, false
		}
	}

	eligible := make([]*BackendState, 0, len(r.backends))
	for _, b := range r.backends {
		if b.IsEligible(service) {
			eligible = append(eligible, b)
		}
	}

	failOpen := false
	if len(eligible) == 0 && r.cfg.HealthCheck.IsFailOpenOnAllDown() {
		for _, b := range r.backends {
			if !b.IsMaintenance() {
				eligible = append(eligible, b)
			}
		}
		if len(eligible) > 0 {
			failOpen = true
		}
	}

	if len(eligible) == 0 {
		return nil, false, false
	}

	chosen := rendezvousPick(key, eligible)
	entry := r.sticky.Put(service, key, keyType, chosen.Config.ID, clientIP, username)
	r.recordDirtySession(entry)
	return chosen, false, failOpen
}

// rendezvousPick implements Highest Random Weight (HRW) deterministic selection across backends.
func rendezvousPick(key string, candidates []*BackendState) *BackendState {
	if len(candidates) == 1 {
		return candidates[0]
	}
	var best *BackendState
	var bestScore float64 = -1
	for _, b := range candidates {
		h := fnv.New64a()
		_, _ = h.Write([]byte(key))
		_, _ = h.Write([]byte{'|'})
		_, _ = h.Write([]byte(b.Config.ID))
		// Normalize hash to (0, 1] and scale by configured backend weight.
		norm := float64(h.Sum64()>>11+1) / float64(uint64(1)<<53)
		w := b.Config.Weight
		if w <= 0 {
			w = 100
		}
		score := norm * float64(w)
		if score > bestScore {
			bestScore = score
			best = b
		}
	}
	return best
}

func (r *Registry) SnapshotBackends() []BackendSnapshot {
	stickyCounts := r.sticky.CountByBackend()
	out := make([]BackendSnapshot, 0, len(r.backends))
	for _, b := range r.backends {
		b.mu.RLock()
		snap := BackendSnapshot{
			ID:                   b.Config.ID,
			Name:                 b.Config.Name,
			IP:                   b.Config.IP,
			RadiusAuthPort:       b.Config.RadiusAuthPort,
			RadiusAcctPort:       b.Config.RadiusAcctPort,
			TacacsPort:           b.Config.TacacsPort,
			Weight:               b.Config.Weight,
			Maintenance:          b.maintenance,
			MaintenanceUpdatedAt: b.maintenanceUpdatedAt,
			RadiusHealth:         b.radiusHealth,
			TacacsHealth:         b.tacacsHealth,
			RadiusAuthPackets:    b.RadiusAuthPackets.Load(),
			RadiusAcctPackets:    b.RadiusAcctPackets.Load(),
			RadiusReplies:        b.RadiusReplies.Load(),
			TacacsConns:          b.TacacsConns.Load(),
			TacacsActiveConns:    b.TacacsActiveConns.Load(),
			TacacsBytes:          b.TacacsBytes.Load(),
			Errors:               b.Errors.Load(),
			ActiveStickySessions: stickyCounts[b.Config.ID],
		}
		b.mu.RUnlock()
		out = append(out, snap)
	}
	return out
}
