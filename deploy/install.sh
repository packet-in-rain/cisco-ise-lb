#!/usr/bin/env bash
set -euo pipefail

# ==============================================================================
# ISE-LB — Interactive & Unattended Installer for Ubuntu Server 24.04 / Debian 12
# Interactive mode:  sudo ./install.sh
# Unattended mode:   sudo ./install.sh --env-file /path/to/answers.env --non-interactive
# ==============================================================================

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
NON_INTERACTIVE=0
ENV_FILE=""

while [[ $# -gt 0 ]]; do
    case "$1" in
        --non-interactive) NON_INTERACTIVE=1; shift ;;
        --env-file) ENV_FILE="$2"; shift 2 ;;
        *) echo "Unknown argument: $1" >&2; exit 1 ;;
    esac
done

if [[ "${EUID}" -ne 0 ]]; then
    echo "ERROR: please run this installer as root (sudo ./install.sh)" >&2
    exit 1
fi

if [[ -n "${ENV_FILE}" ]]; then
    # shellcheck disable=SC1090
    source "${ENV_FILE}"
fi

BIN_SRC=""
for candidate in "${SCRIPT_DIR}/iselb" "${SCRIPT_DIR}/../dist/iselb-linux-amd64"; do
    if [[ -f "${candidate}" ]]; then
        BIN_SRC="${candidate}"
        break
    fi
done
if [[ -z "${BIN_SRC}" ]]; then
    echo "ERROR: iselb binary not found alongside install.sh" >&2
    exit 1
fi

TMPL_DIR="${SCRIPT_DIR}/templates"
if [[ ! -d "${TMPL_DIR}" ]]; then
    echo "ERROR: templates directory not found at ${TMPL_DIR}" >&2
    exit 1
fi

detect_iface() {
    ip route show default 2>/dev/null | awk '/default/ {print $5; exit}' || echo "eth0"
}

detect_ip_cidr() {
    local iface="$1"
    ip -4 -o addr show dev "${iface}" scope global 2>/dev/null | awk '{print $4; exit}' || echo ""
}

prompt() {
    local var_name="$1"
    local question="$2"
    local default_val="$3"
    local current_val="${!var_name:-}"

    if [[ -n "${current_val}" ]]; then
        return
    fi
    if [[ "${NON_INTERACTIVE}" -eq 1 ]]; then
        if [[ -n "${default_val}" ]]; then
            printf -v "${var_name}" '%s' "${default_val}"
            return
        fi
        echo "ERROR: required variable ${var_name} is unset in --non-interactive mode" >&2
        exit 1
    fi
    local input=""
    read -r -p "${question} [${default_val}]: " input
    if [[ -z "${input}" ]]; then
        input="${default_val}"
    fi
    printf -v "${var_name}" '%s' "${input}"
}

prompt_secret() {
    local var_name="$1"
    local question="$2"
    local default_val="$3"
    local current_val="${!var_name:-}"

    if [[ -n "${current_val}" ]]; then
        return
    fi
    if [[ "${NON_INTERACTIVE}" -eq 1 ]]; then
        printf -v "${var_name}" '%s' "${default_val}"
        return
    fi
    local input=""
    read -r -p "${question} [${default_val}]: " input
    if [[ -z "${input}" ]]; then
        input="${default_val}"
    fi
    printf -v "${var_name}" '%s' "${input}"
}

echo "================================================================"
echo "  ISE-LB — Cisco ISE HA AAA Load Balancer Installer"
echo "================================================================"

DEFAULT_IFACE="$(detect_iface)"
DEFAULT_IP_CIDR="$(detect_ip_cidr "${DEFAULT_IFACE}")"
DEFAULT_IP="${DEFAULT_IP_CIDR%%/*}"
DEFAULT_PREFIX="${DEFAULT_IP_CIDR##*/}"
[[ "${DEFAULT_PREFIX}" == "${DEFAULT_IP_CIDR}" || -z "${DEFAULT_PREFIX}" ]] && DEFAULT_PREFIX="24"

prompt ROLE "Node role (1 = LB-1 MASTER, 2 = LB-2 BACKUP)" "1"
if [[ "${ROLE}" == "1" || "${ROLE^^}" == "MASTER" ]]; then
    NODE_ID="${NODE_ID:-lb-1}"
    VRRP_STATE="MASTER"
    VRRP_PRIORITY="110"
else
    NODE_ID="${NODE_ID:-lb-2}"
    VRRP_STATE="BACKUP"
    VRRP_PRIORITY="100"
fi

