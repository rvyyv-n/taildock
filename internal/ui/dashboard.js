'use strict';

const $ = id => document.getElementById(id);
const token = new URLSearchParams(location.hash.slice(1)).get('token');
history.replaceState(null, '', '/');

const icons = {
  route: 'M3 7h17m-4-4 4 4-4 4M21 17H4m4-4-4 4 4 4',
  peers: 'M3 18V5h13v13H3ZM7 21h5m-3-3v3M19 9h3v12h-6v-1',
  activity: 'M2 12h5l3-9 4 18 3-9h5',
  save: 'M5 3h12l4 4v14H3V3h2zm3 0v6h8V3m-9 18v-8h10v8',
  moon: 'M20.8 14.2A9.2 9.2 0 0 1 9.8 3.2a9.2 9.2 0 1 0 11 11Z',
  sun: 'M12 7a5 5 0 1 0 0 10 5 5 0 1 0 0-10M12 1v2m0 18v2M1 12h2m18 0h2M4 4l1.5 1.5m13 13L20 20M4 20l1.5-1.5m13-13L20 4',
  plus: 'M5 12h14M12 5v14', close: 'M5 5l14 14M5 19 19 5',
  external: 'M14 3h7v7m0-7L10 14M9 5H4v15h15v-5',
  edit: 'M4 16 17 3l4 4L8 20l-5 1 1-5Zm10-10 4 4',
  trash: 'M3 6h18M9 6V3h6v3M6 6l1 15h10l1-15M10 10v7m4-7v7',
  copy: 'M9 9h11v12H9zM5 15H3V3h11v2',
  exit: 'M10 4H4v16h6M9 12h12m-5-5 5 5-5 5',
  down: 'M12 3v18m-6-6 6 6 6-6', up: 'M12 21V3m-6 6 6-6 6 6',
  arrow: 'M3 12h17m-6-6 6 6-6 6',
  http: 'M3 12a9 9 0 1 0 18 0 9 9 0 1 0-18 0M3 12h18M12 3q-8 9 0 18 8-9 0-18',
  tcp: 'M3 5h18v14H3ZM7 9l3 3-3 3m6 0h4',
  proxy: 'M12 2 3 6v5q0 7 9 11 9-4 9-11V6Z M8 12l3 3 5-6',
  expose: 'M12 15V3m-5 5 5-5 5 5M4 13v7h16v-7'
};
function icon(name) {
  const svg = document.createElementNS('http://www.w3.org/2000/svg', 'svg');
  svg.setAttribute('viewBox', '0 0 24 24');
  svg.setAttribute('class', 'ico');
  svg.setAttribute('aria-hidden', 'true');
  const path = document.createElementNS(svg.namespaceURI, 'path');
  path.setAttribute('d', icons[name]);
  svg.append(path);
  return svg;
}
document.querySelectorAll('[data-icon]').forEach(el => el.prepend(icon(el.dataset.icon)));

function theme(dark) {
  document.documentElement.classList.toggle('dark', dark);
  $('theme').replaceChildren(icon(dark ? 'sun' : 'moon'));
  $('theme').title = dark ? 'Use light theme' : 'Use dark theme';
}
const systemTheme = matchMedia('(prefers-color-scheme: dark)');
theme(systemTheme.matches);
systemTheme.onchange = e => theme(e.matches);
$('theme').onclick = () => theme(!document.documentElement.classList.contains('dark'));

function el(tag, cls, ...children) {
  const node = document.createElement(tag);
  node.className = cls;
  node.append(...children);
  return node;
}
function button(label, symbol, action, compact = false) {
  const b = el('button', compact ? 'icon' : '', icon(symbol));
  if (!compact) b.append(label);
  b.title = label;
  b.setAttribute('aria-label', label);
  b.onclick = action;
  return b;
}
let toastTimer;
function toast(message) {
  $('toast').textContent = message;
  $('toast').hidden = false;
  clearTimeout(toastTimer);
  toastTimer = setTimeout(() => $('toast').hidden = true, 4500);
}
async function api(path, method = 'GET', body) {
  const res = await fetch('/api/v1/' + path, {
    method, credentials: 'omit', redirect: 'error', signal: AbortSignal.timeout(22000),
    headers: {Authorization: 'Bearer ' + token, 'Content-Type': 'application/json'},
    body: JSON.stringify(body)
  });
  if (res.status === 401) {
    expired = true;
    $('gate-routing').hidden = true;
    gate('Session expired', 'Reopen the dashboard from the tray or use the latest link from the terminal.');
    throw Error('Session expired');
  }
  const data = await res.json();
  if (!res.ok) throw Error(data.error || 'Request failed');
  return data;
}

