package config

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// Duration wraps time.Duration for friendly YAML parsing (e.g. "5s", "60m").
type Duration struct {
	time.Duration
}

func (d *Duration) UnmarshalYAML(value *yaml.Node) error {
	if value.Kind != yaml.ScalarNode {
		return fmt.Errorf("duration must be a scalar, got kind %d", value.Kind)
	}
	s := strings.TrimSpace(value.Value)
	if s == "" {
		d.Duration = 0
		return nil
	}
	parsed, err := time.ParseDuration(s)
	if err != nil {
		return fmt.Errorf("invalid duration %q: %w", s, err)
	}
	d.Duration = parsed
	return nil
}

func (d Duration) MarshalYAML() (any, error) {
	return d.Duration.String(), nil
}

type Config struct {
	Node        NodeConfig        `yaml:"node"`
	Listeners   ListenersConfig   `yaml:"listeners"`
	CoA         CoAConfig         `yaml:"coa"`
	Persistence PersistenceConfig `yaml:"persistence"`
	HealthCheck HealthCheckConfig `yaml:"health_check"`
	Backends    []BackendConfig   `yaml:"backends"`
	Peer        PeerConfig        `yaml:"peer"`
	Admin       AdminConfig       `yaml:"admin"`
}

type NodeConfig struct {
	ID                  string `yaml:"id"`
	Interface           string `yaml:"interface"`
	LocalIP             string `yaml:"local_ip"`
	LocalSubnet         string `yaml:"local_subnet"`
	VIP                 string `yaml:"vip"`
	TransparentSourceIP bool   `yaml:"transparent_source_ip"`
	SameSubnetFallback  *bool  `yaml:"same_subnet_snat_fallback"`
}

func (n NodeConfig) IsSameSubnetFallback() bool {
	if n.SameSubnetFallback == nil {
		return true
	}
	return *n.SameSubnetFallback
}

type ListenersConfig struct {
	BindIP            string   `yaml:"bind_ip"`
	RadiusEnabled     *bool    `yaml:"radius_enabled"`
	TacacsEnabled     *bool    `yaml:"tacacs_enabled"`
	RadiusAuthPort    int      `yaml:"radius_auth_port"`
	RadiusAcctPort    int      `yaml:"radius_acct_port"`
	TacacsPort        int      `yaml:"tacacs_port"`
	UDPSessionTimeout Duration `yaml:"udp_session_timeout"`
	TCPConnectTimeout Duration `yaml:"tcp_connect_timeout"`
	TCPIdleTimeout    Duration `yaml:"tcp_idle_timeout"`
}

func (l ListenersConfig) IsRadiusEnabled() bool {
	if l.RadiusEnabled == nil {
		return true
	}
	return *l.RadiusEnabled
}

func (l ListenersConfig) IsTacacsEnabled() bool {
	if l.TacacsEnabled == nil {
		return true
	}
	return *l.TacacsEnabled
}

type CoAConfig struct {
	SNATToVIP *bool `yaml:"snat_to_vip"`
	Ports     []int `yaml:"ports"`
}

func (c CoAConfig) IsSNATToVIP() bool {
	if c.SNATToVIP == nil {
		return true
	}
	return *c.SNATToVIP
}

type PersistenceConfig struct {
	RadiusTTL  Duration `yaml:"radius_ttl"`
	TacacsTTL  Duration `yaml:"tacacs_ttl"`
	MaxEntries int      `yaml:"max_entries"`
}

type HealthCheckConfig struct {
	Enabled           *bool    `yaml:"enabled"`
	Interval          Duration `yaml:"interval"`
	Timeout           Duration `yaml:"timeout"`
	FailThreshold     int      `yaml:"fail_threshold"`
	RiseThreshold     int      `yaml:"rise_threshold"`
	FailOpenOnAllDown *bool    `yaml:"fail_open_on_all_down"`
	RadiusUsername    string   `yaml:"radius_username"`
	RadiusPassword    string   `yaml:"radius_password"`
	RadiusSecret      string   `yaml:"radius_secret"`
}

func (h HealthCheckConfig) IsEnabled() bool {
	if h.Enabled == nil {
		return true
	}
	return *h.Enabled
}

func (h HealthCheckConfig) IsFailOpenOnAllDown() bool {
	if h.FailOpenOnAllDown == nil {
		return true
	}
	return *h.FailOpenOnAllDown
}

