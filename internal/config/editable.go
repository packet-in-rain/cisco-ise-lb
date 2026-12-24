package config

import (
	"fmt"
	"os"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// ClusterSettings holds all cluster-wide editable fields exposed via Web UI & Peer Config Sync.
// Node-local identity fields (node.id, node.interface, node.local_ip, peer.*, admin.listen_addr,
// admin.tls_*) are intentionally preserved per LB node.
type ClusterSettings struct {
	VIP                 string          `json:"vip"`
	LocalSubnet         string          `json:"local_subnet"`
	TransparentSourceIP bool            `json:"transparent_source_ip"`
	SameSubnetFallback  bool            `json:"same_subnet_snat_fallback"`
	RadiusEnabled       *bool           `json:"radius_enabled,omitempty"`
	TacacsEnabled       *bool           `json:"tacacs_enabled,omitempty"`
	RadiusAuthPort      int             `json:"radius_auth_port"`
	RadiusAcctPort      int             `json:"radius_acct_port"`
	TacacsPort          int             `json:"tacacs_port"`
	CoASNATToVIP        bool            `json:"coa_snat_to_vip"`
	CoAPorts            []int           `json:"coa_ports"`
	RadiusTTL           string          `json:"radius_ttl"`
	TacacsTTL           string          `json:"tacacs_ttl"`
	HealthCheckEnabled  bool            `json:"health_check_enabled"`
	HealthInterval      string          `json:"health_interval"`
	HealthTimeout       string          `json:"health_timeout"`
	FailThreshold       int             `json:"fail_threshold"`
	RiseThreshold       int             `json:"rise_threshold"`
	FailOpenOnAllDown   bool            `json:"fail_open_on_all_down"`
	RadiusUsername      string          `json:"radius_username"`
	RadiusSecret        string          `json:"radius_secret,omitempty"`
	RadiusSecretSet     bool            `json:"radius_secret_set"`
	Backends            []BackendConfig `json:"backends"`
	AdminUsername       string          `json:"admin_username"`
	NewAdminPassword    string          `json:"new_admin_password,omitempty"`
}

// ExtractClusterSettings returns a sanitized ClusterSettings snapshot safe to send to Web UI.
// Secrets are omitted (RadiusSecretSet indicates whether a secret is currently configured).
func (c *Config) ExtractClusterSettings() ClusterSettings {
	backends := make([]BackendConfig, len(c.Backends))
	copy(backends, c.Backends)
	coaPorts := make([]int, len(c.CoA.Ports))
	copy(coaPorts, c.CoA.Ports)

	return ClusterSettings{
		VIP:                 c.Node.VIP,
		LocalSubnet:         c.Node.LocalSubnet,
		TransparentSourceIP: c.Node.TransparentSourceIP,
		SameSubnetFallback:  c.Node.IsSameSubnetFallback(),
		RadiusEnabled:       BoolPtr(c.Listeners.IsRadiusEnabled()),
		TacacsEnabled:       BoolPtr(c.Listeners.IsTacacsEnabled()),
		RadiusAuthPort:      c.Listeners.RadiusAuthPort,
		RadiusAcctPort:      c.Listeners.RadiusAcctPort,
		TacacsPort:          c.Listeners.TacacsPort,
		CoASNATToVIP:        c.CoA.IsSNATToVIP(),
		CoAPorts:            coaPorts,
		RadiusTTL:           c.Persistence.RadiusTTL.Duration.String(),
		TacacsTTL:           c.Persistence.TacacsTTL.Duration.String(),
		HealthCheckEnabled:  c.HealthCheck.IsEnabled(),
		HealthInterval:      c.HealthCheck.Interval.Duration.String(),
		HealthTimeout:       c.HealthCheck.Timeout.Duration.String(),
		FailThreshold:       c.HealthCheck.FailThreshold,
		RiseThreshold:       c.HealthCheck.RiseThreshold,
		FailOpenOnAllDown:   c.HealthCheck.IsFailOpenOnAllDown(),
		RadiusUsername:      c.HealthCheck.RadiusUsername,
		RadiusSecretSet:     c.HealthCheck.RadiusSecret != "",
		Backends:            backends,
		AdminUsername:       c.Admin.Username,
	}
}

// CloneWithClusterSettings returns a validated deep copy of c with s applied,
// preserving node-local fields (node.id, interface, local_ip, peer, admin listen/tls).
func (c *Config) CloneWithClusterSettings(s ClusterSettings) (*Config, error) {
	next := *c

	oldVIP := c.Node.VIP
	next.Node.VIP = strings.TrimSpace(s.VIP)
	next.Node.LocalSubnet = strings.TrimSpace(s.LocalSubnet)
	next.Node.TransparentSourceIP = s.TransparentSourceIP
	next.Node.SameSubnetFallback = BoolPtr(s.SameSubnetFallback)

	// Keep bind_ip tracking vip automatically when it was bound to oldVIP.
	if next.Listeners.BindIP == "" || next.Listeners.BindIP == oldVIP {
		next.Listeners.BindIP = next.Node.VIP
	}
	if s.RadiusEnabled != nil {
		next.Listeners.RadiusEnabled = BoolPtr(*s.RadiusEnabled)
	}
	if s.TacacsEnabled != nil {
		next.Listeners.TacacsEnabled = BoolPtr(*s.TacacsEnabled)
	}
	if s.RadiusAuthPort > 0 {
		next.Listeners.RadiusAuthPort = s.RadiusAuthPort
	}
	if s.RadiusAcctPort > 0 {
		next.Listeners.RadiusAcctPort = s.RadiusAcctPort
	}
	if s.TacacsPort > 0 {
		next.Listeners.TacacsPort = s.TacacsPort
	}

	next.CoA.SNATToVIP = BoolPtr(s.CoASNATToVIP)
	if len(s.CoAPorts) > 0 {
		ports := make([]int, len(s.CoAPorts))
		copy(ports, s.CoAPorts)
		next.CoA.Ports = ports
	}

	if d, err := parseOptionalDuration(s.RadiusTTL, c.Persistence.RadiusTTL.Duration); err != nil {
		return nil, fmt.Errorf("radius_ttl: %w", err)
	} else {
		next.Persistence.RadiusTTL = Duration{Duration: d}
	}
	if d, err := parseOptionalDuration(s.TacacsTTL, c.Persistence.TacacsTTL.Duration); err != nil {
		return nil, fmt.Errorf("tacacs_ttl: %w", err)
	} else {
		next.Persistence.TacacsTTL = Duration{Duration: d}
	}

	next.HealthCheck.Enabled = BoolPtr(s.HealthCheckEnabled)
	next.HealthCheck.FailOpenOnAllDown = BoolPtr(s.FailOpenOnAllDown)
	if d, err := parseOptionalDuration(s.HealthInterval, c.HealthCheck.Interval.Duration); err != nil {
		return nil, fmt.Errorf("health_interval: %w", err)
	} else {
		next.HealthCheck.Interval = Duration{Duration: d}
	}
	if d, err := parseOptionalDuration(s.HealthTimeout, c.HealthCheck.Timeout.Duration); err != nil {
		return nil, fmt.Errorf("health_timeout: %w", err)
	} else {
		next.HealthCheck.Timeout = Duration{Duration: d}
	}
	if s.FailThreshold > 0 {
		next.HealthCheck.FailThreshold = s.FailThreshold
	}
	if s.RiseThreshold > 0 {
		next.HealthCheck.RiseThreshold = s.RiseThreshold
	}
	if strings.TrimSpace(s.RadiusUsername) != "" {
		next.HealthCheck.RadiusUsername = strings.TrimSpace(s.RadiusUsername)
	}
	if s.RadiusSecret != "" {
		next.HealthCheck.RadiusSecret = s.RadiusSecret
	}

	if s.Backends != nil {
		backends := make([]BackendConfig, len(s.Backends))
		for i, b := range s.Backends {
			b.ID = strings.TrimSpace(b.ID)
			b.Name = strings.TrimSpace(b.Name)
			b.IP = strings.TrimSpace(b.IP)
			backends[i] = b
		}
		next.Backends = backends
	}

	if strings.TrimSpace(s.AdminUsername) != "" {
		next.Admin.Username = strings.TrimSpace(s.AdminUsername)
	}
	if s.NewAdminPassword != "" {
		next.Admin.Password = s.NewAdminPassword
	}

	next.ApplyDefaults()
	if err := next.Validate(); err != nil {
		return nil, err
	}
	return &next, nil
}

func parseOptionalDuration(raw string, fallback time.Duration) (time.Duration, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return fallback, nil
	}
	return time.ParseDuration(raw)
}

// SaveAtomic writes cfg to path atomically with 0600 permissions.
func SaveAtomic(path string, cfg *Config) error {
	raw, err := yaml.Marshal(cfg)
	if err != nil {
		return fmt.Errorf("marshal config YAML: %w", err)
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return fmt.Errorf("write temp config %q: %w", tmp, err)
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("rename temp config to %q: %w", path, err)
	}
	return nil
}