let view = 'tunnels', statusInfo, rules = [], peers = [], events = [];
let expired = false, offline = true, paused = false, saving = false, generation = 0, timer;
const pings = new Map();
function gate(title, detail, link) {
  $('workspace').hidden = $('save').hidden = document.querySelector('nav').hidden = true;
  $('gate').hidden = false;
  $('gate-title').textContent = title;
  $('gate-detail').textContent = detail;
  $('login').hidden = true;
  $('login').removeAttribute('href');
  $('dialog').close();
  if (link && /^https?:\/\//i.test(link)) {
    $('login').href = link;
    $('login').hidden = false;
  }
}
function navigate(next) {
  view = next;
  document.querySelectorAll('nav button').forEach(b => {
    if (b.dataset.view === view) b.setAttribute('aria-current', 'page');
    else b.removeAttribute('aria-current');
  });
  $('tunnels').hidden = view !== 'tunnels';
  $('peers').hidden = view !== 'peers';
  $('activity').hidden = view === 'peers';
  $('all').hidden = view !== 'tunnels';
  $('filters').hidden = view !== 'activity';
  $('log-title').textContent = view === 'activity' ? 'Activity' : 'Recent activity';
  if (view !== 'activity') paused = false;
  renderEvents();
  window.scrollTo(0, 0);
}
document.querySelectorAll('nav button').forEach(b => b.onclick = () => navigate(b.dataset.view));
$('all').onclick = () => navigate('activity');

function bytes(n) {
  const i = Math.min(4, Math.floor(Math.log2(Math.max(n, 1)) / 10));
  const amount = n / 1024 ** i;
  return Number(amount.toFixed(i && amount < 10 ? 1 : 0)) + ' ' + ['B','KB','MB','GB','TB'][i];
}
let previous, samples = [];
function traffic() {
  const now = performance.now();
  const counters = new Map(rules.map(r => [r.id, r.stats]));
  if (previous) {
    const seconds = (now - previous.time) / 1000;
    if (seconds < 1) return;
    const rate = key => rules.reduce((sum, r) => {
      const last = previous.counters.get(r.id);
      return sum + (last ? Math.max(0, r.stats[key] - last[key]) : 0);
    }, 0) / seconds;
    const point = {time: now, rx: rate('bytes_in'), tx: rate('bytes_out')};
    samples.push(point);
    samples = samples.filter(p => now - p.time <= 60000);
    $('in').textContent = bytes(point.rx) + '/s';
    $('out').textContent = bytes(point.tx) + '/s';
  } else samples = [{time: now, rx: 0, tx: 0}];
  previous = {time: now, counters};
  const peak = Math.max(1, ...samples.map(p => Math.max(p.rx, p.tx)));
  for (const key of ['rx','tx']) {
    const line = samples.map(p => [600 - (now - p.time) / 100, 62 - p[key] / peak * 57].join(',')).join(' L');
    $(key).setAttribute('d', 'M' + line);
    if (key === 'rx') $('area').setAttribute('d', 'M' + line + ' V62 H' + (600 - (now - samples[0].time) / 100) + ' Z');
  }
}

