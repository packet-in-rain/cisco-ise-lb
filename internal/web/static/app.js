let activeTab = 'overview';
let autoRefresh = true;
let lastQuery = '';
let sessionProtoFilter = 'all';
let logLevelFilter = 'all';
let latestStatus = null;
let loadedConfig = null;
let toastTimer = null;

// Live throughput rate tracking (last 30 samples = 60s at 2s interval)
let prevTotalPkts = null;
let prevSampleTs = null;
const rpsHistory = Array(30).fill(0);

function esc(str) {
  return String(str ?? '')
    .replace(/&/g, '&amp;')
    .replace(/</g, '&lt;')
    .replace(/>/g, '&gt;')
    .replace(/"/g, '&quot;');
}

function showToast(msg, type = 'ok', durationMs = 5000) {
  const el = document.getElementById('toast');
  el.textContent = msg;
  el.className = 'toast ' + type;
  if (toastTimer) clearTimeout(toastTimer);
  toastTimer = setTimeout(() => { el.className = 'toast hidden'; }, durationMs);
}

function fmtUptime(sec) {
  const d = Math.floor(sec / 86400);
  const h = Math.floor((sec % 86400) / 3600);
  const m = Math.floor((sec % 3600) / 60);
  const s = sec % 60;
  if (d > 0) return `${d}d ${h}h ${m}m`;
  if (h > 0) return `${h}h ${m}m ${s}s`;
  return `${m}m ${s}s`;
}

function fmtTTL(expiresAt) {
  const diffSec = Math.max(0, Math.floor((new Date(expiresAt) - Date.now()) / 1000));
  const m = Math.floor(diffSec / 60);
  const s = diffSec % 60;
  return `${m}m ${s}s`;
}

function fmtTime(iso) {
  if (!iso) return '—';
  return new Date(iso).toLocaleTimeString('en-GB', { hour12: false });
}

function switchTab(tab) {
  activeTab = tab;
  document.querySelectorAll('.nav-tab').forEach(btn => {
    btn.classList.toggle('active', btn.dataset.tab === tab);
  });
  document.querySelectorAll('.tab-view').forEach(view => {
    view.classList.toggle('hidden', view.id !== 'tab-' + tab);
  });
  if (tab === 'config') {
    loadConfigForm();
  } else if (tab === 'sessions') {
    fetchSessions();
  } else if (tab === 'logs' && latestStatus) {
    renderEvents(latestStatus.events || []);
    renderCiscoSnippet(latestStatus);
  }
}

function openConfigFocus(inputId) {
  switchTab('config');
  setTimeout(() => {
    const el = document.getElementById(inputId);
    if (el) {
      el.scrollIntoView({ behavior: 'smooth', block: 'center' });
      el.focus();
    }
  }, 150);
}

function toggleAutoRefresh() {
  autoRefresh = !autoRefresh;
  const dot = document.getElementById('live-dot');
  const lbl = document.getElementById('live-label');
  dot.className = 'live-dot ' + (autoRefresh ? 'active' : 'paused');
  lbl.textContent = autoRefresh ? 'Live 2s' : 'Paused';
}

function toggleReveal(inputId, btn) {
  const inp = document.getElementById(inputId);
  inp.type = inp.type === 'password' ? 'text' : 'password';
  btn.textContent = inp.type === 'password' ? '👁' : '🙈';
}

// ===== Live Polling =====
async function fetchStatus() {
  const res = await fetch('/api/v1/status', { cache: 'no-store' });
  if (!res.ok) throw new Error('HTTP ' + res.status);
  const st = await res.json();
  latestStatus = st;
  updateThroughput(st);
  renderStatus(st);
}

async function fetchSessions() {
  const q = encodeURIComponent(lastQuery);
  const res = await fetch(`/api/v1/sessions?q=${q}&limit=200`, { cache: 'no-store' });
  if (!res.ok) return;
  const data = await res.json();
  renderSessions(data.sessions || []);
}

function updateThroughput(st) {
  const now = Date.now();
  const total = (st.backends || []).reduce(
    (sum, b) => sum + (b.radius_auth_packets || 0) + (b.radius_acct_packets || 0) + (b.tacacs_conns || 0),
    0
  );
  if (prevTotalPkts !== null && prevSampleTs !== null && total >= prevTotalPkts) {
    const dt = Math.max(0.5, (now - prevSampleTs) / 1000);
    const rate = (total - prevTotalPkts) / dt;
    rpsHistory.push(rate);
    if (rpsHistory.length > 30) rpsHistory.shift();
    document.getElementById('stat-rps').textContent = rate.toFixed(1);
  }
  prevTotalPkts = total;
  prevSampleTs = now;
  document.getElementById('stat-rate-total').textContent = `${total} total`;
  renderSparkline();
}

function renderSparkline() {
  const svg = document.getElementById('sparkline-svg');
  if (!svg) return;
  const maxVal = Math.max(2, ...rpsHistory);
  const w = 120, h = 34;
  const pts = rpsHistory.map((v, i) => {
    const x = (i / (rpsHistory.length - 1)) * w;
    const y = h - 3 - ((v / maxVal) * (h - 6));
    return `${x.toFixed(1)},${y.toFixed(1)}`;
  });
  const line = pts.join(' ');
  const area = `0,${h} ${line} ${w},${h}`;
  svg.innerHTML = `
    <defs>
      <linearGradient id="spkGrad" x1="0" y1="0" x2="0" y2="1">
        <stop offset="0%" stop-color="#3b82f6" stop-opacity="0.4"/>
        <stop offset="100%" stop-color="#3b82f6" stop-opacity="0"/>
      </linearGradient>
    </defs>
    <polygon points="${area}" fill="url(#spkGrad)"/>
    <polyline points="${line}" fill="none" stroke="#60a5fa" stroke-width="1.8" stroke-linejoin="round"/>
  `;
}

function renderStatus(st) {
  document.getElementById('hdr-version').textContent = 'v' + st.version;
  document.getElementById('node-subtitle').textContent =
    `${st.node_id} • ${st.local_ip || 'local'} • ${st.interface}${st.local_subnet ? ' • ' + st.local_subnet : ''}`;

  const vrrpEl = document.getElementById('pill-vrrp');
  vrrpEl.innerHTML = `<span class="dot"></span>${st.vrrp_master ? 'VRRP: MASTER' : 'VRRP: BACKUP'}`;
  vrrpEl.className = 'pill ' + (st.vrrp_master ? 'ok' : 'info');

  const peerEl = document.getElementById('pill-peer');
  if (!st.peer.enabled) {
    peerEl.textContent = 'Peer: Standalone';
    peerEl.className = 'pill off';
  } else if (st.peer.alive) {
    peerEl.textContent = `Peer ${st.peer.peer_id || ''}: Synced`;
    peerEl.className = 'pill ok';
  } else {
    peerEl.textContent = 'Peer: Offline';
    peerEl.className = 'pill err';
  }

  document.getElementById('pill-uptime').textContent = 'Uptime: ' + fmtUptime(st.uptime_seconds || 0);
  document.getElementById('live-dot').className = 'live-dot ' + (autoRefresh ? 'active' : 'paused');

  // KPI cards
  document.getElementById('stat-vip').textContent = st.vip || '—';
  document.getElementById('stat-vip-sub').textContent = st.vrrp_master
    ? `Active on ${st.node_id} (${st.local_ip})`
    : `Active on peer ${st.peer.peer_id || 'MASTER'}`;

  const totalSessions = (st.sticky_radius_count || 0) + (st.sticky_tacacs_count || 0);
  document.getElementById('stat-total-sessions').textContent = totalSessions;
  document.getElementById('tab-sessions-count').textContent = totalSessions;
  document.getElementById('stat-sessions-sub').textContent =
    `RADIUS: ${st.sticky_radius_count || 0} • TACACS+: ${st.tacacs_enabled ? (st.sticky_tacacs_count || 0) : 'Disabled'}`;

  document.getElementById('stat-transparent').textContent = st.transparent_source_ip
    ? 'Transparent (NAD IP)'
    : 'Standard Proxy';
  document.getElementById('stat-coa-sub').textContent =
    `CoA → VIP: ${st.coa_snat_to_vip ? 'ON (1700/3799)' : 'OFF'} • Same-Subnet Fallback: ${st.same_subnet_snat_fallback ? 'ON' : 'OFF'}`;

  // Sync quick toggle switches without triggering loops
  document.getElementById('qt-radius').checked = !!st.radius_enabled;
  document.getElementById('qt-tacacs').checked = !!st.tacacs_enabled;
  document.getElementById('qt-transparent').checked = !!st.transparent_source_ip;
  document.getElementById('qt-coa').checked = !!st.coa_snat_to_vip;
  document.getElementById('qt-radius-ports').textContent = `${st.radius_auth_port}/${st.radius_acct_port}`;
  document.getElementById('qt-tacacs-port').textContent = `TCP ${st.tacacs_port}`;

  renderTopology(st);
  renderBackends(st);
  renderEvents(st.events || []);
  renderCiscoSnippet(st);
}

function renderTopology(st) {
  document.getElementById('topo-subnet').textContent = st.local_subnet || '';
  const protos = [];
  if (st.radius_enabled) protos.push(`RADIUS ${st.radius_auth_port}/${st.radius_acct_port}`);
  if (st.tacacs_enabled) protos.push(`TACACS+ ${st.tacacs_port}`);

  const totalSticky = (st.backends || []).reduce((a, b) => a + (b.active_sticky_sessions || 0), 0);
  const arrowSvg = `<div class="topo-arrow"><svg viewBox="0 0 24 24" width="22" height="22" fill="none" stroke="currentColor" stroke-width="2"><line x1="4" y1="12" x2="20" y2="12"/><polyline points="14 6 20 12 14 18"/></svg></div>`;

  const peerHost = (st.peer.remote_addr || '').split(':')[0] || 'peer';
  const lbRows = `
    <div class="topo-mini ${st.vrrp_master ? 'ok' : 'info'}">
      <span class="mono"><b>${esc(st.node_id)}</b> (${esc(st.local_ip)})</span>
      <span class="pill ${st.vrrp_master ? 'ok' : 'info'}">${st.vrrp_master ? 'MASTER' : 'BACKUP'}</span>
    </div>
    ${st.peer.enabled ? `
      <div class="topo-mini ${st.peer.alive ? (st.peer.peer_is_master ? 'ok' : 'info') : 'err'}">
        <span class="mono"><b>${esc(st.peer.peer_id || 'peer')}</b> (${esc(peerHost)})</span>
        <span class="pill ${st.peer.alive ? (st.peer.peer_is_master ? 'ok' : 'info') : 'err'}">${st.peer.alive ? (st.peer.peer_is_master ? 'MASTER' : 'BACKUP') : 'OFFLINE'}</span>
      </div>` : ''}
  `;

  const iseRows = (st.backends || []).map(b => {
    const rOk = !st.radius_enabled || (b.radius_health && b.radius_health.up);
    const tOk = !st.tacacs_enabled || (b.tacacs_health && b.tacacs_health.up);
    const cls = b.maintenance ? 'warn' : (rOk && tOk ? 'ok' : 'err');
    const lbl = b.maintenance ? 'MAINT' : (rOk && tOk ? 'HEALTHY' : 'DEGRADED');
    const pct = totalSticky > 0 ? Math.round((b.active_sticky_sessions / totalSticky) * 100) : 0;
    return `
      <div class="topo-mini ${cls}">
        <span class="mono"><b>${esc(b.id)}</b> (${esc(b.ip)})</span>
        <span><span class="muted small">${pct}%</span> <span class="pill ${cls}">${lbl}</span></span>
      </div>`;
  }).join('');

  document.getElementById('topology-flow').innerHTML = `
    <div class="topo-node">
      <div class="topo-title">Network Access Devices</div>
      <div class="topo-main">Switches / WLC / VPN</div>
      <div class="topo-sub mono">${esc(protos.join(' • ') || 'None')}</div>
    </div>
    ${arrowSvg}
    <div class="topo-node vip">
      <div class="topo-title">Floating VRRP VIP</div>
      <div class="topo-main mono">${esc(st.vip)}</div>
      <div class="topo-sub">${st.transparent_source_ip ? 'IP_TRANSPARENT (Real NAD IP)' : 'Standard Proxy'}</div>
    </div>
    ${arrowSvg}
    <div class="topo-node active-lb">
      <div class="topo-title">ISE-LB HA Pair</div>
      <div class="topo-stack">${lbRows}</div>
    </div>
    ${arrowSvg}
    <div class="topo-node">
      <div class="topo-title">Cisco ISE Cluster</div>
      <div class="topo-stack">${iseRows}</div>
    </div>
  `;
}

function renderServiceBox(label, health, enabled) {
  if (!enabled) {
    return `
      <div class="health-box off">
        <div class="health-head">
          <span>${esc(label)}</span>
          <span class="pill off">DISABLED</span>
        </div>
        <div class="health-meta">Proxy listener &amp; health probes turned off</div>
      </div>`;
  }
  const lat = Number(health.latency_ms || 0);
  const latPct = Math.min(100, Math.max(8, Math.round((lat / 50) * 100)));
  return `
    <div class="health-box">
      <div class="health-head">
        <span>${esc(label)}</span>
        <span class="pill ${health.up ? 'ok' : 'err'}">${health.up ? 'UP' : 'DOWN'}</span>
      </div>
      <div class="health-meta">
        ${health.up
          ? `Latency: <b class="mono">${lat.toFixed(1)} ms</b><div class="lat-bar"><div class="lat-fill ${lat > 35 ? 'slow' : ''}" style="width:${latPct}%"></div></div>`
          : `Error: ${esc(health.last_error || 'no response')}`}
      </div>
    </div>`;
}

function renderBackends(st) {
  const totalSticky = (st.backends || []).reduce((acc, b) => acc + (b.active_sticky_sessions || 0), 0);
  const grid = document.getElementById('backends-grid');
  grid.innerHTML = (st.backends || []).map(b => {
    const r = b.radius_health || {};
    const t = b.tacacs_health || {};
    const anyDown = (st.radius_enabled && !r.up) || (st.tacacs_enabled && !t.up);
    const cardState = b.maintenance ? ' maintenance' : (anyDown ? ' degraded' : '');
    const sharePct = totalSticky > 0 ? Math.round((b.active_sticky_sessions / totalSticky) * 100) : 0;
    const maintBtn = b.maintenance
      ? `<button class="btn ok tiny" onclick="toggleMaintenance('${esc(b.id)}', false)">Resume Traffic</button>`
      : `<button class="btn warn tiny" onclick="toggleMaintenance('${esc(b.id)}', true)">Enter Maintenance</button>`;

    return `
      <div class="backend-card${cardState}">
        <div class="card-top">
          <div>
            <div class="card-title">${esc(b.name)} ${b.maintenance ? '<span class="pill warn">MAINTENANCE</span>' : ''}</div>
            <div class="card-ip mono">${esc(b.ip)} • Weight ${b.weight}</div>
          </div>
          ${maintBtn}
        </div>
        <div class="health-row">
          ${renderServiceBox(`RADIUS (${b.radius_auth_port}/${b.radius_acct_port})`, r, st.radius_enabled)}
          ${renderServiceBox(`TACACS+ (TCP ${b.tacacs_port})`, t, st.tacacs_enabled)}
        </div>
        <div class="metrics-row tabular">
          <div class="mini-metric"><div class="k">RADIUS Auth</div><div class="v">${b.radius_auth_packets}</div></div>
          <div class="mini-metric"><div class="k">RADIUS Acct</div><div class="v">${b.radius_acct_packets}</div></div>
          <div class="mini-metric"><div class="k">TACACS+</div><div class="v">${b.tacacs_conns} <span class="small muted">(${b.tacacs_active_conns})</span></div></div>
          <div class="mini-metric"><div class="k">Errors</div><div class="v">${b.errors}</div></div>
        </div>
        <div class="share-bar-wrap">
          <div class="share-head">
            <span>Pinned Clients: <b>${b.active_sticky_sessions}</b></span>
            <span class="mono">${sharePct}%</span>
          </div>
          <div class="share-bar"><div class="share-fill" style="width:${sharePct}%"></div></div>
        </div>
      </div>
    `;
  }).join('');
}

function renderEvents(events) {
  const renderList = (list) => list.map(ev => `
    <div class="event-item">
      <span class="event-ts mono">${fmtTime(ev.timestamp)}</span>
      <span class="event-lvl ${esc(ev.level)}">${esc(ev.level).toUpperCase()}</span>
      <span class="muted mono small">[${esc(ev.component)}]</span>
      <span>${esc(ev.message)}</span>
    </div>
  `).join('') || '<div class="empty">No matching events</div>';

  const ovEl = document.getElementById('overview-events-list');
  if (ovEl) ovEl.innerHTML = renderList(events.slice(0, 8));

  const fullEl = document.getElementById('full-events-list');
  if (fullEl) {
    const filtered = logLevelFilter === 'all' ? events : events.filter(e => e.level === logLevelFilter);
    fullEl.innerHTML = renderList(filtered);
  }
}

function setLogLevelFilter(lvl) {
  logLevelFilter = lvl;
  document.querySelectorAll('#log-level-filters .fpill').forEach(b => {
    b.classList.toggle('active', b.dataset.lvl === lvl);
  });
  if (latestStatus) renderEvents(latestStatus.events || []);
}

function renderCiscoSnippet(st) {
  const el = document.getElementById('cisco-cli-snippet');
  if (!el) return;
  const vip = st.vip || '10.20.99.20';
  let lines = [];
  if (st.radius_enabled) {
    lines.push(
      `! === RADIUS (802.1X / MAB / VPN) ===`,
      `radius server ISE-LB-VIP`,
      ` address ipv4 ${vip} auth-port ${st.radius_auth_port} acct-port ${st.radius_acct_port}`,
      ` timeout 3`,
      ` retransmit 3`,
      ` key <SWITCH_RADIUS_SHARED_SECRET>`,
      ``,
      `aaa group server radius ISE-RADIUS-GRP`,
      ` server name ISE-LB-VIP`,
      ` deadtime 5`,
      ``,
      `ip radius source-interface Vlan<MNG_VLAN_ID>`
    );
    if (st.coa_snat_to_vip) {
      lines.push(
        ``,
        `! === RADIUS CoA (Single VIP via ISE-LB CoA SNAT) ===`,
        `aaa server radius dynamic-author`,
        ` client ${vip} server-key <SWITCH_RADIUS_SHARED_SECRET>`,
        ` port 1700`,
        ` auth-type any`
      );
    }
  }
  if (st.tacacs_enabled) {
    if (lines.length) lines.push('');
    lines.push(
      `! === TACACS+ (Device Administration) ===`,
      `tacacs server ISE-TACACS-VIP`,
      ` address ipv4 ${vip}`,
      ` port ${st.tacacs_port}`,
      ` single-connection`,
      ` key <SWITCH_TACACS_SHARED_SECRET>`,
      ``,
      `aaa group server tacacs+ ISE-TACACS-GRP`,
      ` server name ISE-TACACS-VIP`,
      ``,
      `ip tacacs source-interface Vlan<MNG_VLAN_ID>`
    );
  } else {
    lines.push('', '! (TACACS+ is currently DISABLED in ISE-LB configuration)');
  }
  el.textContent = lines.join('\n');
}

async function copyCiscoSnippet() {
  const text = document.getElementById('cisco-cli-snippet').textContent;
  try {
    await navigator.clipboard.writeText(text);
    showToast('Cisco IOS-XE snippet copied to clipboard!', 'ok', 3000);
  } catch {
    showToast('Select and copy the snippet manually (clipboard blocked on HTTP/self-signed)', 'warn', 4000);
  }
}

// ===== Sticky Sessions Tab =====
function setSessionProtoFilter(proto) {
  sessionProtoFilter = proto;
  document.querySelectorAll('#session-proto-filters .fpill').forEach(b => {
    b.classList.toggle('active', b.dataset.proto === proto);
  });
  fetchSessions();
}

function renderSessions(sessions) {
  const tbody = document.getElementById('sessions-tbody');
  const filtered = sessionProtoFilter === 'all'
    ? sessions
    : sessions.filter(s => s.protocol === sessionProtoFilter);

  if (!filtered.length) {
    tbody.innerHTML = '<tr><td colspan="8" class="empty">No active sticky sessions found</td></tr>';
    return;
  }
  tbody.innerHTML = filtered.map(s => `
    <tr>
      <td><span class="pill ${s.protocol === 'radius' ? 'info' : 'ok'}">${esc(s.protocol).toUpperCase()}</span></td>
      <td class="mono">${esc(s.key)}</td>
      <td class="mono">${esc(s.client_ip)}</td>
      <td>${esc(s.username || '—')}</td>
      <td class="mono"><b>${esc(s.backend_id)}</b></td>
      <td class="tabular">${s.packets}</td>
      <td class="mono tabular">${fmtTTL(s.expires_at)}</td>
      <td><button class="btn secondary tiny" onclick="evictSession('${esc(s.protocol)}', '${esc(s.key)}')">Evict</button></td>
    </tr>
  `).join('');
}

async function evictSession(protocol, key) {
  await fetch(`/api/v1/sessions?protocol=${encodeURIComponent(protocol)}&key=${encodeURIComponent(key)}`, {
    method: 'DELETE'
  });
  await refreshAll();
}

async function flushAllSessions() {
  if (!confirm('Flush all active sticky session mappings on this node? New packets will re-hash cleanly via Rendezvous Hash.')) return;
  const res = await fetch('/api/v1/sessions?all=true', { method: 'DELETE' });
  if (res.ok) {
    const d = await res.json();
    showToast(`Flushed ${d.cleared} sticky session(s)`, 'ok');
    await refreshAll();
  }
}

// ===== Quick Toggle Actions (Overview) =====
async function quickToggle(field, value) {
  const labels = {
    radius_enabled: value ? 'Enable RADIUS (1812/1813)' : 'Disable RADIUS (1812/1813)',
    tacacs_enabled: value ? 'Enable TACACS+ (TCP 49)' : 'Disable TACACS+ (TCP 49) listener & health probes',
    transparent_source_ip: value ? 'Enable Transparent Source IP (requires ISE GW = VIP)' : 'Switch to Standard Proxy mode',
    coa_snat_to_vip: value ? 'Enable Outbound CoA SNAT -> VIP' : 'Disable Outbound CoA SNAT'
  };
  if (!confirm(`${labels[field]} on BOTH LB-1 and LB-2?`)) {
    if (latestStatus) renderStatus(latestStatus);
    return;
  }
  try {
    const getRes = await fetch('/api/v1/config', { cache: 'no-store' });
    if (!getRes.ok) throw new Error('HTTP ' + getRes.status);
    const cfg = await getRes.json();
    cfg[field] = value;

    const putRes = await fetch('/api/v1/config', {
      method: 'PUT',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(cfg)
    });
    if (!putRes.ok) {
      showToast('Rejected: ' + (await putRes.text()), 'err', 7000);
      if (latestStatus) renderStatus(latestStatus);
      return;
    }
    const data = await putRes.json();
    const syncNote = data.peer_synced ? 'Synced to both LB nodes!' : 'Applied locally';
    showToast(`${labels[field]} — ${syncNote}`, 'ok', 4500);
    setTimeout(refreshAll, 1400);
  } catch (err) {
    showToast('Update failed: ' + err.message, 'err');
    if (latestStatus) renderStatus(latestStatus);
  }
}

async function toggleMaintenance(id, enable) {
  const msg = enable
    ? `Place ${id} into Maintenance mode? All AAA traffic will immediately shift to the healthy ISE node.`
    : `Return ${id} to active load balancing?`;
  if (!confirm(msg)) return;
  const res = await fetch(`/api/v1/backends/${encodeURIComponent(id)}/maintenance`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ maintenance: enable })
  });
  if (!res.ok) {
    showToast('Failed to toggle Maintenance: ' + await res.text(), 'err');
    return;
  }
  showToast(enable ? `${id} placed in Maintenance mode` : `${id} resumed active traffic`, 'ok');
  await refreshAll();
}

