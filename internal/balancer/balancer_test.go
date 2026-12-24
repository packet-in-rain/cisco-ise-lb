package balancer

import (
	"fmt"
	"testing"
	"time"

	"iselb/internal/config"
)

func testConfig() *config.Config {
	cfg, err := config.Parse([]byte(`
node:
  id: lb-test
  local_ip: 127.0.0.1
  vip: 127.0.0.1
  transparent_source_ip: false
health_check:
  enabled: true
  interval: 5s
  timeout: 1s
  fail_threshold: 2
  rise_threshold: 2
  radius_secret: TestSecret123
backends:
  - id: ise-1
    name: ISE Primary
    ip: 127.0.0.1
    radius_auth_port: 18121
    radius_acct_port: 18131
    tacacs_port: 4901
  - id: ise-2
    name: ISE Secondary
    ip: 127.0.0.1
    radius_auth_port: 18122
    radius_acct_port: 18132
    tacacs_port: 4902
`))
	if err != nil {
		panic(err)
	}
	return cfg
}

func TestStickyDistributionAndMACSearch(t *testing.T) {
	reg := NewRegistry(testConfig())

	counts := map[string]int{}
	for i := 0; i < 40; i++ {
		mac := fmt.Sprintf("mac:00:50:56:aa:bb:%02x", i)
		b1, hit1, _ := reg.Select(ServiceRADIUS, mac, "calling-station-id", "10.50.0.10", fmt.Sprintf("user%d", i))
		if hit1 {
			t.Fatalf("expected first select to be cache miss for %s", mac)
		}
		// Second request (e.g. Accounting or EAP round 2) MUST hit exact same ISE node.
		b2, hit2, _ := reg.Select(ServiceRADIUS, mac, "calling-station-id", "10.50.0.10", fmt.Sprintf("user%d", i))
		if !hit2 || b1.Config.ID != b2.Config.ID {
			t.Fatalf("expected sticky hit to %s, got hit=%v node=%s", b1.Config.ID, hit2, b2.Config.ID)
		}
		counts[b1.Config.ID]++
	}

	if counts["ise-1"] < 10 || counts["ise-2"] < 10 {
		t.Fatalf("expected balanced WLC client split across ISE-1 and ISE-2, got %v", counts)
	}

	// Verify normalized Cisco MAC search ("0050.56aa.bb05" and "00-50-56-AA-BB-05").
	for _, query := range []string{"0050.56aa.bb05", "00-50-56-AA-BB-05", "00:50:56:aa:bb:05"} {
		res := reg.Sticky().Query(query, 10)
		if len(res) != 1 || res[0].Key != "mac:00:50:56:aa:bb:05" {
			t.Fatalf("search %q failed, got %+v", query, res)
		}
	}
}

func TestIndependentServiceFailoverAndMaintenance(t *testing.T) {
	reg := NewRegistry(testConfig())
	ise1 := reg.GetBackend("ise-1")

	// Pin both RADIUS and TACACS to ise-1 first via direct merge.
	now := time.Now()
	reg.Sticky().Merge([]SessionEntry{
		{Key: "mac:aa:bb:cc:dd:ee:01", Protocol: ServiceRADIUS, BackendID: "ise-1", ClientIP: "10.50.0.1", CreatedAt: now, UpdatedAt: now, ExpiresAt: now.Add(time.Hour)},
		{Key: "ip:10.50.0.1", Protocol: ServiceTACACS, BackendID: "ise-1", ClientIP: "10.50.0.1", CreatedAt: now, UpdatedAt: now, ExpiresAt: now.Add(time.Hour)},
	})

	// Simulate 2 RADIUS failures on ise-1 -> RADIUS goes DOWN, TACACS remains UP!
	reg.applyProbeResult(ise1, ServiceRADIUS, false, 0, fmt.Errorf("timeout"))
	reg.applyProbeResult(ise1, ServiceRADIUS, false, 0, fmt.Errorf("timeout"))

	if ise1.RadiusHealth().Up {
		t.Fatal("expected ise-1 RADIUS to be DOWN after 2 failures")
	}
	if !ise1.TacacsHealth().Up {
		t.Fatal("expected ise-1 TACACS to remain UP independently")
	}

	// RADIUS must immediately fail over to ise-2, while TACACS stays on ise-1!
	rb, _, _ := reg.Select(ServiceRADIUS, "mac:aa:bb:cc:dd:ee:01", "calling-station-id", "10.50.0.1", "u1")
	if rb.Config.ID != "ise-2" {
		t.Fatalf("expected RADIUS failover to ise-2, got %s", rb.Config.ID)
	}
	tb, hit, _ := reg.Select(ServiceTACACS, "ip:10.50.0.1", "source-ip", "10.50.0.1", "")
	if !hit || tb.Config.ID != "ise-1" {
		t.Fatalf("expected TACACS to stay pinned to ise-1, got hit=%v node=%s", hit, tb.Config.ID)
	}

	// Put ise-1 into Maintenance -> TACACS must now evacuate to ise-2 immediately!
	if err := reg.SetMaintenance("ise-1", true, "admin"); err != nil {
		t.Fatalf("SetMaintenance failed: %v", err)
	}
	tb2, _, _ := reg.Select(ServiceTACACS, "ip:10.50.0.1", "source-ip", "10.50.0.1", "")
	if tb2.Config.ID != "ise-2" {
		t.Fatalf("expected TACACS to evacuate to ise-2 in Maintenance, got %s", tb2.Config.ID)
	}

	// Recovery requires rise_threshold (2) passes on RADIUS.
	reg.applyProbeResult(ise1, ServiceRADIUS, true, 1.5, nil)
	if ise1.RadiusHealth().Up {
		t.Fatal("expected ise-1 RADIUS to wait for rise_threshold=2 before marking UP")
	}
	reg.applyProbeResult(ise1, ServiceRADIUS, true, 1.2, nil)
	if !ise1.RadiusHealth().Up {
		t.Fatal("expected ise-1 RADIUS to become UP after 2 consecutive passes")
	}
}

func TestFailOpenWhenAllDown(t *testing.T) {
	reg := NewRegistry(testConfig())
	for _, b := range reg.Backends() {
		reg.applyProbeResult(b, ServiceRADIUS, false, 0, fmt.Errorf("bad secret"))
		reg.applyProbeResult(b, ServiceRADIUS, false, 0, fmt.Errorf("bad secret"))
	}
	b, _, failOpen := reg.Select(ServiceRADIUS, "mac:11:22:33:44:55:66", "calling-station-id", "10.50.0.5", "u")
	if b == nil || !failOpen {
		t.Fatalf("expected fail-open selection when all nodes are down, got backend=%v failOpen=%v", b, failOpen)
	}
}
