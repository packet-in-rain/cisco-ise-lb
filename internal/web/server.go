package web

import (
	"context"
	"crypto/tls"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"iselb/internal/balancer"
	"iselb/internal/config"
)

//go:embed static/*
var staticFS embed.FS

const AppVersion = "1.0.0"

type StatusResponse struct {
	Version             string                     `json:"version"`
	NodeID              string                     `json:"node_id"`
	Interface           string                     `json:"interface"`
	LocalIP             string                     `json:"local_ip"`
	VIP                 string                     `json:"vip"`
	LocalSubnet         string                     `json:"local_subnet"`
	TransparentSourceIP bool                       `json:"transparent_source_ip"`
	SameSubnetFallback  bool                       `json:"same_subnet_snat_fallback"`
	RadiusEnabled       bool                       `json:"radius_enabled"`
	TacacsEnabled       bool                       `json:"tacacs_enabled"`
	RadiusAuthPort      int                        `json:"radius_auth_port"`
	RadiusAcctPort      int                        `json:"radius_acct_port"`
	TacacsPort          int                        `json:"tacacs_port"`
	VRRPMaster          bool                       `json:"vrrp_master"`
	CoASNATToVIP        bool                       `json:"coa_snat_to_vip"`
	CoAPorts            []int                      `json:"coa_ports"`
	UptimeSeconds       int64                      `json:"uptime_seconds"`
	Peer                balancer.PeerStatus        `json:"peer"`
	StickyRadiusCount   int                        `json:"sticky_radius_count"`
	StickyTacacsCount   int                        `json:"sticky_tacacs_count"`
	Backends            []balancer.BackendSnapshot `json:"backends"`
	Events              []balancer.Event           `json:"events"`
}

type ConfigSaveResult struct {
	OldVIP     string `json:"old_vip"`
	NewVIP     string `json:"new_vip"`
	PeerSynced bool   `json:"peer_synced"`
	PeerError  string `json:"peer_error,omitempty"`
}

type Server struct {
	cfg           *config.Config
	registry      *balancer.Registry
	configSaveFn  func(ctx context.Context, s config.ClusterSettings, actor string) (ConfigSaveResult, error)
	httpSrv       *http.Server
	ln            net.Listener
}

func NewServer(cfg *config.Config, reg *balancer.Registry) *Server {
	return &Server{
		cfg:      cfg,
		registry: reg,
	}
}

func (s *Server) SetConfigSaveHandler(fn func(ctx context.Context, settings config.ClusterSettings, actor string) (ConfigSaveResult, error)) {
	s.configSaveFn = fn
}

func (s *Server) Start(ctx context.Context) error {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", s.handleHealthz)
	mux.HandleFunc("/metrics", s.handleMetrics)
	mux.HandleFunc("/api/v1/status", s.requireBasicAuth(s.handleStatus))
	mux.HandleFunc("/api/v1/config", s.requireBasicAuth(s.handleConfig))
	mux.HandleFunc("/api/v1/sessions", s.requireBasicAuth(s.handleSessions))
	mux.HandleFunc("/api/v1/backends/", s.requireBasicAuth(s.handleBackendAction))

	subFS, err := fs.Sub(staticFS, "static")
	if err != nil {
		return err
	}
	fileServer := http.FileServer(http.FS(subFS))
	mux.Handle("/", s.requireBasicAuth(func(w http.ResponseWriter, r *http.Request) {
		fileServer.ServeHTTP(w, r)
	}))

	s.httpSrv = &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}

	rawLn, err := net.Listen("tcp4", s.cfg.Admin.ListenAddr)
	if err != nil {
		return fmt.Errorf("listen admin on %s: %w", s.cfg.Admin.ListenAddr, err)
	}

	if s.cfg.Admin.IsTLSEnabled() {
		tlsCfg, err := EnsureTLSConfig(s.cfg)
		if err != nil {
			_ = rawLn.Close()
			return err
		}
		s.ln = tls.NewListener(rawLn, tlsCfg)
		log.Printf("[ADMIN-UI] HTTPS dashboard listening on https://%s", rawLn.Addr())
	} else {
		s.ln = rawLn
		log.Printf("[ADMIN-UI] HTTP dashboard listening on http://%s", rawLn.Addr())
	}

	go func() {
		if err := s.httpSrv.Serve(s.ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Printf("[ADMIN-UI] server error: %v", err)
		}
	}()

	go func() {
		<-ctx.Done()
		shutCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = s.Close(shutCtx)
	}()
	return nil
}

