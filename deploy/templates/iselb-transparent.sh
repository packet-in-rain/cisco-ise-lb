#!/usr/bin/env bash
set -euo pipefail

CFG="/etc/iselb/config.yaml"
if [[ "${EUID}" -ne 0 ]]; then
    echo "ERROR: please run as root (sudo iselb-transparent <on|off|status>)" >&2
    exit 1
fi

ACTION="${1:-status}"
case "${ACTION}" in
    status)
        grep -E '^[[:space:]]*(vip|transparent_source_ip|same_subnet_snat_fallback):' "${CFG}"
        exit 0
        ;;
    on|true)
        TARGET="true"
        ;;
    off|false)
        TARGET="false"
        ;;
    *)
        echo "Usage: sudo iselb-transparent <on|off|status>" >&2
        exit 1
        ;;
esac

cp "${CFG}" "${CFG}.bak"
sed -i -E "s#^([[:space:]]*transparent_source_ip:[[:space:]]*)(true|false).*#\1${TARGET}#" "${CFG}"

if ! /usr/local/bin/iselb validate --config "${CFG}"; then
    mv "${CFG}.bak" "${CFG}"
    echo "ERROR: configuration validation failed, rolled back changes" >&2
    exit 1
fi
rm -f "${CFG}.bak"

systemctl restart iselb
echo "OK: transparent_source_ip=${TARGET} applied and iselb restarted."
if [[ "${TARGET}" == "true" ]]; then
    echo "Make sure all Cisco ISE nodes have Default Gateway set to the LB Floating VIP!"
fi