function renderNode() {
  const s = statusInfo;
  $('workspace').hidden = false;
  $('gate').hidden = true;
  document.querySelector('nav').hidden = false;
  $('save').hidden = !s.profile.can_save;
  $('host').textContent = s.self?.name || s.hostname;
  $('profile').textContent = [s.profile.active || 'Unsaved session', s.private ? 'Relay only' : ''].filter(Boolean).join(' · ');
  const ip = s.self?.tailscale_ips?.[0];
  $('copy').hidden = !ip;
  $('copy').replaceChildren(ip || '', icon('copy'));
  const connected = !offline && s.state === 'running';
  $('connection').textContent = connected ? 'Connected' : offline ? 'Offline' : 'Reconnecting…';
  $('connection').classList.toggle('offline', !connected);
  const warning = offline ? 'Connection lost. Showing the last update while taildock reconnects.' :
    [connected ? '' : 'Waiting for the network. Enabled tunnels will reconnect automatically.', s.warning, s.exit_node?.warning, ...(s.health || [])].filter(Boolean).join(' ');
  $('warning').textContent = warning;
  $('warning').hidden = !warning;
  const choices = new Map([['','None'],['auto:any','Automatic']]);
  for (const p of peers) if (p.exit_node_option) choices.set(p.ip, p.name || p.dns || p.ip);
  let selected = s.exit_node?.target || '';
  if (selected && !choices.has(selected)) {
    selected = s.exit_node.peer_ip || selected;
    if (!choices.has(selected)) choices.set(selected, s.exit_node.peer_name || selected);
  }
  const signature = JSON.stringify([...choices]);
  if ($('exit').dataset.choices !== signature) {
    $('exit').replaceChildren(...Array.from(choices, ([id,name]) => new Option(name,id)));
    $('exit').dataset.choices = signature;
  }
  $('exit').value = selected;
  $('count').textContent = s.tunnels.running + ' running';
}
$('copy').onclick = async () => {
  const ip = statusInfo.self.tailscale_ips[0];
  try { await navigator.clipboard.writeText(ip); toast('IP address copied'); }
  catch { toast('Node IP · ' + ip); }
};
$('exit').onchange = () => mutate('exit-node','PUT',{target:$('exit').value},'Exit node updated');