type BackendConfig struct {
	ID                   string `yaml:"id" json:"id"`
	Name                 string `yaml:"name" json:"name"`
	IP                   string `yaml:"ip" json:"ip"`
	RadiusAuthPort       int    `yaml:"radius_auth_port" json:"radius_auth_port"`
	RadiusAcctPort       int    `yaml:"radius_acct_port" json:"radius_acct_port"`
	TacacsPort           int    `yaml:"tacacs_port" json:"tacacs_port"`
	RadiusSecretOverride string `yaml:"radius_secret_override,omitempty" json:"radius_secret_override,omitempty"`
	Weight               int    `yaml:"weight" json:"weight"`
}

type PeerConfig struct {
	Enabled      bool     `yaml:"enabled"`
	ListenAddr   string   `yaml:"listen_addr"`
	RemoteAddr   string   `yaml:"remote_addr"`
	Secret       string   `yaml:"secret"`
	SyncInterval Duration `yaml:"sync_interval"`
}

type AdminConfig struct {
	ListenAddr         string `yaml:"listen_addr"`
	TLSEnabled         *bool  `yaml:"tls_enabled"`
	TLSCertFile        string `yaml:"tls_cert_file"`
	TLSKeyFile         string `yaml:"tls_key_file"`
	TLSAutoDir         string `yaml:"tls_auto_dir"`
	Username           string `yaml:"username"`
	Password           string `yaml:"password"`
	MetricsWithoutAuth *bool  `yaml:"metrics_without_auth"`
}

func (a AdminConfig) IsTLSEnabled() bool {
	if a.TLSEnabled == nil {
		return true
	}
	return *a.TLSEnabled
}

func (a AdminConfig) IsMetricsWithoutAuth() bool {
	if a.MetricsWithoutAuth == nil {
		return true
	}
	return *a.MetricsWithoutAuth
}

func BoolPtr(v bool) *bool {
	return &v
}

func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config %q: %w", path, err)
	}
	return Parse(data)
}

func Parse(data []byte) (*Config, error) {
	var cfg Config
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf("parse YAML config: %w", err)
	}
	cfg.ApplyDefaults()
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return &cfg, nil
}

func (c *Config) ApplyDefaults() {
	if c.Node.ID == "" {
		c.Node.ID = "lb-1"
	}
	if c.Node.Interface == "" {
		c.Node.Interface = "eth0"
	}
	if c.Node.SameSubnetFallback == nil {
		c.Node.SameSubnetFallback = BoolPtr(true)
	}

	if c.Listeners.BindIP == "" {
		if c.Node.VIP != "" {
			c.Listeners.BindIP = c.Node.VIP
		} else {
			c.Listeners.BindIP = "0.0.0.0"
		}
	}
	if c.Listeners.RadiusEnabled == nil {
		c.Listeners.RadiusEnabled = BoolPtr(true)
	}
	if c.Listeners.TacacsEnabled == nil {
		c.Listeners.TacacsEnabled = BoolPtr(true)
	}
	if c.Listeners.RadiusAuthPort == 0 {
		c.Listeners.RadiusAuthPort = 1812
	}
	if c.Listeners.RadiusAcctPort == 0 {
		c.Listeners.RadiusAcctPort = 1813
	}
	if c.Listeners.TacacsPort == 0 {
		c.Listeners.TacacsPort = 49
	}
	if c.Listeners.UDPSessionTimeout.Duration == 0 {
		c.Listeners.UDPSessionTimeout.Duration = 15 * time.Second
	}
	if c.Listeners.TCPConnectTimeout.Duration == 0 {
		c.Listeners.TCPConnectTimeout.Duration = 5 * time.Second
	}
	if c.Listeners.TCPIdleTimeout.Duration == 0 {
		c.Listeners.TCPIdleTimeout.Duration = 10 * time.Minute
	}

	if c.CoA.SNATToVIP == nil {
		c.CoA.SNATToVIP = BoolPtr(true)
	}
	if len(c.CoA.Ports) == 0 {
		c.CoA.Ports = []int{1700, 3799}
	}

	if c.Persistence.RadiusTTL.Duration == 0 {
		c.Persistence.RadiusTTL.Duration = 60 * time.Minute
	}
	if c.Persistence.TacacsTTL.Duration == 0 {
		c.Persistence.TacacsTTL.Duration = 30 * time.Minute
	}
	if c.Persistence.MaxEntries == 0 {
		c.Persistence.MaxEntries = 200000
	}

	if c.HealthCheck.Enabled == nil {
		c.HealthCheck.Enabled = BoolPtr(true)
	}
	if c.HealthCheck.FailOpenOnAllDown == nil {
		c.HealthCheck.FailOpenOnAllDown = BoolPtr(true)
	}
	if c.HealthCheck.Interval.Duration == 0 {
		c.HealthCheck.Interval.Duration = 5 * time.Second
	}
	if c.HealthCheck.Timeout.Duration == 0 {
		c.HealthCheck.Timeout.Duration = 2 * time.Second
	}
	if c.HealthCheck.FailThreshold == 0 {
		c.HealthCheck.FailThreshold = 2
	}
	if c.HealthCheck.RiseThreshold == 0 {
		c.HealthCheck.RiseThreshold = 3
	}
	if c.HealthCheck.RadiusUsername == "" {
		c.HealthCheck.RadiusUsername = "ise-lb-healthcheck"
	}
	if c.HealthCheck.RadiusPassword == "" {
		c.HealthCheck.RadiusPassword = "healthcheck"
	}

	for i := range c.Backends {
		b := &c.Backends[i]
		if b.Name == "" {
			b.Name = b.ID
		}
		if b.RadiusAuthPort == 0 {
			b.RadiusAuthPort = 1812
		}
		if b.RadiusAcctPort == 0 {
			b.RadiusAcctPort = 1813
		}
		if b.TacacsPort == 0 {
			b.TacacsPort = 49
		}
		if b.Weight <= 0 {
			b.Weight = 100
		}
	}

	if c.Peer.ListenAddr == "" {
		c.Peer.ListenAddr = ":7946"
	}
	if c.Peer.SyncInterval.Duration == 0 {
		c.Peer.SyncInterval.Duration = time.Second
	}

	if c.Admin.ListenAddr == "" {
		c.Admin.ListenAddr = ":8443"
	}
	if c.Admin.TLSEnabled == nil {
		c.Admin.TLSEnabled = BoolPtr(true)
	}
	if c.Admin.MetricsWithoutAuth == nil {
		c.Admin.MetricsWithoutAuth = BoolPtr(true)
	}
	if c.Admin.Username == "" {
		c.Admin.Username = "admin"
	}
}