prompt IFACE "Network interface in the Cisco ISE VLAN" "${DEFAULT_IFACE}"
prompt LOCAL_IP "Local IPv4 address of THIS load balancer (${NODE_ID})" "${DEFAULT_IP:-10.20.99.21}"
prompt PREFIX "Subnet prefix length (e.g. 24 for /24)" "${DEFAULT_PREFIX}"
prompt VLAN_CIDR "Dedicated ISE VLAN CIDR (e.g. 10.20.99.0/24)" "${LOCAL_IP%.*}.0/${PREFIX}"
prompt PEER_IP "Local IPv4 address of the PEER load balancer" "$( [[ "${NODE_ID}" == "lb-1" ]] && echo "${LOCAL_IP%.*}.22" || echo "${LOCAL_IP%.*}.21" )"
prompt VIP "Shared Floating VRRP VIP (AAA endpoint & ISE Default Gateway)" "${LOCAL_IP%.*}.20"
prompt VRID "VRRP Virtual Router ID (1..255, identical on LB-1 and LB-2)" "51"
prompt ISE1_IP "Cisco ISE-1 (Primary) IPv4 address" "${LOCAL_IP%.*}.11"
prompt ISE2_IP "Cisco ISE-2 (Secondary) IPv4 address" "${LOCAL_IP%.*}.12"
prompt TRANSPARENT_SOURCE_IP "Enable IP_TRANSPARENT now (yes if ISE gateway is already VIP, no otherwise)?" "yes"
prompt COA_SNAT "SNAT outbound RADIUS CoA (UDP 1700/3799) source IP to VIP? (yes/no)" "yes"
prompt RADIUS_SECRET "RADIUS Shared Secret (must match LB Network Devices in Cisco ISE)" "ChangeMeRadiusSecret2026"

GEN_VRRP_PASS="$(tr -dc 'A-Za-z0-9' </dev/urandom | head -c 8 || echo 'IseLbVrr')"
GEN_PEER_SECRET="$(tr -dc 'A-Za-z0-9' </dev/urandom | head -c 24 || echo 'IseLbPeerSyncSecret2026!')"
prompt_secret VRRP_PASS "VRRP password (up to 8 chars, IDENTICAL on LB-1 and LB-2)" "${GEN_VRRP_PASS}"
VRRP_PASS="${VRRP_PASS:0:8}"
prompt_secret PEER_SECRET "Peer Sync token between LB-1 & LB-2 (IDENTICAL on both nodes)" "${GEN_PEER_SECRET}"
prompt_secret ADMIN_PASS "Web Dashboard admin password (username: admin)" "AdminIseLb2026!"

TRANSPARENT_YAML="true"
if [[ "${TRANSPARENT_SOURCE_IP,,}" == "no" || "${TRANSPARENT_SOURCE_IP,,}" == "n" || "${TRANSPARENT_SOURCE_IP,,}" == "false" ]]; then
    TRANSPARENT_YAML="false"
fi

COA_SNAT_YAML="true"
COA_SNAT_NFT="ip saddr @ise_nodes ip daddr != ${VLAN_CIDR} udp dport { 1700, 3799 } snat to ${VIP}"
if [[ "${COA_SNAT,,}" != "yes" && "${COA_SNAT,,}" != "y" && "${COA_SNAT,,}" != "true" ]]; then
    COA_SNAT_YAML="false"
    COA_SNAT_NFT="# CoA SNAT disabled by config (ISE real IPs pass through unchanged)"
fi

echo ""
echo "[1/6] Installing system packages (keepalived, nftables, iproute2, curl)..."
export DEBIAN_FRONTEND=noninteractive
apt-get update -qq
apt-get install -y -qq keepalived nftables iproute2 curl ca-certificates

echo "[2/6] Installing iselb binary and helper utilities..."
install -d -m 0755 /etc/iselb /etc/iselb/tls /usr/local/lib/iselb
install -m 0755 "${BIN_SRC}" /usr/local/bin/iselb
install -m 0755 "${TMPL_DIR}/setup-routing.sh" /usr/local/lib/iselb/setup-routing.sh
if [[ -f "${TMPL_DIR}/iselb-transparent.sh" ]]; then
    install -m 0755 "${TMPL_DIR}/iselb-transparent.sh" /usr/local/bin/iselb-transparent
fi
if [[ -f "${TMPL_DIR}/iselb-set-vip.sh" ]]; then
    install -m 0755 "${TMPL_DIR}/iselb-set-vip.sh" /usr/local/bin/iselb-set-vip
fi

cat > /etc/iselb/env <<EOF
ISELB_IFACE=${IFACE}
EOF
chmod 0644 /etc/iselb/env

echo "[3/6] Applying Linux kernel networking parameters (/etc/sysctl.d/99-iselb.conf)..."
install -m 0644 "${TMPL_DIR}/99-iselb-sysctl.conf" /etc/sysctl.d/99-iselb.conf
cat >> /etc/sysctl.d/99-iselb.conf <<EOF

# Interface-specific overrides for ${IFACE}
net.ipv4.conf.${IFACE}.send_redirects = 0
net.ipv4.conf.${IFACE}.rp_filter = 0
EOF
sysctl --system >/dev/null