func (s *Server) BoundAddr() string {
	if s.ln == nil {
		return ""
	}
	return s.ln.Addr().String()
}

func (s *Server) Close(ctx context.Context) error {
	if s.httpSrv != nil {
		return s.httpSrv.Shutdown(ctx)
	}
	return nil
}

func (s *Server) requireBasicAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.cfg.Admin.Password == "" {
			next(w, r)
			return
		}
		user, pass, ok := r.BasicAuth()
		if !ok || !s.cfg.CheckAdminPassword(user, pass) {
			w.Header().Set("WWW-Authenticate", `Basic realm="ISE-LB Admin"`)
			http.Error(w, "Unauthorized", http.StatusUnauthorized)
			return
		}
		next(w, r)
	}
}

func (s *Server) handleHealthz(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"status":      "ok",
		"node_id":     s.cfg.Node.ID,
		"vrrp_master": s.registry.IsVRRPMaster(),
	})
}

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	rc, tc := s.registry.Sticky().CountsByProtocol()
	resp := StatusResponse{
		Version:             AppVersion,
		NodeID:              s.cfg.Node.ID,
		Interface:           s.cfg.Node.Interface,
		LocalIP:             s.cfg.Node.LocalIP,
		VIP:                 s.cfg.Node.VIP,
		LocalSubnet:         s.cfg.Node.LocalSubnet,
		TransparentSourceIP: s.cfg.Node.TransparentSourceIP,
		SameSubnetFallback:  s.cfg.Node.IsSameSubnetFallback(),
		RadiusEnabled:       s.cfg.Listeners.IsRadiusEnabled(),
		TacacsEnabled:       s.cfg.Listeners.IsTacacsEnabled(),
		RadiusAuthPort:      s.cfg.Listeners.RadiusAuthPort,
		RadiusAcctPort:      s.cfg.Listeners.RadiusAcctPort,
		TacacsPort:          s.cfg.Listeners.TacacsPort,
		VRRPMaster:          s.registry.IsVRRPMaster(),
		CoASNATToVIP:        s.cfg.CoA.IsSNATToVIP(),
		CoAPorts:            s.cfg.CoA.Ports,
		UptimeSeconds:       int64(time.Since(s.registry.StartedAt()).Seconds()),
		Peer:                s.registry.PeerStatus(),
		StickyRadiusCount:   rc,
		StickyTacacsCount:   tc,
		Backends:            s.registry.SnapshotBackends(),
		Events:              s.registry.Events(60),
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}

