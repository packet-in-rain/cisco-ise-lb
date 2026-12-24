package sysapply

import (
	"strings"
	"testing"

	"iselb/internal/config"
)

func TestRenderNFTablesAndKeepalivedRewrite(t *testing.T) {
	cfg, err := config.Parse([]byte(`
node:
  id: lb-1
  local_ip: 10.20.99.21
  local_subnet: 10.20.99.0/24
  vip: 10.20.99.10
health_check:
  radius_secret: Secret123
backends:
  - id: ise-1
    ip: 10.20.99.11
  - id: ise-2
    ip: 10.20.99.12
`))
	if err != nil {
		t.Fatal(err)
	}
	nft := RenderNFTables(cfg)
	for _, want := range []string{
		"10.20.99.11, 10.20.99.12",
		"ip daddr != 10.20.99.0/24 udp dport { 1700, 3799 } snat to 10.20.99.10",
		"socket transparent 1 socket wildcard 0 meta mark set 0x64 accept",
	} {
		if !strings.Contains(nft, want) {
			t.Fatalf("rendered nft missing %q:\n%s", want, nft)
		}
	}

	kaIn := "    virtual_ipaddress {\n        10.20.99.20/24 dev ens33\n    }\n"
	kaOut, changed := RewriteKeepalivedVIP(kaIn, "10.20.99.20", "10.20.99.10", "10.20.99.0/24")
	if !changed || !strings.Contains(kaOut, "10.20.99.10/24 dev ens33") {
		t.Fatalf("unexpected keepalived rewrite (changed=%v):\n%s", changed, kaOut)
	}
}
