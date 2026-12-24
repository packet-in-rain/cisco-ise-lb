#!/usr/bin/env bash
set -euo pipefail

# Idempotent policy-routing & nftables loader invoked by iselb.service ExecStartPre.
IFACE="${ISELB_IFACE:-}"
if [[ -z "${IFACE}" && -f /etc/iselb/env ]]; then
    # shellcheck disable=SC1091
    source /etc/iselb/env
fi

if [[ -n "${IFACE:-}" ]]; then
    sysctl -w "net.ipv4.conf.${IFACE}.send_redirects=0" >/dev/null 2>&1 || true
    sysctl -w "net.ipv4.conf.${IFACE}.rp_filter=0" >/dev/null 2>&1 || true
fi

# Policy routing table 100 delivers packets marked 0x64 by nftables `socket transparent 1`
# straight into local IP_TRANSPARENT sockets bound to real switch/NAD IPs.
if ! ip rule show | grep -Eq 'fwmark 0x64.*lookup 100'; then
    ip rule add fwmark 0x64 lookup 100
fi
ip route replace local 0.0.0.0/0 dev lo table 100

if [[ -f /etc/iselb/iselb.nft ]]; then
    nft -f /etc/iselb/iselb.nft
fi
# Ensure asymmetric non-AAA TCP return traffic from ISE GUI/SSH is never dropped by conntrack
sysctl -w net.netfilter.nf_conntrack_tcp_be_liberal=1 >/dev/null 2>&1 || true
