# ISE-LB & Cisco ISE Cluster — Production Deployment Guide

This runbook walks through deploying a High-Availability pair of **ISE-LB** nodes on **Ubuntu Server 24.04 LTS** in front of a 2-node **Cisco ISE** cluster.

---

## Step 1. Dedicated VLAN & IP Addressing Plan

Place the two Load Balancers and two Cisco ISE nodes in a dedicated server VLAN (for example, `10.20.99.0/24` or a dedicated `/28`–`/29`). Keep network access devices (switches, WLCs, VPN gateways) in their separate Management / Network VLANs so Cisco ISE routes AAA replies cleanly back through the Load Balancer VIP.

> [!NOTE]
> If an AAA client inside the same local subnet (`local_subnet`) ever queries the Floating VIP, `iselb` automatically engages **`same_subnet_snat_fallback: true`** and proxies that flow from `node.local_ip` (`LB-1` / `LB-2`) so Cisco ISE replies to the LB over L2 instead of bypassing it. Such same-subnet devices must share the LB's RADIUS/TACACS secret in ISE; keep production switches in separate VLANs for full real-IP visibility and CoA.

Example IP addressing plan (`10.20.99.0/24`):

| Device | Role | IP Address | Default Gateway |
| :--- | :--- | :--- | :--- |
| Core Switch / Firewall | VLAN SVI Gateway | `10.20.99.1/24` | — |
| **LB-1** (`ise-lb1`, Ubuntu 24.04) | Active Load Balancer (`MASTER`) | `10.20.99.21/24` | `10.20.99.1` |
| **LB-2** (`ise-lb2`, Ubuntu 24.04) | Standby Load Balancer (`BACKUP`) | `10.20.99.22/24` | `10.20.99.1` |
| **VRRP Floating VIP** | AAA Endpoint + ISE Default Gateway | **`10.20.99.20/24`** | — |
| **Cisco ISE-1** | Primary PAN / MnT + PSN | `10.20.99.11/24` | **`10.20.99.20`** |
| **Cisco ISE-2** | Secondary PAN / MnT + PSN | `10.20.99.12/24` | **`10.20.99.20`** |

> [!IMPORTANT]
> **Firewall & NAT Rules:**
> * **Disable NAT (`NAT: Disabled`)** on firewall policies between your switch Management VLAN (`MNG`) and `10.20.99.0/24` so Cisco ISE receives the true switch Management IPs rather than an intermediate firewall interface IP.
> * Permit from Switches/WLCs to VIP (`10.20.99.20`): `UDP 1812`, `UDP 1813`, `TCP 49` (if TACACS+ is enabled).
> * Permit from VIP (`10.20.99.20`) to Switches/WLCs: `UDP 1700`, `UDP 3799` (RADIUS CoA).
> * Permit ISE nodes (`10.20.99.11`, `10.20.99.12`) to reach DNS, NTP, Active Directory, Cisco Smart Licensing (HTTPS 443), and Admin GUI access.
> * Permit Admin workstations to LB nodes (`10.20.99.20`–`.22`): `TCP 8443` (HTTPS NOC Dashboard) and `TCP 22` (SSH).

---

## Step 2. Deploy LB-1 and LB-2 (Ubuntu Server 24.04 LTS)

Recommended VM sizing per Load Balancer:
* **2 vCPU**, **2–4 GB RAM**, **20 GB Disk**, **1 vNIC** in the ISE Cluster VLAN.
* Minimal **Ubuntu Server 24.04 LTS** with static IPs (`10.20.99.21` on `LB-1`, `10.20.99.22` on `LB-2`, default gateway `10.20.99.1`).

### Option A: Interactive Installer (Recommended for First Setup)

1. Copy the release bundle `dist/iselb-ubuntu-bundle.tar.gz` to both VMs:
   ```powershell
   scp .\dist\iselb-ubuntu-bundle.tar.gz root@10.20.99.21:/tmp/
   scp .\dist\iselb-ubuntu-bundle.tar.gz root@10.20.99.22:/tmp/
   ```
2. SSH into **`LB-1` (`10.20.99.21`)** and run the installer:
   ```bash
   cd /tmp
   tar -xzf iselb-ubuntu-bundle.tar.gz
   cd iselb-bundle
   sudo ./install.sh
   ```
   Select role **`1 = LB-1 MASTER`** and enter your network IPs and secrets. **Save the printed `VRRP Password`, `Peer Sync Secret`, and `RADIUS Probe Secret`.**