echo "[4/6] Generating /etc/iselb/config.yaml and /etc/iselb/iselb.nft..."
cat > /etc/iselb/config.yaml <<EOF
node:
  id: ${NODE_ID}
  interface: ${IFACE}
  local_ip: ${LOCAL_IP}
  local_subnet: ${VLAN_CIDR}
  vip: ${VIP}
  transparent_source_ip: ${TRANSPARENT_YAML}
  same_subnet_snat_fallback: true

listeners:
  bind_ip: ${VIP}
  radius_enabled: true
  tacacs_enabled: true
  radius_auth_port: 1812
  radius_acct_port: 1813
  tacacs_port: 49
  udp_session_timeout: 15s
  tcp_connect_timeout: 5s
  tcp_idle_timeout: 10m

coa:
  snat_to_vip: ${COA_SNAT_YAML}
  ports: [1700, 3799]

persistence:
  radius_ttl: 60m
  tacacs_ttl: 30m
  max_entries: 200000

health_check:
  enabled: true
  interval: 5s
  timeout: 2s
  fail_threshold: 2
  rise_threshold: 3
  fail_open_on_all_down: true
  radius_username: ise-lb-healthcheck
  radius_password: HealthCheckDummyPass!
  radius_secret: "${RADIUS_SECRET}"

backends:
  - id: ise-1
    name: Cisco ISE Primary (PSN-1)
    ip: ${ISE1_IP}
    radius_auth_port: 1812
    radius_acct_port: 1813
    tacacs_port: 49
    weight: 100

  - id: ise-2
    name: Cisco ISE Secondary (PSN-2)
    ip: ${ISE2_IP}
    radius_auth_port: 1812
    radius_acct_port: 1813
    tacacs_port: 49
    weight: 100

peer:
  enabled: true
  listen_addr: ${LOCAL_IP}:7946
  remote_addr: ${PEER_IP}:7946
  secret: "${PEER_SECRET}"
  sync_interval: 1s

admin:
  listen_addr: 0.0.0.0:8443
  tls_enabled: true
  tls_auto_dir: /etc/iselb/tls
  username: admin
  password: "${ADMIN_PASS}"
  metrics_without_auth: true
EOF
chmod 0600 /etc/iselb/config.yaml

/usr/local/bin/iselb validate --config /etc/iselb/config.yaml

sed \
    -e "s|__ISE1_IP__|${ISE1_IP}|g" \
    -e "s|__ISE2_IP__|${ISE2_IP}|g" \
    -e "s|__COA_SNAT_RULE__|${COA_SNAT_NFT}|g" \
    "${TMPL_DIR}/iselb.nft.tmpl" > /etc/iselb/iselb.nft
chmod 0644 /etc/iselb/iselb.nft

echo "[5/6] Configuring Keepalived (Unicast VRRP) and systemd unit..."
sed \
    -e "s|__NODE_ID__|${NODE_ID}|g" \
    -e "s|__VRRP_STATE__|${VRRP_STATE}|g" \
    -e "s|__IFACE__|${IFACE}|g" \
    -e "s|__VRID__|${VRID}|g" \
    -e "s|__PRIORITY__|${VRRP_PRIORITY}|g" \
    -e "s|__LOCAL_IP__|${LOCAL_IP}|g" \
    -e "s|__PEER_IP__|${PEER_IP}|g" \
    -e "s|__VRRP_PASS__|${VRRP_PASS}|g" \
    -e "s|__VIP__|${VIP}|g" \
    -e "s|__PREFIX__|${PREFIX}|g" \
    "${TMPL_DIR}/keepalived.conf.tmpl" > /etc/keepalived/keepalived.conf
chmod 0600 /etc/keepalived/keepalived.conf

install -m 0644 "${TMPL_DIR}/iselb.service" /etc/systemd/system/iselb.service
systemctl daemon-reload

echo "[6/6] Starting nftables, iselb, and keepalived..."
systemctl enable --now nftables
systemctl enable --now iselb
systemctl restart iselb
systemctl enable --now keepalived
systemctl restart keepalived

sleep 2
echo ""
echo "================================================================"
echo "  INSTALLATION COMPLETE (${NODE_ID} / ${VRRP_STATE})"
echo "================================================================"
echo "  Web Dashboard (Local):  https://${LOCAL_IP}:8443"
echo "  Web Dashboard (VIP):    https://${VIP}:8443"
echo "  Admin Credentials:      admin / ${ADMIN_PASS}"
echo "  Prometheus Metrics:     https://${LOCAL_IP}:8443/metrics"
echo ""
echo "  IMPORTANT: use the exact same secrets on the peer LB node:"
echo "    VRRP Password:        ${VRRP_PASS}"
echo "    Peer Sync Secret:     ${PEER_SECRET}"
echo "    RADIUS Probe Secret:  ${RADIUS_SECRET}"
echo "================================================================"
/usr/local/bin/iselb status --url "https://127.0.0.1:8443" --user admin --pass "${ADMIN_PASS}" || true