// Keep focused controls alive across polls. Replace a row only when its data changes.
function rows(parent, items, draw, empty) {
  const list = $(parent);
  if (!items.length) {
    list.replaceChildren(el('div','empty',...empty));
    return;
  }
  const existing = new Map(Array.from(list.children, row => [row.dataset.key, row]));
  items.forEach((item, i) => {
    const [key, value] = item;
    const version = JSON.stringify(value);
    let row = existing.get(key);
    existing.delete(key);
    if (row?.dataset.version !== version) {
      const focus = row ? [...row.querySelectorAll('button')].indexOf(document.activeElement) : -1;
      const next = draw(value);
      next.dataset.key = key;
      next.dataset.version = version;
      if (row) row.replaceWith(next);
      row = next;
      if (focus >= 0) row.querySelectorAll('button')[focus]?.focus({preventScroll:true});
    }
    if (list.children[i] !== row) list.insertBefore(row, list.children[i] || null);
  });
  existing.forEach(row => row.remove());
}
function tunnel(r) {
  const on = r.state === 'running';
  const type = {http:'HTTP',tcp:'TCP',proxy:'Proxy',expose:r.tls ? 'Share TLS' : 'Share'}[r.type];
  const address = r.type === 'expose' ? 'Tailnet :' + r.remote_port : r.bound_addr || r.listen_addr;
  const destination = r.type === 'proxy' ? 'HTTP + SOCKS5' : r.target;
  const toggle = el('button','switch',el('span',''));
  toggle.setAttribute('role','switch');
  toggle.setAttribute('aria-checked',String(on));
  toggle.title = (on ? 'Stop ' : 'Start ') + type + ' on ' + address;
  toggle.setAttribute('aria-label',toggle.title);
  toggle.onclick = () => mutate('tunnels/' + r.id + (on ? '/stop' : '/start'),'POST');
  const stats = r.stats;
  const note = stats.active_conns + ' active' + (stats.error_count ? ' · ' + stats.error_count + ' errors' : '');
  const row = el('div','tunnel',
    el('div','protocol',el('span','glyph ' + r.type,icon(r.type)),el('div','',type,el('span','secondary',r.id))),
    el('div','addr',address,el('span','secondary',on ? (r.proxy_auth_enabled ? 'Authenticated' : 'Running') : 'Stopped')),
    el('div','addr address',icon('arrow'),el('span','',destination)),
    el('div','usage',bytes(stats.bytes_in + stats.bytes_out),el('span','secondary',note)),
    el('div','row-actions',toggle,button('Edit ' + type + ' on ' + address,'edit',() => editor(r),true))
  );
  if (r.type === 'proxy' && r.pac) {
    const {enabled, reason} = r.pac;
    const text = r.pac.restore_pending ? 'Could not restore proxy settings. Retry before quitting.' :
      enabled ? 'On for this session. Turn off before changing this proxy.' :
      reason || 'Route tailnet sites through this proxy in compatible apps.';
    const routing = el('div','routing',el('div','',el('strong','','Automatic browser routing'),el('span','secondary',text)));
    if (enabled || !reason) {
      const action = el('button','',r.pac.restore_pending ? 'Retry restore' : enabled ? 'Turn off' : 'Set up');
      action.setAttribute('aria-label',action.textContent + ' automatic browser routing');
      action.onclick = () => enabled ? disableRouting() : showDialog('pac','Turn on automatic routing?', 'Turn on',
        'This replaces your account’s proxy settings for this session. Apps that use them will send *.ts.net and 100.64.0.0/10 through taildock. All other addresses connect directly, even if you normally use a proxy. Turn it off or quit taildock to restore your settings.');
      routing.append(action);
    }
    if (enabled) row.querySelector('.row-actions').inert = true;
    row.append(routing);
  }
  const warning = [r.last_error,...(r.warnings || [])].filter(Boolean).join(' ');
  if (warning) row.append(el('div','row-note',warning));
  return row;
}
function peer([p, result]) {
  const name = p.name || p.dns || p.ip;
  const path = !p.online && !p.active ? 'Offline' : p.direct_addr ? 'Direct' : p.connection;
  const measured = result && path !== 'Offline';
  const ping = button('Ping','activity',async () => {
    pings.set(p.ip,{pending:true});
    renderPeers();
    try {
      const data = await api('peers/ping','POST',{target:p.ip});
      const reply = data.replies.filter(r => !r.timed_out).at(-1);
      pings.set(p.ip,{time:Date.now(),latency:Number(reply.latency_ms.toFixed(2)) + ' ms', path:reply.direct ? 'Direct' : reply.via});
    } catch (e) { pings.set(p.ip,{time:Date.now(),latency:'No reply'}); toast(e.message); }
    renderPeers();
  });
  ping.disabled = result?.pending || !p.ip || offline;
  const add = button('Tunnel','plus',() => editor(null,p));
  add.disabled = !p.ip || offline;
  return el('div','peer',
    el('div','',el('div','peer-name' + (p.online || p.active ? ' online' : ''),name),
      el('span','secondary',[p.os, p.shared && 'Shared', p.exit_node_option && 'Exit node'].filter(Boolean).join(' · '))),
    el('span','addr',p.ip),el('span','',measured && result.path || path),
    el('span','latency',result?.pending ? 'Pinging…' : measured ? result.latency : '—'),el('div','row-actions',ping,add));
}
function renderPeers() {
  for (const [ip, result] of pings) {
    if (Date.now() - result.time >= 60000) pings.delete(ip);
  }
  const query = $('search').value.trim().toLowerCase();
  const visible = peers.filter(p => [p.name,p.dns,p.os,p.ip].join(' ').toLowerCase().includes(query));
  rows('devices',visible.map(p => [p.id || p.ip || p.dns,[p,pings.get(p.ip),offline]]),peer,[query ? 'No matching peers.' : 'No peers on this tailnet.']);
}
$('search').oninput = renderPeers;
function renderEvents() {
  $('pause').textContent = paused ? 'Resume' : 'Pause';
  const filter = view === 'activity' && $('filter').value;
  const visible = events.filter(e => !filter || e.category === filter).slice(view === 'activity' ? -256 : -4).reverse();
  rows('events',visible.map(e => [String(e.seq),e]), e => {
    const label = {traffic:'Traffic',error:'Error',lifecycle:'System'}[e.category];
    const time = new Date(e.timestamp).toLocaleTimeString([], {hour12:false});
    return el('div','event',el('time','',time),el('strong',e.category + '-kind',label + (e.tunnel_id ? ' · ' + e.tunnel_id : '')),el('span',e.level,e.message));
  },['No events to show.']);
}
$('pause').onclick = () => { paused = !paused; renderEvents(); if (!paused) refresh(); };
$('filter').onchange = renderEvents;