3. SSH into **`LB-2` (`10.20.99.22`)**, extract the bundle, and run `sudo ./install.sh`:
   * Select role **`2 = LB-2 BACKUP`**.
   * Enter the **exact same** `VRRP Password`, `Peer Sync Secret`, `RADIUS Probe Secret`, and `VIP`.
4. Verify VRRP and Peer Sync:
   ```bash
   # On LB-1, verify the Floating VIP is attached to your interface:
   ip -4 addr show

   # Check cluster status and Peer Sync from CLI:
   iselb status --pass '<ADMIN_PASSWORD>'
   ```
   Open **`https://10.20.99.20:8443`** in your browser to access the NOC Web Dashboard.

### Option B: Automated Ansible Deployment
Copy `deploy/ansible/inventory.ini.example` to `deploy/ansible/inventory.ini`, adjust `deploy/ansible/group_vars/all.yml`, and run:
```bash
ansible-playbook -i deploy/ansible/inventory.ini deploy/ansible/site.yml
```

### Staged Migration Helpers (CLI & Web UI)
You can also manage transitions live from the **Configuration** tab in the Web UI (synced automatically to both LBs) or via installed CLI helpers on both nodes:
* **Switch between Standard Proxy and `IP_TRANSPARENT`** (enable `on` once Cisco ISE Default Gateway points to the LB VIP):
  ```bash
  sudo iselb-transparent on
  ```
* **Migrate Floating VIP** (atomically updates `config.yaml`, `iselb.nft`, `keepalived.conf`, and reloads):
  ```bash
  sudo iselb-set-vip 10.20.99.10
  ```

---

## Step 3. Configure the 2-Node Cisco ISE Cluster

### 3.1. Set Default Gateway to the LB Floating VIP
From the **vSphere / hypervisor console** of both `ISE-1` (`10.20.99.11`) and `ISE-2` (`10.20.99.12`):
```text
ise-1/admin# configure terminal
ise-1/admin(config)# ip default-gateway 10.20.99.20
ise-1/admin(config)# exit
ise-1/admin# write memory
```
*(If a stale route to `10.20.99.1` remains in `show ip route`, run `no ip default-gateway 10.20.99.1` before setting `ip default-gateway 10.20.99.20`.)*

Verify routing and outbound connectivity (AD, DNS, Internet/Smart Licensing):
```text
ise-1/admin# show ip route
ise-1/admin# ping 10.20.99.20
ise-1/admin# ping 10.20.99.1
ise-1/admin# ping 8.8.8.8
```
Once both ISE nodes use the LB VIP as their default gateway, enable **`Transparent Source IP`** via the Web UI (`Overview → Quick Cluster Switches`) or `sudo iselb-transparent on`.

### 3.2. Form the 2-Node Cisco ISE Cluster
Because `ISE-1` and `ISE-2` share the same L2 VLAN, ISE database replication runs directly between `.11` and `.12` without traversing the load balancer:
1. Ensure identical NTP, DNS (forward A + reverse PTR records), and valid FQDN certificates on both nodes.
2. On **`ISE-1`**, open **Administration → System → Deployment**, select `ISE-1`, click **Make Primary**, and enable **Policy Service** (`Enable Session Services`, plus `Enable Device Admin Service` only if you hold a Device Admin license for TACACS+).
3. Click **Register** on `ISE-1` to join **`ISE-2`** as Secondary PAN / MnT + PSN. Wait for `Sync Completed`.

### 3.3. Register LB-1 and LB-2 as Network Devices for Active Health Probes
1. On Primary PAN (`ISE-1`), go to **Administration → Network Resources → Network Devices → Add**.
2. Name: `ISE-LoadBalancers`.
3. Add both Load Balancer real IPs (`10.20.99.21/32` and `10.20.99.22/32`, or an IP Range `10.20.99.21` – `10.20.99.22`).
4. Check **RADIUS Authentication Settings** and enter the exact **RADIUS Probe Shared Secret** configured in `iselb` (our probe automatically includes RFC 3579 `Message-Authenticator` for BLAST-RADIUS compliance). Click **Submit**.
5. *(Recommended)* Create a top Policy Set **`LB-HealthCheck`** matching `Network Access:UserName EQUALS ise-lb-healthcheck` and `DEVICE:Device IP Address IN (10.20.99.21, 10.20.99.22)` using `Internal Users` so ISE answers in ~1–10 ms without querying Active Directory.
6. *(Optional)* If you do not use TACACS+ (`Device Admin`), turn off the **`TACACS+ (TCP 49)`** toggle right in the ISE-LB Web Dashboard — port `49` listeners and probes stop immediately across both LBs with zero error alarms.

