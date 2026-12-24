package config

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"
	"time"
)

func TestParseAndDefaults(t *testing.T) {
	raw := `
node:
  id: lb-1
  interface: ens160
  local_ip: 10.20.99.2
  vip: 10.20.99.10
  transparent_source_ip: true
health_check:
  radius_secret: SuperSecret123
backends:
  - id: ise-1
    name: Cisco ISE Primary
    ip: 10.20.99.11
  - id: ise-2
    name: Cisco ISE Secondary
    ip: 10.20.99.12
peer:
  enabled: true
  listen_addr: 10.20.99.2:7946
  remote_addr: 10.20.99.3:7946
  secret: PeerSecretXYZ
admin:
  password: secret
`
	cfg, err := Parse([]byte(raw))
	if err != nil {
		t.Fatalf("unexpected parse error: %v", err)
	}
	if cfg.Listeners.BindIP != "10.20.99.10" {
		t.Fatalf("expected bind_ip to default to vip, got %q", cfg.Listeners.BindIP)
	}
	if cfg.Listeners.RadiusAuthPort != 1812 || cfg.Listeners.RadiusAcctPort != 1813 || cfg.Listeners.TacacsPort != 49 {
		t.Fatalf("unexpected default ports: %+v", cfg.Listeners)
	}
	if !cfg.CoA.IsSNATToVIP() {
		t.Fatal("expected coa.snat_to_vip default true")
	}
	if !cfg.Node.IsSameSubnetFallback() {
		t.Fatal("expected node.same_subnet_snat_fallback default true")
	}
	if cfg.Persistence.RadiusTTL.Duration != 60*time.Minute {
		t.Fatalf("unexpected radius_ttl: %v", cfg.Persistence.RadiusTTL.Duration)
	}
	if !cfg.CheckAdminPassword("admin", "secret") {
		t.Fatal("expected admin plaintext password to match")
	}
	if cfg.CheckAdminPassword("admin", "wrong") {
		t.Fatal("expected wrong password to fail")
	}
}

func TestSHA256AdminPassword(t *testing.T) {
	sum := sha256.Sum256([]byte("MyStrongPass!"))
	cfg := &Config{
		Admin: AdminConfig{
			Username: "netops",
			Password: "sha256:" + hex.EncodeToString(sum[:]),
		},
	}
	if !cfg.CheckAdminPassword("netops", "MyStrongPass!") {
		t.Fatal("expected sha256 password check to pass")
	}
	if cfg.CheckAdminPassword("netops", "bad") {
		t.Fatal("expected sha256 password check to reject invalid password")
	}
}

func TestValidateRejectsInvalidConfigs(t *testing.T) {
	_, err := Parse([]byte(`
node:
  id: lb-1
  local_subnet: not-a-cidr
  vip: not-an-ip
backends:
  - id: ise-1
    ip: 10.20.99.11
  - id: ise-1
    ip: 10.20.99.12
`))
	if err == nil {
		t.Fatal("expected validation error")
	}
	msg := err.Error()
	for _, want := range []string{"node.local_subnet", "node.vip", "duplicate backend id", "radius_secret"} {
		if !strings.Contains(msg, want) {
			t.Fatalf("expected error %q to contain %q", msg, want)
		}
	}
}

func TestCloneWithClusterSettingsPreservesNodeIdentity(t *testing.T) {
	base, err := Parse([]byte(`
node:
  id: lb-2
  interface: ens33
  local_ip: 10.20.99.22
  local_subnet: 10.20.99.0/24
  vip: 10.20.99.20
  transparent_source_ip: false
health_check:
  radius_secret: OrigSecret123
backends:
  - id: ise-1
    name: ISE-1
    ip: 10.20.99.11
peer:
  enabled: true
  listen_addr: 10.20.99.22:7946
  remote_addr: 10.20.99.21:7946
  secret: PeerTok
admin:
  username: admin
  password: OldPassword
`))
	if err != nil {
		t.Fatalf("parse base: %v", err)
	}
	s := base.ExtractClusterSettings()
	if !s.RadiusSecretSet || s.RadiusSecret != "" {
		t.Fatalf("expected secret masked on extract, got %+v", s)
	}
	s.VIP = "10.20.99.10"
	s.TransparentSourceIP = true
	s.Backends = append(s.Backends, BackendConfig{ID: "ise-2", Name: "ISE-2", IP: "10.20.99.12"})

	updated, err := base.CloneWithClusterSettings(s)
	if err != nil {
		t.Fatalf("CloneWithClusterSettings failed: %v", err)
	}
	if updated.Node.ID != "lb-2" || updated.Node.LocalIP != "10.20.99.22" || updated.Peer.RemoteAddr != "10.20.99.21:7946" {
		t.Fatalf("node-local fields were altered: %+v / %+v", updated.Node, updated.Peer)
	}
	if updated.Node.VIP != "10.20.99.10" || updated.Listeners.BindIP != "10.20.99.10" {
		t.Fatalf("expected VIP & BindIP updated to .10, got vip=%s bind=%s", updated.Node.VIP, updated.Listeners.BindIP)
	}
	if !updated.Node.TransparentSourceIP {
		t.Fatal("expected transparent_source_ip=true")
	}
	if updated.HealthCheck.RadiusSecret != "OrigSecret123" || updated.Admin.Password != "OldPassword" {
		t.Fatal("expected empty secret/password in update to preserve existing values")
	}
	if len(updated.Backends) != 2 {
		t.Fatalf("expected 2 backends, got %d", len(updated.Backends))
	}

	// Disabling TACACS+ alone succeeds.
	s.TacacsEnabled = BoolPtr(false)
	onlyRad, err := updated.CloneWithClusterSettings(s)
	if err != nil {
		t.Fatalf("expected disabling TACACS+ alone to succeed, got: %v", err)
	}
	if onlyRad.Listeners.IsTacacsEnabled() || !onlyRad.Listeners.IsRadiusEnabled() {
		t.Fatalf("expected radius=true tacacs=false, got radius=%v tacacs=%v", onlyRad.Listeners.IsRadiusEnabled(), onlyRad.Listeners.IsTacacsEnabled())
	}

	// Disabling BOTH protocols must fail validation.
	s.RadiusEnabled = BoolPtr(false)
	if _, err := updated.CloneWithClusterSettings(s); err == nil {
		t.Fatal("expected error when both RADIUS and TACACS+ are disabled")
	}
}