function controls() {
  const locked = offline || saving;
  for (const b of document.querySelectorAll('#exit,#add,#save,#rules button,#submit,#remove')) b.disabled = locked;
  $('gate-routing').disabled = saving;
  $('devices').inert = locked;
  $('cancel').disabled = $('close').disabled = saving;
}
async function refresh() {
  if (expired || saving) return;
  clearTimeout(timer);
  const current = ++generation;
  try {
    const s = await api('status');
    if (current !== generation) return;
    $('gate-routing').hidden = !s.pac?.enabled;

    if (s.state === 'needs_machine_auth') {
      gate('Waiting for approval', 'Ask your tailnet administrator to approve ' + s.hostname + '. This page will update automatically.');
      return;
    }
    if (!s.ready || s.state === 'needs_login') {
      const login = s.state === 'needs_login' || s.auth_url;
      gate(login ? 'Sign in to Tailscale' : 'Connecting…',
        s.auth_url ? 'Connect ' + s.hostname + ' to your tailnet. This page will update automatically.' :
          login ? 'Waiting for the sign-in link. Check your internet connection.' : 'Waiting for ' + s.hostname + ' to connect. Retrying automatically.', s.auth_url);
      return;
    }
    const [t, p, log] = await Promise.all([api('tunnels'),api('peers'),paused ? null : api('events')]);
    if (current !== generation) return;
    statusInfo = s;
    rules = t.tunnels || [];
    peers = p.peers || [];
    offline = false;
    if (!paused && log) events = log.events;
    renderNode();
    traffic();
    rows('rules',rules.map(r => [r.id,r.type === 'proxy' ? {...r,pac:s.pac} : r]),tunnel,[el('b','','No tunnels yet'),'Choose New tunnel to forward a service or set up a proxy.']);
    renderPeers();
    renderEvents();
    controls();
  } catch (e) {
    if (expired || current !== generation) return;
    offline = true;
    previous = null;
    $('in').textContent = $('out').textContent = '—';
    if ($('workspace').hidden) gate('Waiting for taildock', 'Check that the process is running. Retrying automatically.');
    else { renderNode(); controls(); }
  } finally {
    if (!expired && current === generation) timer = setTimeout(refresh, document.hidden ? 10000 : 2000);
  }
}
async function mutate(path,method,body,message) {
  if (saving || (offline && !(path === 'pac' && body.enabled === false))) return;
  saving = true;
  generation++;
  controls();
  $('error').hidden = true;
  try {
    const result = await api(path,method,body);
    if ($('dialog').open) $('dialog').close();
    if (path === 'tunnels') navigate('tunnels');
    if (message) toast(message);
    if (result.warning) toast(result.warning);
  } catch (e) {
    if ($('dialog').open) {
      $('error').textContent = e.message;
      $('error').hidden = false;
    } else toast(e.message);
  } finally {
    saving = false;
    controls();
    refresh();
  }
}