// ===== Full Configuration Tab =====
async function loadConfigForm() {
  const errEl = document.getElementById('config-error');
  errEl.classList.add('hidden');
  errEl.textContent = '';

  try {
    const res = await fetch('/api/v1/config', { cache: 'no-store' });
    if (!res.ok) throw new Error('HTTP ' + res.status);
    loadedConfig = await res.json();
  } catch (err) {
    showToast('Failed to load cluster config: ' + err.message, 'err');
    return;
  }

  document.getElementById('cfg-vip').value = loadedConfig.vip || '';
  document.getElementById('cfg-subnet').value = loadedConfig.local_subnet || '';
  document.getElementById('cfg-radius-auth-port').value = loadedConfig.radius_auth_port || 1812;
  document.getElementById('cfg-radius-acct-port').value = loadedConfig.radius_acct_port || 1813;
  document.getElementById('cfg-tacacs-port').value = loadedConfig.tacacs_port || 49;

  document.getElementById('cfg-radius-enabled').checked = loadedConfig.radius_enabled !== false;
  document.getElementById('cfg-tacacs-enabled').checked = loadedConfig.tacacs_enabled !== false;
  document.getElementById('cfg-transparent').checked = !!loadedConfig.transparent_source_ip;
  document.getElementById('cfg-same-subnet').checked = !!loadedConfig.same_subnet_snat_fallback;
  document.getElementById('cfg-coa-snat').checked = !!loadedConfig.coa_snat_to_vip;

  document.getElementById('cfg-radius-secret').value = '';
  document.getElementById('secret-badge').textContent = loadedConfig.radius_secret_set ? '(configured)' : '(not set)';
  document.getElementById('cfg-radius-user').value = loadedConfig.radius_username || 'ise-lb-healthcheck';
  document.getElementById('cfg-hc-interval').value = loadedConfig.health_interval || '5s';
  document.getElementById('cfg-hc-timeout').value = loadedConfig.health_timeout || '2s';
  document.getElementById('cfg-fail-thresh').value = loadedConfig.fail_threshold || 2;
  document.getElementById('cfg-rise-thresh').value = loadedConfig.rise_threshold || 3;
  document.getElementById('cfg-radius-ttl').value = loadedConfig.radius_ttl || '60m';
  document.getElementById('cfg-tacacs-ttl').value = loadedConfig.tacacs_ttl || '30m';
  document.getElementById('cfg-hc-enabled').checked = !!loadedConfig.health_check_enabled;
  document.getElementById('cfg-fail-open').checked = !!loadedConfig.fail_open_on_all_down;

  document.getElementById('cfg-admin-user').value = loadedConfig.admin_username || 'admin';
  document.getElementById('cfg-admin-pass').value = '';

  renderBackendEditorRows(loadedConfig.backends || []);
}