---

## Step 4. Configure Cisco Switches (IOS-XE) & Catalyst 9800 WLC

With `IP_TRANSPARENT` and `CoA SNAT -> VIP` enabled, every switch and WLC only needs to point to the **single Floating VIP (`10.20.99.20`)**. You can also copy a live pre-filled snippet directly from the **Logs & Cisco CLI** tab in the Web Dashboard.

### Cisco Catalyst IOS-XE Example
```cisco
! === RADIUS (802.1X / MAB) ===
radius server ISE-LB-VIP
 address ipv4 10.20.99.20 auth-port 1812 acct-port 1813
 timeout 3
 retransmit 3
 key <SWITCH_RADIUS_SHARED_SECRET>

aaa group server radius ISE-RADIUS-GRP
 server name ISE-LB-VIP
 deadtime 5

ip radius source-interface Vlan<MNG_VLAN_ID>

! === RADIUS CoA (Single VIP via CoA SNAT) ===
aaa server radius dynamic-author
 client 10.20.99.20 server-key <SWITCH_RADIUS_SHARED_SECRET>
 port 1700
 auth-type any

! === TACACS+ (Device Admin — omit if TACACS+ is disabled) ===
tacacs server ISE-TACACS-VIP
 address ipv4 10.20.99.20
 single-connection
 key <SWITCH_TACACS_SHARED_SECRET>

aaa group server tacacs+ ISE-TACACS-GRP
 server name ISE-TACACS-VIP

ip tacacs source-interface Vlan<MNG_VLAN_ID>
```

> [!TIP]
> Register every switch and WLC in Cisco ISE (*Administration → Network Resources → Network Devices*) using its **real Management IP** (`Vlan<MNG_VLAN_ID>`).

### Cisco Catalyst 9800 WLC
* Navigate to **Configuration → Security → AAA → Servers / Groups → RADIUS → Servers → Add**:
  * Address: `10.20.99.20`, Auth Port `1812`, Acct Port `1813`, enable **Support for CoA** (`1700`).
* ISE-LB parses `Calling-Station-Id` (client MAC) inside every wireless RADIUS packet to split WLC clients 50/50 across `ISE-1` and `ISE-2` while preserving full `802.1X` + `Accounting` stickiness.

---

## Step 5. Failover Testing & Zero-Downtime ISE Patching

### Test Active Load Balancer Failover (`LB-1 -> LB-2`)
1. On `LB-1`, stop `iselb` (`sudo systemctl stop iselb`) or reboot `LB-1`.
2. Within ~2–3 seconds, `Keepalived` migrates the Floating VIP (`10.20.99.20`) to `LB-2` and sends Gratuitous ARP; `LB-2` serves traffic seamlessly using the peer-synced sticky session table.
3. Start `iselb` back on `LB-1` (`sudo systemctl start iselb`) — VIP returns cleanly to `LB-1`.

### Zero-Downtime Cisco ISE Upgrade / Patch Procedure
1. Open **`https://10.20.99.20:8443`** and click **`Enter Maintenance`** on **`ISE-2`** (automatically replicated to both `LB-1` and `LB-2`).
2. All AAA traffic shifts immediately to `ISE-1`. Patch and reboot `ISE-2` (10–15 minutes).
3. Once `ISE-2` shows green **`UP`** in the dashboard, click **`Resume Traffic`**, then repeat for `ISE-1`.

---

## Useful Linux Diagnostics (`LB-1` / `LB-2`)

```bash
# Service health and live logs
sudo systemctl status iselb keepalived
sudo journalctl -u iselb -f

# CLI cluster summary and MAC session lookup (any Cisco MAC format works)
iselb status --pass '<ADMIN_PASSWORD>'
iselb sessions --search 0050.56 --pass '<ADMIN_PASSWORD>'

# Inspect transparent interception rules and policy routing
sudo nft list table ip iselb
ip rule show
ip route show table 100

# Verify preserved NAD source IPs on the wire
sudo tcpdump -nn -e -i any 'udp port 1812 or udp port 1813 or udp port 1700 or tcp port 49'
```
