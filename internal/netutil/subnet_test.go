package netutil

import (
	"net"
	"testing"
)

func TestShouldUseTransparent(t *testing.T) {
	_, lanNet, err := net.ParseCIDR("10.20.99.2/24")
	if err != nil {
		t.Fatal(err)
	}
	_, loNet, err := net.ParseCIDR("127.0.0.1/8")
	if err != nil {
		t.Fatal(err)
	}
	ifaces := []*net.IPNet{loNet, lanNet}

	iseIP := net.ParseIP("10.20.99.11")
	externalSwitch := net.ParseIP("10.50.0.5")
	sameSubnetSwitch := net.ParseIP("10.20.99.50")

	// Transparent disabled globally -> always false.
	if ShouldUseTransparent(false, true, "10.20.99.0/24", "10.20.99.2", "10.20.99.10", externalSwitch, iseIP) {
		t.Fatal("expected false when transparentEnabled=false")
	}

	// Fallback disabled -> always true even for same-subnet client.
	if !ShouldUseTransparent(true, false, "10.20.99.0/24", "10.20.99.2", "10.20.99.10", sameSubnetSwitch, iseIP) {
		t.Fatal("expected true when sameSubnetFallback=false")
	}

	// Configured CIDR catches same-subnet client, allows external switch.
	if shouldUseTransparentWithAddrs("10.20.99.0/24", "10.20.99.2", "10.20.99.10", sameSubnetSwitch, iseIP, nil) {
		t.Fatal("expected fallback (false) for same-subnet client via configured CIDR")
	}
	if !shouldUseTransparentWithAddrs("10.20.99.0/24", "10.20.99.2", "10.20.99.10", externalSwitch, iseIP, nil) {
		t.Fatal("expected transparent (true) for external switch")
	}

	// Interface auto-detection catches same-subnet client when CIDR is empty.
	if shouldUseTransparentWithAddrs("", "10.20.99.2", "10.20.99.10", sameSubnetSwitch, iseIP, ifaces) {
		t.Fatal("expected fallback (false) for same-subnet client via interface subnet")
	}
	if !shouldUseTransparentWithAddrs("", "10.20.99.2", "10.20.99.10", externalSwitch, iseIP, ifaces) {
		t.Fatal("expected transparent (true) for external switch with interface subnet")
	}

	// Loopback-only net is ignored during auto-detection (doesn't break unrelated checks).
	if !shouldUseTransparentWithAddrs("", "10.20.99.2", "10.20.99.10", net.ParseIP("127.0.0.5"), iseIP, ifaces) {
		t.Fatal("expected loopback interface subnet to be ignored")
	}
}

func TestSelectFallbackLocalIP(t *testing.T) {
	if got := selectFallbackLocalIP(net.ParseIP("10.20.99.2"), net.ParseIP("10.20.99.11")); !got.Equal(net.ParseIP("10.20.99.2")) {
		t.Fatalf("expected 10.20.99.2, got %v", got)
	}
	if got := selectFallbackLocalIP(net.ParseIP("0.0.0.0"), net.ParseIP("10.20.99.11")); got != nil {
		t.Fatalf("expected nil for unspecified IP, got %v", got)
	}
	if got := selectFallbackLocalIP(net.ParseIP("127.0.0.1"), net.ParseIP("10.20.99.11")); got != nil {
		t.Fatalf("expected nil for loopback/non-loopback mismatch, got %v", got)
	}
	if got := selectFallbackLocalIP(net.ParseIP("127.0.0.1"), net.ParseIP("127.0.0.1")); !got.Equal(net.ParseIP("127.0.0.1")) {
		t.Fatalf("expected 127.0.0.1 when both loopback, got %v", got)
	}
}
