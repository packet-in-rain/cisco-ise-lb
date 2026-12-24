#!/usr/bin/env bash
set -euo pipefail

CFG="/etc/iselb/config.yaml"
NFT="/etc/iselb/iselb.nft"
KA="/etc/keepalived/keepalived.conf"

if [[ "${EUID}" -ne 0 ]]; then
    echo "ОШИБКА: запустите от root (sudo iselb-set-vip <НОВЫЙ_VIP>)" >&2
    exit 1
fi

NEW_VIP="${1:-}"
if [[ ! "${NEW_VIP}" =~ ^([0-9]{1,3}\.){3}[0-9]{1,3}$ ]]; then
    echo "Использование: sudo iselb-set-vip <НОВЫЙ_IPv4_VIP> (например: sudo iselb-set-vip 10.20.99.10)" >&2
    exit 1
fi

IFS='.' read -r o1 o2 o3 o4 <<< "${NEW_VIP}"
for oct in "${o1}" "${o2}" "${o3}" "${o4}"; do
    if (( oct < 0 || oct > 255 )); then
        echo "ОШИБКА: некорректный IPv4-адрес ${NEW_VIP}" >&2
        exit 1
    fi
done

OLD_VIP="$(awk '/^[[:space:]]*vip:/ {print $2; exit}' "${CFG}" | tr -d "\"'")"
if [[ -z "${OLD_VIP}" ]]; then
    echo "ОШИБКА: не удалось определить текущий VIP в ${CFG}" >&2
    exit 1
fi

if [[ "${OLD_VIP}" == "${NEW_VIP}" ]]; then
    echo "VIP уже установлен в ${NEW_VIP}, изменений не требуется."
    exit 0
fi

echo "Смена VIP: ${OLD_VIP} -> ${NEW_VIP}"
cp "${CFG}" "${CFG}.bak"
cp "${NFT}" "${NFT}.bak"
cp "${KA}" "${KA}.bak"

OLD_ESC="${OLD_VIP//./\\.}"
sed -i -E "s|^([[:space:]]*vip:[[:space:]]*)${OLD_ESC}|\1${NEW_VIP}|g" "${CFG}"
sed -i -E "s|^([[:space:]]*bind_ip:[[:space:]]*)${OLD_ESC}|\1${NEW_VIP}|g" "${CFG}"
sed -i -E "s|snat to ${OLD_ESC}|snat to ${NEW_VIP}|g" "${NFT}"
sed -i -E "s|${OLD_ESC}/|${NEW_VIP}/|g" "${KA}"

if ! /usr/local/bin/iselb validate --config "${CFG}" || ! nft -c -f "${NFT}"; then
    mv "${CFG}.bak" "${CFG}"
    mv "${NFT}.bak" "${NFT}"
    mv "${KA}.bak" "${KA}"
    echo "ОШИБКА: проверка конфига или nftables не прошла, все изменения откачены!" >&2
    exit 1
fi

rm -f "${CFG}.bak" "${NFT}.bak" "${KA}.bak"
nft -f "${NFT}"
systemctl restart iselb
systemctl restart keepalived

echo "OK: VIP успешно изменён с ${OLD_VIP} на ${NEW_VIP} (config.yaml, iselb.nft, keepalived.conf)."
echo "Не забудьте выполнить ту же команду на втором балансировщике!"