function renderBackendEditorRows(backends) {
  const wrap = document.getElementById('cfg-backends-list');
  wrap.innerHTML = '';
  backends.forEach(b => addBackendRow(b));
}

function addBackendRow(b = null) {
  const wrap = document.getElementById('cfg-backends-list');
  const idx = wrap.children.length + 1;
  const row = document.createElement('div');
  row.className = 'backend-row';
  row.innerHTML = `
    <label class="field"><span>ID</span><input type="text" data-k="id" class="mono" value="${esc(b ? b.id : 'ise-' + idx)}" required></label>
    <label class="field"><span>Display Name</span><input type="text" data-k="name" value="${esc(b ? b.name : 'Cisco ISE Node ' + idx)}"></label>
    <label class="field"><span>IP Address</span><input type="text" data-k="ip" class="mono" value="${esc(b ? b.ip : '')}" placeholder="10.20.99.13" required></label>
    <label class="field"><span>Auth</span><input type="number" data-k="radius_auth_port" value="${b ? b.radius_auth_port : 1812}"></label>
    <label class="field"><span>Acct</span><input type="number" data-k="radius_acct_port" value="${b ? b.radius_acct_port : 1813}"></label>
    <label class="field"><span>TAC+</span><input type="number" data-k="tacacs_port" value="${b ? b.tacacs_port : 49}"></label>
    <label class="field"><span>Weight</span><input type="number" data-k="weight" value="${b ? b.weight : 100}"></label>
    <button type="button" class="btn danger tiny" onclick="this.parentElement.remove()" title="Remove backend">✕</button>
  `;
  wrap.appendChild(row);
}