func (s *Server) handleConfig(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(s.cfg.ExtractClusterSettings())
	case http.MethodPut, http.MethodPost:
		if s.configSaveFn == nil {
			http.Error(w, "interactive config editing is not enabled on this instance", http.StatusNotImplemented)
			return
		}
		var settings config.ClusterSettings
		if err := json.NewDecoder(r.Body).Decode(&settings); err != nil {
			http.Error(w, "invalid JSON payload: "+err.Error(), http.StatusBadRequest)
			return
		}
		actor := "WebUI"
		if user, _, ok := r.BasicAuth(); ok && user != "" {
			actor = "WebUI:" + user
		}
		res, err := s.configSaveFn(r.Context(), settings, actor)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status":      "applied",
			"old_vip":     res.OldVIP,
			"new_vip":     res.NewVIP,
			"peer_synced": res.PeerSynced,
			"peer_error":  res.PeerError,
		})
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (s *Server) handleSessions(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		q := r.URL.Query().Get("q")
		limit := 100
		if rawLimit := r.URL.Query().Get("limit"); rawLimit != "" {
			if n, err := strconv.Atoi(rawLimit); err == nil && n > 0 && n <= 1000 {
				limit = n
			}
		}
		entries := s.registry.Sticky().Query(q, limit)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"count":    len(entries),
			"sessions": entries,
		})
	case http.MethodDelete:
		if r.URL.Query().Get("all") == "true" {
			cleared := s.registry.Sticky().Clear()
			s.registry.AddEvent("warn", "admin", fmt.Sprintf("Cleared all %d active sticky sessions", cleared))
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"cleared": cleared})
			return
		}
		protocol := r.URL.Query().Get("protocol")
		key := r.URL.Query().Get("key")
		if protocol == "" || key == "" {
			http.Error(w, "protocol and key query parameters are required", http.StatusBadRequest)
			return
		}
		deleted := s.registry.Sticky().Delete(protocol, key)
		if deleted {
			s.registry.AddEvent("info", "admin", fmt.Sprintf("Evicted sticky session %s (%s)", key, protocol))
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"deleted": deleted})
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (s *Server) handleBackendAction(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	// Expect path: /api/v1/backends/{id}/maintenance
	trimmed := strings.TrimPrefix(r.URL.Path, "/api/v1/backends/")
	parts := strings.Split(strings.Trim(trimmed, "/"), "/")
	if len(parts) != 2 || parts[1] != "maintenance" {
		http.NotFound(w, r)
		return
	}
	backendID := parts[0]

	var body struct {
		Maintenance bool `json:"maintenance"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, "invalid json body", http.StatusBadRequest)
		return
	}
	actor := "API"
	if user, _, ok := r.BasicAuth(); ok && user != "" {
		actor = "Web/API:" + user
	}
	if err := s.registry.SetMaintenance(backendID, body.Maintenance, actor); err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"backend_id":  backendID,
		"maintenance": body.Maintenance,
	})
}

func (s *Server) handleMetrics(w http.ResponseWriter, r *http.Request) {
	if !s.cfg.Admin.IsMetricsWithoutAuth() && s.cfg.Admin.Password != "" {
		user, pass, ok := r.BasicAuth()
		if !ok || !s.cfg.CheckAdminPassword(user, pass) {
			w.Header().Set("WWW-Authenticate", `Basic realm="ISE-LB Metrics"`)
			http.Error(w, "Unauthorized", http.StatusUnauthorized)
			return
		}
	}

	var b strings.Builder
	vrrpVal := 0
	if s.registry.IsVRRPMaster() {
		vrrpVal = 1
	}
	peerVal := 0
	if s.registry.PeerStatus().Alive {
		peerVal = 1
	}
	rc, tc := s.registry.Sticky().CountsByProtocol()

	fmt.Fprintf(&b, "# HELP iselb_vrrp_is_master Whether this load balancer currently holds the VRRP VIP (1=MASTER, 0=BACKUP)\n")
	fmt.Fprintf(&b, "# TYPE iselb_vrrp_is_master gauge\n")
	fmt.Fprintf(&b, "iselb_vrrp_is_master{node=%q} %d\n", s.cfg.Node.ID, vrrpVal)

	fmt.Fprintf(&b, "# HELP iselb_peer_up Whether peer load balancer sync is healthy\n")
	fmt.Fprintf(&b, "# TYPE iselb_peer_up gauge\n")
	fmt.Fprintf(&b, "iselb_peer_up{node=%q} %d\n", s.cfg.Node.ID, peerVal)

	radEnVal, tacEnVal := 0, 0
	if s.cfg.Listeners.IsRadiusEnabled() {
		radEnVal = 1
	}
	if s.cfg.Listeners.IsTacacsEnabled() {
		tacEnVal = 1
	}
	fmt.Fprintf(&b, "# HELP iselb_service_enabled Whether protocol proxy is enabled (1=enabled, 0=disabled)\n")
	fmt.Fprintf(&b, "# TYPE iselb_service_enabled gauge\n")
	fmt.Fprintf(&b, "iselb_service_enabled{service=\"radius\"} %d\n", radEnVal)
	fmt.Fprintf(&b, "iselb_service_enabled{service=\"tacacs\"} %d\n", tacEnVal)

	fmt.Fprintf(&b, "# HELP iselb_sticky_sessions_active Active sticky sessions by protocol\n")
	fmt.Fprintf(&b, "# TYPE iselb_sticky_sessions_active gauge\n")
	fmt.Fprintf(&b, "iselb_sticky_sessions_active{protocol=\"radius\"} %d\n", rc)
	fmt.Fprintf(&b, "iselb_sticky_sessions_active{protocol=\"tacacs\"} %d\n", tc)

	fmt.Fprintf(&b, "# HELP iselb_backend_up Health status of Cisco ISE backend service (1=UP, 0=DOWN)\n")
	fmt.Fprintf(&b, "# TYPE iselb_backend_up gauge\n")
	fmt.Fprintf(&b, "# HELP iselb_backend_maintenance Maintenance status of Cisco ISE backend (1=maintenance, 0=active)\n")
	fmt.Fprintf(&b, "# TYPE iselb_backend_maintenance gauge\n")
	fmt.Fprintf(&b, "# HELP iselb_backend_probe_latency_ms Last successful health probe latency in milliseconds\n")
	fmt.Fprintf(&b, "# TYPE iselb_backend_probe_latency_ms gauge\n")
	fmt.Fprintf(&b, "# HELP iselb_requests_total Total routed AAA packets/connections per ISE node\n")
	fmt.Fprintf(&b, "# TYPE iselb_requests_total counter\n")
	fmt.Fprintf(&b, "# HELP iselb_errors_total Total proxy errors per ISE node\n")
	fmt.Fprintf(&b, "# TYPE iselb_errors_total counter\n")

	for _, snap := range s.registry.SnapshotBackends() {
		rUp, tUp, maint := 0, 0, 0
		if snap.RadiusHealth.Up {
			rUp = 1
		}
		if snap.TacacsHealth.Up {
			tUp = 1
		}
		if snap.Maintenance {
			maint = 1
		}
		fmt.Fprintf(&b, "iselb_backend_up{backend=%q,ip=%q,service=\"radius\"} %d\n", snap.ID, snap.IP, rUp)
		fmt.Fprintf(&b, "iselb_backend_up{backend=%q,ip=%q,service=\"tacacs\"} %d\n", snap.ID, snap.IP, tUp)
		fmt.Fprintf(&b, "iselb_backend_maintenance{backend=%q,ip=%q} %d\n", snap.ID, snap.IP, maint)
		fmt.Fprintf(&b, "iselb_backend_probe_latency_ms{backend=%q,service=\"radius\"} %.3f\n", snap.ID, snap.RadiusHealth.LatencyMS)
		fmt.Fprintf(&b, "iselb_backend_probe_latency_ms{backend=%q,service=\"tacacs\"} %.3f\n", snap.ID, snap.TacacsHealth.LatencyMS)
		fmt.Fprintf(&b, "iselb_requests_total{backend=%q,service=\"radius_auth\"} %d\n", snap.ID, snap.RadiusAuthPackets)
		fmt.Fprintf(&b, "iselb_requests_total{backend=%q,service=\"radius_acct\"} %d\n", snap.ID, snap.RadiusAcctPackets)
		fmt.Fprintf(&b, "iselb_requests_total{backend=%q,service=\"tacacs\"} %d\n", snap.ID, snap.TacacsConns)
		fmt.Fprintf(&b, "iselb_errors_total{backend=%q} %d\n", snap.ID, snap.Errors)
	}

	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	_, _ = w.Write([]byte(b.String()))
}
