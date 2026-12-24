# ISE-LB — Кастомный HA-балансировщик нагрузки для кластера Cisco ISE

Собственная production-сборка балансировщика нагрузки **Active/Standby HA** специально для 2-нодового кластера **Cisco ISE** (`RADIUS UDP 1812/1813` + `TACACS+ TCP 49` + прозрачный `RADIUS CoA UDP 1700/3799`), разворачиваемая на двух виртуальных машинах **Ubuntu Server 24.04 LTS** в одном выделенном VLAN с серверами Cisco ISE.

---

## Архитектура (выделенный VLAN кластера ISE)

```mermaid
flowchart TB
    NAD["Свитчи IOS-XE / WLC / VPN<br/>(другие VLAN сети)"]
    GW["Core Router / L3 SVI<br/>10.20.99.1/24"]

    subgraph VLAN["Выделенный VLAN кластера ISE (10.20.99.0/24)"]
        VIP["Плавающий VRRP VIP<br/>10.20.99.10<br/>(AAA Endpoint + Default GW для ISE)"]
        LB1["LB-1 (Ubuntu 24.04, MASTER)<br/>10.20.99.2<br/>iselb + Keepalived + nftables"]
        LB2["LB-2 (Ubuntu 24.04, BACKUP)<br/>10.20.99.3<br/>iselb + Keepalived + nftables"]
        ISE1["Cisco ISE-1 (Primary PAN/MnT/PSN)<br/>10.20.99.11<br/>GW = 10.20.99.10"]
        ISE2["Cisco ISE-2 (Secondary PAN/MnT/PSN)<br/>10.20.99.12<br/>GW = 10.20.99.10"]
    end

    NAD -->|"RADIUS 1812/1813, TACACS+ 49 -> VIP"| GW
    GW --> VIP
    VIP --- LB1
    VIP -.->|"Failover ~1 сек (Unicast VRRP)"| LB2
    LB1 <-->|"Peer Sync (Sticky + Maintenance)"| LB2
    LB1 -->|"IP_TRANSPARENT (реальный IP свитча)"| ISE1
    LB1 -->|"IP_TRANSPARENT (реальный IP свитча)"| ISE2
    ISE1 <-->|"Прямая L2-репликация кластера ISE"| ISE2
```

### Ключевые особенности билда

1. **100% сохранение реальных IP-адресов свитчей и WLC (без входящего SNAT)** — на Linux используется `IP_TRANSPARENT` + `nftables` (`socket transparent 1 socket wildcard 0`) + Policy Routing (`fwmark 0x64 -> table 100`). Cisco ISE видит реальный IP каждого внешнего сетевого устройства (NAD). Для запросов, случайно пришедших от «соседа» из той же локальной подсети (`local_subnet`), автоматически срабатывает защита `same_subnet_snat_fallback`: пакет уходит от `local_ip` балансировщика, чтобы ISE не ответил напрямую по L2 в обход шлюза.
2. **Умная привязка сессий (Persistence)**:
   - **RADIUS (`1812` + `1813`)**: парсинг RFC 2865, извлечение и нормализация атрибута 31 `Calling-Station-Id` (форматы `00-50-56-AA-BB-CC`, `0050.56aa.bbcc`, `00:50:56:aa:bb:cc` приводятся к единому виду). Многошаговый `802.1X EAP` и `Accounting` всегда попадают на одну и ту же ноду ISE, а клиенты одного Wi-Fi контроллера (WLC) делятся 50/50 между `ISE-1` и `ISE-2`.
   - **TACACS+ (`TCP 49`)**: привязка по IP сетевого устройства с настраиваемым TTL.
   - **Синхронизация `LB-1 <-> LB-2`**: таблица привязок и статус `Maintenance` синхронизируются между двумя балансировщиками по защищённому каналу, плюс детерминированный `Rendezvous Hash` страхует от холодного переключения.
