# Пошаговое руководство по развёртыванию ISE-LB и кластера Cisco ISE

Это полное практическое руководство для ввода в эксплуатацию пары балансировщиков **ISE-LB (Ubuntu Server 24.04 LTS)** перед вашим 2-нодовым кластером **Cisco ISE**.

---

## Шаг 1. Подготовка выделенного VLAN и IP-плана

Создайте в сети отдельный VLAN (например, **VLAN 99 — `ISE-CLUSTER`**) и выделите для него подсеть `/24` или `/28`. **Главное правило:** внутри этой подсети должны находиться **только** шлюз сети, 2 балансировщика и 2 сервера Cisco ISE (все коммутаторы, точки доступа, WLC и VPN-шлюзы остаются в своих Management/Network VLAN'ах).

> [!NOTE]
> Если в вашей существующей `/24` всё же окажется устройство, которое обратится к VIP балансировщика по RADIUS/TACACS+, в `iselb` включена автоматическая защита **`same_subnet_snat_fallback: true`**: для клиентов из локальной подсети `local_subnet` балансировщик автоматически подставляет свой `local_ip` (`LB-1` / `LB-2`) вместо IP клиента, чтобы Cisco ISE не отвечал напрямую по L2 мимо шлюза. При этом у такого локального устройства в настройках RADIUS/TACACS+ должен совпадать Shared Secret с записью `LB-1`/`LB-2` в Cisco ISE (а для CoA лучше всё равно держать свитчи в отдельных VLAN).

Пример адресного плана (ваша текущая подсеть `10.20.99.0/24`):

| Устройство | Роль | IP-адрес | Default Gateway |
| :--- | :--- | :--- | :--- |
| Core Switch / Router | Шлюз VLAN (SVI) | `10.20.99.1/24` | — |
| **LB-1** (`ise-lb1`, Ubuntu 24.04) | Балансировщик MASTER | `10.20.99.21/24` | `10.20.99.1` |
| **LB-2** (`ise-lb2`, Ubuntu 24.04) | Балансировщик BACKUP | `10.20.99.22/24` | `10.20.99.1` |
| **VRRP Floating VIP** | Общий адрес AAA + будущий шлюз ISE | **`10.20.99.20/24`** *(позже `.10`)* | — |
| **Cisco ISE-1** | Primary PAN / MnT + PSN | `10.20.99.11/24` | `10.20.99.1` -> позже **`VIP`** |
| **Cisco ISE-2** | Secondary PAN / MnT + PSN | `10.20.99.12/24` | `10.20.99.1` -> позже **`VIP`** |

### Утилиты поэтапного перехода (установлены на обоих LB)

1. **Переключение в режим `IP_TRANSPARENT` (после смены Default Gateway на обоих Cisco ISE на VIP балансировщика):**
   ```bash
   sudo iselb-transparent on
   ```
   Выполните на `LB-1` (`10.20.99.21`) и `LB-2` (`10.20.99.22`). До этого момента используется режим `transparent_source_ip: false`, чтобы ответы от ISE при `GW = 10.20.99.1` возвращались на LB по L2 без потерь.
2. **Смена плавающего VIP с `10.20.99.20` на `10.20.99.10` в будущем:**
   ```bash
   sudo iselb-set-vip 10.20.99.10
   ```
   Выполните на `LB-1` и `LB-2` — скрипт атомарно обновит `config.yaml`, `iselb.nft` (CoA SNAT) и `keepalived.conf`, проверит конфиги и перезапустит службы.

> [!IMPORTANT]
> На межсетевых экранах/ACL между сетью управления свитчами и VLAN `10.20.99.0/24` разрешите:
> * От свитчей/WLC к `10.20.99.10` (VIP): `UDP 1812`, `UDP 1813`, `TCP 49`
> * От `10.20.99.10` (VIP) к свитчам/WLC: `UDP 1700`, `UDP 3799` (RADIUS CoA)
> * От `10.20.99.11` и `10.20.99.12` (ISE): доступ к DNS, NTP, Active Directory, Syslog, админским ПК (`HTTPS 443`, `SSH 22`)
> * От админских ПК к `10.20.99.2`, `10.20.99.3`, `10.20.99.10`: `TCP 8443` (Web-дашборд ISE-LB) и `TCP 22` (SSH)

---

## Шаг 2. Установка балансировщиков LB-1 и LB-2 (Ubuntu Server 24.04 LTS)

Рекомендуемые ресурсы на каждую виртуальную машину (`LB-1` и `LB-2`):
* **2 vCPU**, **2 GB RAM**, **20 GB Disk**, **1 vNIC** в VLAN `ISE-CLUSTER`.
* Минимальная установка **Ubuntu Server 24.04 LTS** со статическим IP (`10.20.99.2` на `LB-1`, `10.20.99.3` на `LB-2`, шлюз `10.20.99.1`).

### Вариант А: Интерактивный мастер (рекомендуется для первого запуска)

1. Скопируйте готовый релизный архив `dist\iselb-ubuntu-bundle.tar.gz` на `LB-1` и `LB-2`:
   ```powershell
   scp .\dist\iselb-ubuntu-bundle.tar.gz ubuntu@10.20.99.2:/tmp/
   scp .\dist\iselb-ubuntu-bundle.tar.gz ubuntu@10.20.99.3:/tmp/
   ```
2. Подключитесь по SSH к **`LB-1` (`10.20.99.2`)** и запустите мастер:
   ```bash
   cd /tmp
   tar -xzf iselb-ubuntu-bundle.tar.gz
   cd iselb-bundle
   sudo ./install.sh
   ```
   Мастер спросит роль (`1 = LB-1 MASTER`), интерфейс, IP-адреса `LB-1`, `LB-2`, `VIP`, `ISE-1`, `ISE-2`, режим CoA SNAT (`yes`) и секреты. **Сохраните выведенные в конце `VRRP Password`, `Peer Sync Secret` и `RADIUS Probe Secret`!**
3. Подключитесь по SSH к **`LB-2` (`10.20.99.3`)**, распакуйте архив и запустите `sudo ./install.sh`:
   * Выберите роль **`2 = LB-2 BACKUP`**.
   * Введите **те же самые** `VRRP Password`, `Peer Sync Secret`, `RADIUS Probe Secret` и `VIP`.
4. Проверьте работу кластера балансировщиков:
   ```bash
   # На LB-1 должен быть виден VIP 10.20.99.10 на сетевом интерфейсе:
   ip -4 addr show

   # Проверка статуса обоих LB и синхронизации Peer:
   iselb status --pass '<ВАШ_ПАРОЛЬ_ADMIN>'
   ```
   Откройте в браузере **`https://10.20.99.10:8443`** — вы увидите дашборд активного `LB-1 (MASTER)` и статус подключённого соседа `LB-2 (BACKUP)`.

### Вариант Б: Раскатка через Ansible
Отредактируйте `deploy/ansible/inventory.ini.example` (сохраните как `inventory.ini`) и `deploy/ansible/group_vars/all.yml`, затем выполните:
```bash
ansible-playbook -i deploy/ansible/inventory.ini deploy/ansible/site.yml
```

---

## Шаг 3. Настройка 2-нодового кластера Cisco ISE

### 3.1. Сетевая настройка Default Gateway на ISE-1 и ISE-2
Подключитесь по SSH/консоли к **каждому** серверу Cisco ISE и укажите шлюзом по умолчанию плавающий **VIP балансировщика (`10.20.99.10`)**:
```text
ise-1/admin# configure terminal
ise-1/admin(config)# interface GigabitEthernet 0
ise-1/admin(config-GigabitEthernet)# ip address 10.20.99.11 255.255.255.0
ise-1/admin(config-GigabitEthernet)# exit
ise-1/admin(config)# ip default-gateway 10.20.99.10
ise-1/admin(config)# exit
ise-1/admin# write memory
```
Аналогично на `ise-2` с адресом `10.20.99.12` и `ip default-gateway 10.20.99.10`.
Проверьте из CLI ISE, что доступны и `10.20.99.10`, и ваш DNS / Active Directory / админская подсеть:
```text
ise-1/admin# ping 10.20.99.10
ise-1/admin# ping <IP_ВАШЕГО_DNS_ИЛИ_AD>
```

### 3.2. Сборка 2-нодового кластера Cisco ISE (High Availability)
Так как `ISE-1` (`10.20.99.11`) и `ISE-2` (`10.20.99.12`) находятся в одном L2 VLAN, их внутренняя репликация БД пойдёт напрямую без нагрузки на LB:
1. Убедитесь, что на обеих нодах ISE настроены одинаковые DNS, NTP и корректные FQDN (`ise1.domain.local`, `ise2.domain.local`) с прямыми и обратными записями (A + PTR).
2. На **`ISE-1`** откройте *Administration > System > Deployment*:
   * Нажмите **Make Primary** (персоны: `Primary Administration`, `Primary Monitoring`, `Policy Service` — включите `Enable Session Services` и `Enable Device Admin Service` при наличии лицензии Device Admin).
3. На **`ISE-1`** в *Deployment* нажмите **Register** и добавьте `ISE-2`:
   * Выберите роли для `ISE-2`: `Secondary Administration`, `Secondary Monitoring`, `Policy Service` (также включите Session Services и Device Admin).
4. Дождитесь статуса `Sync Completed` (зелёная галочка). В *Administration > System > Deployment > Primary PAN* при желании включите **Auto-Failover** (если есть 3-я нода-арбитр или мониторинг).

### 3.3. Регистрация LB-1 и LB-2 в Cisco ISE для Health-Check'ов
Чтобы активные RADIUS-зонды нашего балансировщика получали подписанный ответ от ISE (включая проверку `Message-Authenticator` RFC 3579):
1. Откройте на Primary PAN (`ISE-1`): *Administration > Network Resources > Network Devices > Add*.
2. Добавьте **`ISE-LB-1`** (`IP Address: 10.20.99.2`) и **`ISE-LB-2`** (`IP Address: 10.20.99.3`) — или одной записью с диапазоном `10.20.99.2`–`10.20.99.3`.
3. Включите галочку **RADIUS Authentication Settings** и укажите **тот же самый Shared Secret**, который вы задали при установке `install.sh` (`RADIUS Probe Secret`).
4. *(Рекомендуется для чистоты логов и нулевой нагрузки на AD)* В *Policy > Policy Sets* создайте самый верхний Policy Set **`LB-HealthCheck`**:
   * Condition: `Network Access:UserName EQUALS ise-lb-healthcheck` AND `DEVICE:Device IP Address IN (10.20.99.2, 10.20.99.3)`
   * Authentication Policy: `Use = Internal Users` (пользователь не существует в Internal Users -> ISE мгновенно вернёт подписанный `Access-Reject` за ~1–2 мс, не обращаясь к Active Directory!).
   * В *Operations > RADIUS > Live Logs* при желании отфильтруйте `ise-lb-healthcheck` в сохранённом фильтре.

Сразу после этого откройте **`https://10.20.99.10:8443`** — оба сервера `ISE-1` и `ISE-2` станут зелёными (**`RADIUS: UP`**, **`TACACS+: UP`**) с реальной задержкой отклика!

---

## Шаг 4. Настройка коммутаторов Cisco IOS-XE и WLC C9800

Благодаря нашей функции **CoA SNAT -> VIP** и прозрачному **IP_TRANSPARENT**, на всех коммутаторах и контроллерах Wi-Fi нужно указывать **только один IP-адрес — `10.20.99.10` (VIP)**!

### Пример для коммутатора Cisco Catalyst IOS-XE (802.1X/MAB + CoA + TACACS+)
```cisco
! === RADIUS (802.1X / MAB) ===
radius server ISE-VIP
 address ipv4 10.20.99.10 auth-port 1812 acct-port 1813
 timeout 3
 retransmit 3
 key <ВАШ_RADIUS_KEY_ДЛЯ_СВИТЧЕЙ>

aaa group server radius ISE-RADIUS-GRP
 server name ISE-VIP
 deadtime 5

! === RADIUS CoA (только один client = VIP благодаря CoA SNAT!) ===
aaa server radius dynamic-author
 client 10.20.99.10 server-key <ВАШ_RADIUS_KEY_ДЛЯ_СВИТЧЕЙ>
 port 1700
 auth-type any

! === TACACS+ (Device Admin) ===
tacacs server ISE-TACACS-VIP
 address ipv4 10.20.99.10
 single-connection
 key <ВАШ_TACACS_KEY_ДЛЯ_СВИТЧЕЙ>

aaa group server tacacs+ ISE-TACACS-GRP
 server name ISE-TACACS-VIP
```

> [!TIP]
> Не забудьте добавить сами коммутаторы и WLC в Cisco ISE (*Administration > Network Resources > Network Devices*) под их **реальными IP-адресами** (например `10.50.0.5`) с соответствующими ключами RADIUS и TACACS+ — благодаря `IP_TRANSPARENT` Cisco ISE увидит каждый свитч под его настоящим IP!

### Пример для Wi-Fi контроллера Cisco Catalyst 9800 WLC
* *Configuration > Security > AAA > Servers / Groups > RADIUS > Servers > Add*:
  * Name: `ISE-VIP`, Server Address: `10.20.99.10`, Auth Port: `1812`, Acct Port: `1813`, Key: `<WLC_RADIUS_KEY>`
  * Включите **Support for CoA** (порт `1700`, тот же `10.20.99.10`).
* За счёт разбора `Calling-Station-Id` (MAC-адрес Wi-Fi клиента) наш балансировщик автоматически распределит беспроводных пользователей одного контроллера 50/50 между `ISE-1` и `ISE-2`!

---

## Шаг 5. Проверка отказоустойчивости и регламент обновления ISE

### 5.1. Тест падения активного балансировщика (`LB-1`)
1. Откройте на `LB-2` мониторинг: `watch -n 1 "ip -4 addr show | grep 10.20.99.10"`
2. На `LB-1` выполните `sudo systemctl stop iselb` (или перезагрузите `LB-1`).
3. Через ~1–2 секунды `Keepalived` перебросит VIP `10.20.99.10` на `LB-2`, отправит Gratuitous ARP, а `LB-2` подхватит реплицированную таблицу сессий без обрыва аутентификации пользователей.
4. После возврата `LB-1` в строй `Keepalived` выждет `preempt_delay 10` (чтобы `LB-1` успел синхронизировать таблицу сессий от `LB-2`) и плавно вернёт роль `MASTER`.

### 5.2. Установка патча или перезагрузка Cisco ISE без простоя (Maintenance Mode)
1. Откройте **`https://10.20.99.10:8443`** (или выполните на LB команду `iselb maintenance ise-2 on --pass '<ПАРОЛЬ>'`).
2. Нажмите **«Ввести в Maintenance»** на карточке `ISE-2`. Статус мгновенно синхронизируется между `LB-1` и `LB-2`, а весь трафик RADIUS и TACACS+ сразу перейдёт на `ISE-1`.
3. Спокойно установите патч и перезагрузите `ISE-2` (это занимает 10–15 минут).
4. После того как в дашборде `ISE-2` покажет **`RADIUS: UP`** и **`TACACS+: UP`**, нажмите **«Вернуть в работу»**.
5. Повторите ту же процедуру для `ISE-1`.

---

## Полезные команды диагностики на Linux (LB-1 / LB-2)

```bash
# Статус службы и логи в реальном времени
sudo systemctl status iselb keepalived
sudo journalctl -u iselb -f

# Консольный статус кластера и поиск клиента по MAC
iselb status --pass '<ПАРОЛЬ>'
iselb sessions --search 0050.56 --pass '<ПАРОЛЬ>'

# Проверка правил прозрачной переадресации nftables и Policy Routing
sudo nft list table ip iselb
ip rule show
ip route show table 100

# Проверка того, что пакеты от ISE-1 возвращаются с реальными IP свитчей
sudo tcpdump -ni any 'udp port 1812 or udp port 1813 or udp port 1700 or tcp port 49'
```
