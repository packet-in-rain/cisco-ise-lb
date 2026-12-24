package sysapply

import (
	"fmt"
	"net"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"

	"iselb/internal/config"
)

const (
	DefaultNFTPath        = "/etc/iselb/iselb.nft"
	DefaultKeepalivedPath = "/etc/keepalived/keepalived.conf"
)

// RenderNFTables generates a complete, idempotent /etc/iselb/iselb.nft file matching cfg.
func RenderNFTables(cfg *config.Config) string {
	ips := make([]string, 0, len(cfg.Backends))
	seen := make(map[string]bool)
	for _, b := range cfg.Backends {
		ip := strings.TrimSpace(b.IP)
		if ip != "" && !seen[ip] {
			seen[ip] = true
			ips = append(ips, ip)
		}
	}

	coaRule := "# CoA SNAT disabled by configuration"
	if cfg.CoA.IsSNATToVIP() && cfg.Node.VIP != "" && len(cfg.CoA.Ports) > 0 {
		subnet := strings.TrimSpace(cfg.Node.LocalSubnet)
		if subnet == "" {
			if ip4 := net.ParseIP(cfg.Node.VIP).To4(); ip4 != nil {
				subnet = fmt.Sprintf("%d.%d.%d.0/24", ip4[0], ip4[1], ip4[2])
			}
		}
		portStrs := make([]string, 0, len(cfg.CoA.Ports))
		for _, p := range cfg.CoA.Ports {
			portStrs = append(portStrs, strconv.Itoa(p))
		}
		if subnet != "" {
			coaRule = fmt.Sprintf("ip saddr @ise_nodes ip daddr != %s udp dport { %s } snat to %s",
				subnet, strings.Join(portStrs, ", "), cfg.Node.VIP)
		} else {
			coaRule = fmt.Sprintf("ip saddr @ise_nodes udp dport { %s } snat to %s",
				strings.Join(portStrs, ", "), cfg.Node.VIP)
		}
	}

	return fmt.Sprintf(`#!/usr/sbin/nft -f
# Managed by ISE-LB — transparent return-path interception & CoA SNAT
table ip iselb
delete table ip iselb

table ip iselb {
    set ise_nodes {
        type ipv4_addr
        elements = { %s }
    }

    chain divert {
        type filter hook prerouting priority mangle; policy accept;
        ip saddr @ise_nodes meta l4proto { tcp, udp } socket transparent 1 socket wildcard 0 meta mark set 0x64 accept
    }

    chain postrouting {
        type nat hook postrouting priority srcnat; policy accept;
        %s
    }
}
`, strings.Join(ips, ", "), coaRule)
}

// RewriteKeepalivedVIP updates virtual_ipaddress VIP and optional CIDR prefix in keepalived.conf text.
func RewriteKeepalivedVIP(content, oldVIP, newVIP, localSubnet string) (string, bool) {
	if oldVIP == "" || newVIP == "" {
		return content, false
	}
	prefix := ""
	if _, ipNet, err := net.ParseCIDR(strings.TrimSpace(localSubnet)); err == nil {
		ones, _ := ipNet.Mask.Size()
		prefix = strconv.Itoa(ones)
	}

	lines := strings.Split(content, "\n")
	changed := false
	for i, line := range lines {
		if strings.Contains(line, oldVIP+"/") {
			if prefix != "" {
				// Replace oldVIP/<oldPrefix> with newVIP/<newPrefix>
				idx := strings.Index(line, oldVIP+"/")
				after := line[idx+len(oldVIP)+1:]
				endPrefix := 0
				for endPrefix < len(after) && after[endPrefix] >= '0' && after[endPrefix] <= '9' {
					endPrefix++
				}
				newLine := line[:idx] + newVIP + "/" + prefix + after[endPrefix:]
				if newLine != line {
					lines[i] = newLine
					changed = true
				}
			} else {
				newLine := strings.Replace(line, oldVIP+"/", newVIP+"/", 1)
				if newLine != line {
					lines[i] = newLine
					changed = true
				}
			}
		}
	}
	return strings.Join(lines, "\n"), changed
}

// ApplySystemNetworking updates /etc/iselb/iselb.nft (and reloads nftables) and,
// if VIP or prefix changed, updates /etc/keepalived/keepalived.conf and restarts keepalived.
// On non-Linux hosts or local lab runs without /etc/iselb, it returns nil safely.
func ApplySystemNetworking(oldCfg, newCfg *config.Config) error {
	if runtime.GOOS != "linux" {
		return nil
	}
	if _, err := os.Stat(DefaultNFTPath); err == nil {
		nftText := RenderNFTables(newCfg)
		tmpNFT := DefaultNFTPath + ".tmp"
		if err := os.WriteFile(tmpNFT, []byte(nftText), 0o644); err != nil {
			return fmt.Errorf("write temp nftables: %w", err)
		}
		if out, err := exec.Command("nft", "-c", "-f", tmpNFT).CombinedOutput(); err != nil {
			_ = os.Remove(tmpNFT)
			return fmt.Errorf("nftables validation failed: %v (%s)", err, strings.TrimSpace(string(out)))
		}
		if err := os.Rename(tmpNFT, DefaultNFTPath); err != nil {
			_ = os.Remove(tmpNFT)
			return fmt.Errorf("install nftables file: %w", err)
		}
		if out, err := exec.Command("nft", "-f", DefaultNFTPath).CombinedOutput(); err != nil {
			return fmt.Errorf("nftables reload failed: %v (%s)", err, strings.TrimSpace(string(out)))
		}
	}

	if oldCfg.Node.VIP != newCfg.Node.VIP || oldCfg.Node.LocalSubnet != newCfg.Node.LocalSubnet {
		if raw, err := os.ReadFile(DefaultKeepalivedPath); err == nil {
			updated, changed := RewriteKeepalivedVIP(string(raw), oldCfg.Node.VIP, newCfg.Node.VIP, newCfg.Node.LocalSubnet)
			if changed {
				tmpKA := DefaultKeepalivedPath + ".tmp"
				if err := os.WriteFile(tmpKA, []byte(updated), 0o600); err != nil {
					return fmt.Errorf("write temp keepalived.conf: %w", err)
				}
				if err := os.Rename(tmpKA, DefaultKeepalivedPath); err != nil {
					_ = os.Remove(tmpKA)
					return fmt.Errorf("install keepalived.conf: %w", err)
				}
				if out, err := exec.Command("systemctl", "restart", "keepalived").CombinedOutput(); err != nil {
					return fmt.Errorf("restart keepalived failed: %v (%s)", err, strings.TrimSpace(string(out)))
				}
			}
		}
	}
	return nil
}
