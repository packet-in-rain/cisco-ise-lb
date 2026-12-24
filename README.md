# ISE-LB — Custom HA AAA Load Balancer for Cisco ISE

A purpose-built **Active/Standby High-Availability Load Balancer** engineered specifically for **Cisco Identity Services Engine (ISE)** clusters — handling **RADIUS (`UDP 1812/1813`)**, **TACACS+ (`TCP 49`)**, and transparent **RADIUS CoA (`UDP 1700/3799`)** on **Ubuntu Server 24.04 LTS** without commercial ADC appliances.

---

## Architecture (Dedicated ISE Cluster VLAN)

```mermaid
flowchart TB
    NAD["Cisco Switches / WLCs / VPNs<br/>(Management & Access VLANs)"]
    GW["Core Router / Firewall SVI<br/>10.20.99.1/24"]

    subgraph VLAN["Dedicated ISE Cluster VLAN (10.20.99.0/24)"]
        VIP["Floating VRRP VIP<br/>10.20.99.20<br/>(AAA Endpoint + ISE Default Gateway)"]
        LB1["LB-1 (Ubuntu 24.04, MASTER)<br/>10.20.99.21<br/>iselb + Keepalived + nftables"]
        LB2["LB-2 (Ubuntu 24.04, BACKUP)<br/>10.20.99.22<br/>iselb + Keepalived + nftables"]
        ISE1["Cisco ISE-1 (Primary PAN/MnT/PSN)<br/>10.20.99.11<br/>GW = 10.20.99.20"]
        ISE2["Cisco ISE-2 (Secondary PAN/MnT/PSN)<br/>10.20.99.12<br/>GW = 10.20.99.20"]
    end

    NAD -->|"RADIUS 1812/1813, TACACS+ 49 -> VIP"| GW
    GW --> VIP
    VIP --- LB1
    VIP -.->|"Unicast VRRP Failover (~2-3s)"| LB2
    LB1 <-->|"Peer Sync (Sessions + Maintenance + Config)"| LB2
    LB1 -->|"IP_TRANSPARENT (Real NAD Source IP)"| ISE1
    LB1 -->|"IP_TRANSPARENT (Real NAD Source IP)"| ISE2
    ISE1 <-->|"Direct L2 ISE Cluster Replication"| ISE2
```

### Key Features

1. **True NAD Source IP Preservation (`IP_TRANSPARENT`, No Inbound SNAT)** — uses Linux `IP_TRANSPARENT` sockets + `nftables` (`socket transparent 1 socket wildcard 0`) + policy routing (`fwmark 0x64 -> table 100`) so Cisco ISE sees the real IP address of every switch, WLC, and firewall. Includes automatic **`same_subnet_snat_fallback`** so any client located inside the local ISE VLAN is safely proxied from the LB's local IP instead of being bypassed over L2.
2. **ISE-Aware Sticky Persistence (`Calling-Station-Id` + Rendezvous Hashing)**:
   - **RADIUS (`UDP 1812` + `1813`)**: parses RFC 2865 packets, extracts and canonicalizes Attribute 31 (`Calling-Station-Id` — normalizing Cisco dash `00-50-56-...`, dot `0050.56...`, and colon `00:50:56:...` MAC formats into one canonical key). Guarantees multi-round `802.1X EAP` handshakes and `Accounting` land on the exact same ISE PSN while evenly splitting wireless/VPN endpoints behind a single WLC across all PSNs.
   - **TACACS+ (`TCP 49`)**: sticky per NAD Source IP with configurable sliding TTL, and dynamically toggleable ON/OFF if Device Admin licensing is not used.
   - **HA Peer Sync (`LB-1 <-> LB-2`)**: authenticated HTTP/JSON replication syncing sticky tables, Maintenance flags, and interactive cluster configuration changes across both load balancers, backed by deterministic Rendezvous Hashing (HRW) on cold failover.
3. **Transparent Outbound RADIUS CoA (`UDP 1700 / 3799`)**: outbound CoA packets initiated by Cisco ISE traverse the active LB gateway and have their source IP rewritten via `nftables` SNAT to the Floating VIP (`coa.snat_to_vip: true`), allowing switches and WLCs to configure a single VIP for both AAA and `dynamic-author`.
4. **BLAST-RADIUS (`CVE-2024-3596`) Compliant Active Health Probes**:
   - Sends authentic RFC 2865 `Access-Request` probes signed with mandatory **RFC 3579 `Message-Authenticator` (Attribute 80 HMAC-MD5)** for full compatibility with Cisco ISE 3.2/3.3/3.4+. Accepts both signed `Access-Accept` and `Access-Reject` as healthy (zero Active Directory load).
   - Independent `RADIUS` and `TACACS+` health state machines with configurable `fail_threshold` / `rise_threshold` anti-flap protection during 10–15 minute ISE reloads, plus one-click **`Maintenance`** drain mode.