async function saveFullConfig() {
  const errEl = document.getElementById('config-error');
  const saveBtn = document.getElementById('btn-save-config');
  errEl.classList.add('hidden');
  errEl.textContent = '';

  const backends = [];
  document.querySelectorAll('#cfg-backends-list .backend-row').forEach(row => {
    const g = k => row.querySelector(`[data-k="${k}"]`).value.trim();
    backends.push({
      id: g('id'),
      name: g('name'),
      ip: g('ip'),
      radius_auth_port: parseInt(g('radius_auth_port'), 10) || 1812,
      radius_acct_port: parseInt(g('radius_acct_port'), 10) || 1813,
      tacacs_port: parseInt(g('tacacs_port'), 10) || 49,
      weight: parseInt(g('weight'), 10) || 100
    });
  });

  const payload = {
    vip: document.getElementById('cfg-vip').value.trim(),
    local_subnet: document.getElementById('cfg-subnet').value.trim(),
    radius_enabled: document.getElementById('cfg-radius-enabled').checked,
    tacacs_enabled: document.getElementById('cfg-tacacs-enabled').checked,
    transparent_source_ip: document.getElementById('cfg-transparent').checked,
    same_subnet_snat_fallback: document.getElementById('cfg-same-subnet').checked,
    radius_auth_port: parseInt(document.getElementById('cfg-radius-auth-port').value, 10) || 1812,
    radius_acct_port: parseInt(document.getElementById('cfg-radius-acct-port').value, 10) || 1813,
    tacacs_port: parseInt(document.getElementById('cfg-tacacs-port').value, 10) || 49,
    coa_snat_to_vip: document.getElementById('cfg-coa-snat').checked,
    coa_ports: (loadedConfig && loadedConfig.coa_ports && loadedConfig.coa_ports.length) ? loadedConfig.coa_ports : [1700, 3799],
    radius_ttl: document.getElementById('cfg-radius-ttl').value.trim(),
    tacacs_ttl: document.getElementById('cfg-tacacs-ttl').value.trim(),
    health_check_enabled: document.getElementById('cfg-hc-enabled').checked,
    health_interval: document.getElementById('cfg-hc-interval').value.trim(),
    health_timeout: document.getElementById('cfg-hc-timeout').value.trim(),
    fail_threshold: parseInt(document.getElementById('cfg-fail-thresh').value, 10) || 2,
    rise_threshold: parseInt(document.getElementById('cfg-rise-thresh').value, 10) || 3,
    fail_open_on_all_down: document.getElementById('cfg-fail-open').checked,
    radius_username: document.getElementById('cfg-radius-user').value.trim(),
    radius_secret: document.getElementById('cfg-radius-secret').value,
    backends,
    admin_username: document.getElementById('cfg-admin-user').value.trim(),
    new_admin_password: document.getElementById('cfg-admin-pass').value
  };

  if (loadedConfig && payload.vip !== loadedConfig.vip) {
    const ok = confirm(
      `Change Floating VIP from ${loadedConfig.vip} to ${payload.vip} on BOTH LB-1 and LB-2?\n\n` +
      `Keepalived, nftables and TLS certificate SANs will reload immediately.`
    );
    if (!ok) return;
  }

  saveBtn.disabled = true;
  saveBtn.textContent = 'Applying & Syncing...';

  try {
    const res = await fetch('/api/v1/config', {
      method: 'PUT',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(payload)
    });
    if (!res.ok) {
      errEl.textContent = await res.text();
      errEl.classList.remove('hidden');
      errEl.scrollIntoView({ behavior: 'smooth', block: 'center' });
      return;
    }
    const data = await res.json();
    const syncNote = data.peer_synced
      ? 'Applied & synced to both LB nodes!'
      : (data.peer_error ? `Applied locally (peer warning: ${data.peer_error})` : 'Applied locally!');

    if (data.new_vip && data.old_vip && data.new_vip !== data.old_vip && window.location.hostname === data.old_vip) {
      const port = window.location.port ? ':' + window.location.port : '';
      const targetUrl = `${window.location.protocol}//${data.new_vip}${port}/`;
      showToast(`${syncNote} Redirecting to ${targetUrl} in 4s...`, 'warn', 8000);
      setTimeout(() => { window.location.href = targetUrl; }, 4000);
    } else {
      showToast(`${syncNote} Reloading...`, data.peer_error ? 'warn' : 'ok', 5000);
      setTimeout(() => {
        refreshAll();
        loadConfigForm();
      }, 1500);
    }
  } catch (err) {
    errEl.textContent = 'Request failed: ' + err.message;
    errEl.classList.remove('hidden');
  } finally {
    saveBtn.disabled = false;
    saveBtn.textContent = 'Save & Sync Cluster';
  }
}

async function refreshAll() {
  try {
    await fetchStatus();
    if (activeTab === 'sessions') {
      await fetchSessions();
    }
  } catch (err) {
    console.error('Refresh error:', err);
  }
}

document.getElementById('session-search').addEventListener('input', (e) => {
  lastQuery = e.target.value;
  fetchSessions();
});

refreshAll();
setInterval(() => {
  if (autoRefresh) refreshAll();
}, 2000);