func (c *Config) Validate() error {
	var errs []string

	if strings.TrimSpace(c.Node.ID) == "" {
		errs = append(errs, "node.id must not be empty")
	}
	if c.Node.LocalIP != "" && net.ParseIP(c.Node.LocalIP) == nil {
		errs = append(errs, fmt.Sprintf("node.local_ip %q is not a valid IP", c.Node.LocalIP))
	}
	if c.Node.LocalSubnet != "" {
		if _, _, err := net.ParseCIDR(c.Node.LocalSubnet); err != nil {
			errs = append(errs, fmt.Sprintf("node.local_subnet %q is not a valid CIDR", c.Node.LocalSubnet))
		}
	}
	if c.Node.VIP != "" && net.ParseIP(c.Node.VIP) == nil {
		errs = append(errs, fmt.Sprintf("node.vip %q is not a valid IP", c.Node.VIP))
	}
	if c.Listeners.BindIP != "" && net.ParseIP(c.Listeners.BindIP) == nil {
		errs = append(errs, fmt.Sprintf("listeners.bind_ip %q is not a valid IP", c.Listeners.BindIP))
	}
	if !c.Listeners.IsRadiusEnabled() && !c.Listeners.IsTacacsEnabled() {
		errs = append(errs, "at least one protocol (listeners.radius_enabled or listeners.tacacs_enabled) must be enabled")
	}
	if err := validatePort("listeners.radius_auth_port", c.Listeners.RadiusAuthPort); err != nil {
		errs = append(errs, err.Error())
	}
	if err := validatePort("listeners.radius_acct_port", c.Listeners.RadiusAcctPort); err != nil {
		errs = append(errs, err.Error())
	}
	if err := validatePort("listeners.tacacs_port", c.Listeners.TacacsPort); err != nil {
		errs = append(errs, err.Error())
	}
	if c.Listeners.RadiusAuthPort == c.Listeners.RadiusAcctPort {
		errs = append(errs, "listeners.radius_auth_port and listeners.radius_acct_port must differ")
	}
	for _, p := range c.CoA.Ports {
		if err := validatePort("coa.ports", p); err != nil {
			errs = append(errs, err.Error())
		}
	}

	if c.Persistence.RadiusTTL.Duration < time.Second {
		errs = append(errs, "persistence.radius_ttl must be >= 1s")
	}
	if c.Persistence.TacacsTTL.Duration < time.Second {
		errs = append(errs, "persistence.tacacs_ttl must be >= 1s")
	}
	if c.Persistence.MaxEntries < 100 {
		errs = append(errs, "persistence.max_entries must be >= 100")
	}

	if len(c.Backends) == 0 {
		errs = append(errs, "at least one ISE backend must be configured under backends")
	}
	seenIDs := make(map[string]bool, len(c.Backends))
	for i, b := range c.Backends {
		prefix := fmt.Sprintf("backends[%d]", i)
		if strings.TrimSpace(b.ID) == "" {
			errs = append(errs, prefix+".id must not be empty")
		} else if seenIDs[b.ID] {
			errs = append(errs, fmt.Sprintf("duplicate backend id %q", b.ID))
		} else {
			seenIDs[b.ID] = true
		}
		if net.ParseIP(b.IP) == nil {
			errs = append(errs, fmt.Sprintf("%s.ip %q is not a valid IP", prefix, b.IP))
		}
		if err := validatePort(prefix+".radius_auth_port", b.RadiusAuthPort); err != nil {
			errs = append(errs, err.Error())
		}
		if err := validatePort(prefix+".radius_acct_port", b.RadiusAcctPort); err != nil {
			errs = append(errs, err.Error())
		}
		if err := validatePort(prefix+".tacacs_port", b.TacacsPort); err != nil {
			errs = append(errs, err.Error())
		}
		if c.HealthCheck.IsEnabled() && c.Listeners.IsRadiusEnabled() && c.EffectiveRadiusSecret(b) == "" {
			errs = append(errs, fmt.Sprintf("%s: health_check.radius_secret (or radius_secret_override) is required when health checks and RADIUS are enabled", prefix))
		}
	}

	if c.HealthCheck.IsEnabled() {
		if c.HealthCheck.Interval.Duration < 500*time.Millisecond {
			errs = append(errs, "health_check.interval must be >= 500ms")
		}
		if c.HealthCheck.Timeout.Duration < 100*time.Millisecond {
			errs = append(errs, "health_check.timeout must be >= 100ms")
		}
		if c.HealthCheck.Timeout.Duration >= c.HealthCheck.Interval.Duration {
			errs = append(errs, "health_check.timeout must be smaller than health_check.interval")
		}
		if c.HealthCheck.FailThreshold < 1 {
			errs = append(errs, "health_check.fail_threshold must be >= 1")
		}
		if c.HealthCheck.RiseThreshold < 1 {
			errs = append(errs, "health_check.rise_threshold must be >= 1")
		}
	}

	if c.Peer.Enabled {
		if strings.TrimSpace(c.Peer.RemoteAddr) == "" {
			errs = append(errs, "peer.remote_addr is required when peer.enabled is true")
		}
		if strings.TrimSpace(c.Peer.Secret) == "" {
			errs = append(errs, "peer.secret is required when peer.enabled is true")
		}
		if c.Peer.SyncInterval.Duration < 200*time.Millisecond {
			errs = append(errs, "peer.sync_interval must be >= 200ms")
		}
	}

	if len(errs) > 0 {
		return errors.New("invalid config:\n - " + strings.Join(errs, "\n - "))
	}
	return nil
}

func validatePort(field string, port int) error {
	if port < 1 || port > 65535 {
		return fmt.Errorf("%s (%d) must be in range 1..65535", field, port)
	}
	return nil
}

func (c *Config) EffectiveRadiusSecret(b BackendConfig) string {
	if b.RadiusSecretOverride != "" {
		return b.RadiusSecretOverride
	}
	return c.HealthCheck.RadiusSecret
}

// CheckAdminPassword verifies username/password against configured credentials.
// Admin.Password supports plaintext or "sha256:<lowercase-hex>".
func (c *Config) CheckAdminPassword(username, password string) bool {
	if subtle.ConstantTimeCompare([]byte(username), []byte(c.Admin.Username)) != 1 {
		return false
	}
	stored := c.Admin.Password
	if stored == "" {
		return true
	}
	if strings.HasPrefix(stored, "sha256:") {
		expectedHex := strings.ToLower(strings.TrimPrefix(stored, "sha256:"))
		sum := sha256.Sum256([]byte(password))
		actualHex := hex.EncodeToString(sum[:])
		return subtle.ConstantTimeCompare([]byte(actualHex), []byte(expectedHex)) == 1
	}
	return subtle.ConstantTimeCompare([]byte(password), []byte(stored)) == 1
}