5. **Embedded Multi-Tab NOC Web Console + CLI + Prometheus `/metrics`**:
   - Single static Go binary (`CGO_ENABLED=0`) with embedded HTTPS Web UI (auto-generated ECDSA P-256 TLS cert with automatic SAN regeneration on VIP changes, zero external CDNs).
   - Live Cluster Topology map, real-time `pkt/s` SVG sparkline, one-click cluster switches (`RADIUS`, `TACACS+`, `Transparent IP`, `CoA SNAT`), interactive **Configuration** editor (live Floating VIP migration, ISE node CRUD, timers, secrets) synced to both LBs with zero-flap in-process reload, MAC session explorer, filterable Event Log, and a dynamic Cisco IOS-XE switch CLI generator.

---

## Repository Structure

- `cmd/iselb/` — main daemon & CLI (`run`, `validate`, `status`, `sessions`, `maintenance`, `sim`, `selftest`).
- `cmd/packbundle/` — cross-platform `.tar.gz` packager enforcing POSIX `0755` permissions and Unix `LF` line endings.
- `internal/radius/` — RFC 2865 / RFC 3579 RADIUS packet parser, `Message-Authenticator` signer/verifier, and Cisco MAC normalizer.
- `internal/netutil/` — Linux `IP_TRANSPARENT` / `IP_FREEBIND` socket layer, VRRP VIP watcher, and same-subnet fallback logic.
- `internal/balancer/` — ISE backend registry, Rendezvous Hash + sliding-TTL sticky table, and independent active health probes.
- `internal/proxy/` — pooled UDP RADIUS (`1812`/`1813`) and bidirectional TCP TACACS+ (`49`) proxies.
- `internal/cluster/` — authenticated `LB-1 <-> LB-2` session, Maintenance, and config replication.
- `internal/sysapply/` — atomic Linux `/etc/iselb/iselb.nft` and `/etc/keepalived/keepalived.conf` updater.
- `internal/web/` — embedded HTTPS NOC dashboard (`//go:embed static/*`), REST API, and Prometheus `/metrics`.
- `internal/sim/` — built-in 2-node Cisco ISE simulator and 7-stage end-to-end cluster self-test.
- `deploy/` — Ubuntu 24.04 LTS interactive/unattended installer (`install.sh`), `sysctl`/`nftables`/`keepalived`/`systemd` templates, transition utilities (`iselb-transparent`, `iselb-set-vip`), and Ansible playbook.
- `docs/DEPLOYMENT_GUIDE.md` — full step-by-step production deployment guide for Ubuntu 24.04 LTS, Cisco ISE, and Cisco IOS-XE / Catalyst 9800 WLC.

---

## Quick Local Verification (Windows / Linux Workstation)

### 1. Build Binaries, Run All Tests & Package Ubuntu Bundle
```powershell
.\scripts\build-release.ps1
```
This runs `go test -v ./...`, cross-compiles the static Linux binary `dist/iselb-linux-amd64`, builds `dist/iselb.exe`, and creates `dist/iselb-ubuntu-bundle.tar.gz`.

### 2. Run the 7-Stage End-to-End Cluster Self-Test
Spins up 2 mock Cisco ISE PSNs + 2 `iselb` HA nodes on localhost and verifies RFC 3579 health probes, 20-client MAC balancing & Auth+Acct correlation, TACACS+, Peer Sync, independent failover, Maintenance drain, and HTTPS API/metrics:
```powershell
.\dist\iselb.exe selftest
```

### 3. Launch Interactive Lab Web Dashboard Locally
Terminal 1 (2-node Cisco ISE simulator):
```powershell
.\dist\iselb.exe sim --secret TestSecret123
```
Terminal 2 (ISE-LB in lab mode):
```powershell
.\dist\iselb.exe run --config configs\config.lab.yaml
```
Open **`https://127.0.0.1:8443`** (`admin` / `labpassword`), or query from CLI:
```powershell
.\dist\iselb.exe status --pass labpassword
```

---

## Production Deployment

See **[docs/DEPLOYMENT_GUIDE.md](docs/DEPLOYMENT_GUIDE.md)** for the complete production runbook covering VLAN IP planning, installing `iselb-ubuntu-bundle.tar.gz` on `LB-1` and `LB-2`, configuring Cisco ISE cluster HA + `ip default-gateway` + health-check Network Devices, and Cisco IOS-XE / C9800 switch templates.