3. **Прозрачный RADIUS CoA (`UDP 1700 / 3799`)**: исходящие команды CoA от `ISE-1` и `ISE-2` через `nftables` подменяют адрес отправителя на `VIP` (отключается в конфиге при желании) — на всех свитчах прописывается ровно один IP-адрес `VIP` и для AAA, и для `dynamic-author`.
4. **Настоящие AAA Health-Check'и с поддержкой BLAST-RADIUS (`CVE-2024-3596`)**:
   - Синтетический `RADIUS Access-Request` с обязательным для современных Cisco ISE 3.2/3.3/3.4+ атрибутом `Message-Authenticator` (RFC 3579 HMAC-MD5). Живым считается и `Access-Accept`, и `Access-Reject` (без нагрузки на Active Directory).
   - Независимая проверка `TACACS+ (TCP 49)` и независимый failover сервисов с защитой от «мигания» (`fail_threshold` / `rise_threshold`) при 15-минутной перезагрузке Cisco ISE.
5. **Встроенный HTTPS Web-дашборд + CLI + Prometheus `/metrics`** в одном статическом бинарнике без внешних зависимостей: статус `VRRP`, пинги/задержка `ISE-1` и `ISE-2`, живой поиск клиента по MAC-адресу в любом формате Cisco и кнопка `Maintenance` для безопасного обновления ISE.

---

## Структура проекта

- `cmd/iselb/` — основной бинарник и CLI (`run`, `validate`, `status`, `sessions`, `maintenance`, `sim`, `selftest`).
- `cmd/packbundle/` — упаковщик релизного архива `dist/iselb-ubuntu-bundle.tar.gz` (нормализация `LF` и POSIX-прав `0755`).
- `internal/radius/` — парсер/генератор RFC 2865 + RFC 3579 (`Message-Authenticator`) и нормализация MAC.
- `internal/netutil/` — платформозависимый слой Linux `IP_TRANSPARENT` / `IP_FREEBIND` и детектор VRRP VIP.
- `internal/balancer/` — реестр нод ISE, таблица Sticky-сессий, Rendezvous Hashing и активные health-check'и.
- `internal/proxy/` — UDP-прокси RADIUS (`1812`/`1813`) и TCP-прокси TACACS+ (`49`).
- `internal/cluster/` — HTTP/JSON репликация `LB-1 <-> LB-2`.
- `internal/web/` — встроенный HTTPS Web-дашборд (`//go:embed static/*`), REST API и `/metrics`.
- `internal/sim/` — эмулятор 2-нодового кластера Cisco ISE и сквозной `selftest`.
- `deploy/` — мастер установки `install.sh` для Ubuntu 24.04 LTS, шаблоны `nftables`/`keepalived`/`sysctl`/`systemd` и Ansible-плейбук.
- `docs/DEPLOYMENT_GUIDE.md` — подробная пошаговая инструкция развёртывания (Ubuntu + Cisco ISE + свитчи IOS-XE / WLC 9800).

---

## Быстрая проверка прямо на локальном ПК (Windows)

### 1. Автоматический сквозной самотест кластера (2 LB + 2 симулированных ISE)
```powershell
.\dist\iselb.exe selftest
```

### 2. Интерактивный запуск Web-дашборда с симулятором Cisco ISE
В первом окне PowerShell запустите эмулятор двух серверов ISE:
```powershell
.\dist\iselb.exe sim --secret TestSecret123
```
Во втором окне PowerShell запустите балансировщик в лабораторном режиме:
```powershell
.\dist\iselb.exe run --config configs\config.lab.yaml
```
Откройте в браузере **`https://127.0.0.1:8443`** (логин `admin`, пароль `labpassword`) или проверьте из CLI:
```powershell
.\dist\iselb.exe status --pass labpassword
```

### 3. Пересборка релиза и архива для Ubuntu 24.04 LTS
```powershell
.\scripts\build-release.ps1
```
Скрипт прогонит все автотесты, соберёт статический Linux-бинарник `dist/iselb-linux-amd64`, Windows-бинарник `dist/iselb.exe` и готовый архив для переноса на Ubuntu-серверы: **`dist/iselb-ubuntu-bundle.tar.gz`**.

---

## Развёртывание в продакшене

Подробный пошаговый план настройки сети, установки на `LB-1` и `LB-2`, сборки кластера **Cisco ISE** и настройки коммутаторов/WLC находится в файле **[docs/DEPLOYMENT_GUIDE.md](docs/DEPLOYMENT_GUIDE.md)**.