let mode, editing, peerHost;
function showDialog(action, title, submit, detail = '') {
  mode = action;
  $('title').textContent = title;
  $('submit').textContent = submit;
  $('submit').classList.toggle('danger',action === 'delete');
  $('editor').hidden = action !== 'edit';
  $('name-field').hidden = action !== 'save';
  $('name').required = action === 'save';
  $('remove').hidden = action !== 'edit' || !editing;
  $('detail').textContent = detail;
  $('detail').hidden = !detail;
  $('error').hidden = true;
  for (const input of $('editor').querySelectorAll('input')) input.disabled = action !== 'edit';
  if (!$('dialog').open) $('dialog').showModal();
  if (action === 'save') $('name').select();
  else if (action === 'edit') $(editing ? 'address' : 'type').focus();
  else $('cancel').focus();
}
function editor(rule, peer) {
  editing = rule;
  peerHost = peer ? (peer.ip.includes(':') ? '[' + peer.ip + ']' : peer.ip) : '';
  $('form').reset();
  $('type').value = rule?.type || 'http';
  $('type').disabled = Boolean(rule);
  $('address').value = rule?.remote_port || rule?.listen_addr || '';
  $('target').value = rule?.target || (peerHost ? 'http://' + peerHost : '');
  $('tls').checked = Boolean(rule?.tls);
  $('preserve').checked = rule ? Boolean(rule.preserve_host) : statusInfo.preserve_host;
  $('rewrite').checked = rule ? Boolean(rule.rewrite_origin) : statusInfo.rewrite_origin;
  $('authenticate').checked = Boolean(rule?.proxy_auth_enabled);
  $('user').value = rule?.proxy_user || '';
  $('password').placeholder = rule?.proxy_auth_enabled ? 'Leave blank to keep the password' : '';
  showDialog('edit',rule ? 'Edit tunnel' : 'New tunnel',rule ? 'Apply changes' : 'Create tunnel',
    rule?.state === 'running' ? 'Applying changes restarts this tunnel and closes its current connections.' : '');
  fields();
}
function fields() {
  const type = $('type').value;
  const share = type === 'expose', proxy = type === 'proxy';
  $('address-label').textContent = share ? 'Tailnet port' : 'Listen address or port';
  $('address').placeholder = {http:'8080',tcp:'2222',proxy:'1055',expose:'443'}[type];
  $('destination').hidden = proxy;
  $('target').required = !proxy;
  $('target').placeholder = {http:'http://workstation:3000',tcp:'workstation:22',expose:'127.0.0.1:3000'}[type] || '';
  $('headers').hidden = type !== 'http';
  $('tls-field').hidden = !share;
  $('auth').hidden = !proxy;
  const auth = proxy && $('authenticate').checked;
  $('credentials').hidden = !auth;
  $('user').required = auth;
  $('password').required = auth && !editing?.proxy_auth_enabled;
  $('hint').textContent = share ? 'The local service sees a connection from this device. TLS requires MagicDNS and HTTPS certificates.' :
    'A port alone listens on 127.0.0.1.' + (proxy ? ' This port accepts both HTTP and SOCKS5.' : '');
  const addr = $('address').value.trim();
  const warn = addr && !/^(?:(?:localhost|127(?:\.\d+){3}|\[::1\])?:)?\d+$/i.test(addr);
  $('exposure').hidden = !share && !warn;
  $('exposure').textContent = share ? 'Authorized tailnet peers will be able to reach this service. Check its access controls first.' :
    'This address may expose the listener to other devices on your network.';
}
$('type').onchange = () => {
  $('address').value = '';
  const prefix = {http:'http://',tcp:''}[$('type').value];
  $('target').value = peerHost && prefix !== undefined ? prefix + peerHost : '';
  fields();
};
$('authenticate').onchange = $('address').oninput = fields;
$('add').onclick = () => editor(null);
$('save').onclick = () => {
  $('name').value = statusInfo.profile.active;
  showDialog('save','Save profile','Save profile',
    'Save running tunnels and the exit node to the active profile or enter a new name. Stopped tunnels are omitted. Proxy credentials are stored in plaintext. All running HTTP tunnels must use the same Host and Origin settings.');
};
$('remove').onclick = () => showDialog('delete','Delete tunnel?','Delete tunnel',
  'Remove ' + editing.listen_addr + ' from this session and close any active connections. Saved profiles remain unchanged until you save.');
$('close').onclick = $('cancel').onclick = () => $('dialog').close();
$('dialog').oncancel = e => { if (saving) e.preventDefault(); };
$('dialog').onclose = () => { $('password').value = ''; editing = null; };
$('form').onsubmit = e => {
  e.preventDefault();
  if (mode === 'pac') return mutate('pac','PUT',{enabled:true},'Automatic routing is on for this session');
  if (mode === 'delete') return mutate('tunnels/' + editing.id,'DELETE',undefined,'Tunnel deleted');
  if (mode === 'save') return mutate('profiles/save','POST',{profile:$('name').value},'Profile saved');
  const type = $('type').value;
  const address = $('address').value.trim();
  if (!address || (type !== 'proxy' && !$('target').value.trim())) {
    $('error').textContent = 'Enter a listener and a destination for this tunnel.';
    $('error').hidden = false;
    return;
  }
  const body = {type};
  if (type === 'expose') {
    body.remote_port = address;
    body.tls = $('tls').checked;
  } else body.listen_addr = address;
  if (type === 'http') {
    body.preserve_host = $('preserve').checked;
    body.rewrite_origin = $('rewrite').checked;
  }
  if (type === 'proxy') {
    if ($('authenticate').checked) {
      body.proxy_user = $('user').value;
      if ($('password').value) body.proxy_pass = $('password').value;
    } else body.clear_proxy_auth = true;
  } else body.target = $('target').value.trim();
  return editing ? mutate('tunnels/' + editing.id,'PUT',body,'Tunnel updated') : mutate('tunnels','POST',body,'Tunnel created');
};

function disableRouting() {
  return mutate('pac','PUT',{enabled:false},'Automatic routing is off');
}
$('gate-routing').onclick = disableRouting;

if (token) refresh();
else gate('Open your dashboard link', 'Reopen the dashboard from the tray or use the full private link printed by taildock.');
