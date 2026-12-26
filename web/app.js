/* Argus dashboard — vanilla JS, no framework. All dynamic text goes through textContent (XSS-safe). */
'use strict';

// ---------------------------------------------------------------- helpers
const $ = (s, r = document) => r.querySelector(s);
function h(tag, attrs, ...kids) {
  const el = document.createElement(tag);
  if (attrs) for (const [k, v] of Object.entries(attrs)) {
    if (v == null || v === false) continue;
    if (k === 'class') el.className = v;
    else if (k.startsWith('on')) el.addEventListener(k.slice(2), v);
    else if (k === 'style') Object.assign(el.style, v);
    else if (k === 'checked' || k === 'value' || k === 'disabled' || k === 'selected') el[k] = v;
    else el.setAttribute(k, v === true ? '' : v);
  }
  for (const k of kids.flat(Infinity)) if (k != null && k !== false) el.append(k instanceof Node ? k : String(k));
  return el;
}
const state = { me: null, ov: null, route: '', timers: [], cleanup: [] };

async function api(method, path, body) {
  const opt = { method, headers: {}, credentials: 'same-origin' };
  if (state.me && state.me.csrf) opt.headers['X-Argus-CSRF'] = state.me.csrf;
  if (body !== undefined) { opt.headers['Content-Type'] = 'application/json'; opt.body = JSON.stringify(body); }
  const r = await fetch(path, opt);
  let j = null;
  try { j = await r.json(); } catch (e) { /* empty */ }
  if (!r.ok) throw new Error((j && j.error) || ('HTTP ' + r.status));
  return j;
}
function toast(msg, err) {
  const t = h('div', { class: 'toast' + (err ? ' err' : '') }, msg);
  document.body.append(t);
  setTimeout(() => t.remove(), err ? 6000 : 3000);
}
const fmtBytes = (b, d = 1) => {
  if (!b && b !== 0) return '-';
  const u = ['B', 'KB', 'MB', 'GB', 'TB', 'PB']; let i = 0; b = +b;
  while (b >= 1024 && i < u.length - 1) { b /= 1024; i++; }
  return b.toFixed(i ? d : 0) + ' ' + u[i];
};
const fmtSpeed = b => fmtBytes(b) + '/s';
const fmtDur = s => {
  if (!s || s < 0) return '-';
  const d = Math.floor(s / 86400), hh = Math.floor(s % 86400 / 3600), m = Math.floor(s % 3600 / 60);
  return d ? `${d}天 ${hh}时` : hh ? `${hh}时 ${m}分` : `${m}分`;
};
const pct = (a, b) => b ? Math.min(100, 100 * a / b) : 0;
// os-release ID (or the agent's NAS / hypervisor detection) -> [icon, display name]
const OS = {
  debian: ['debian', 'Debian'], ubuntu: ['ubuntu', 'Ubuntu'], centos: ['centos', 'CentOS'], rocky: ['rockylinux', 'Rocky Linux'], almalinux: ['almalinux', 'AlmaLinux'],
  fedora: ['fedora', 'Fedora'], rhel: ['redhat', 'RHEL'], arch: ['archlinux', 'Arch Linux'], alpine: ['alpinelinux', 'Alpine'], opensuse: ['opensuse', 'openSUSE'],
  'opensuse-leap': ['opensuse', 'openSUSE Leap'], 'opensuse-tumbleweed': ['opensuse', 'openSUSE TW'], sles: ['suse', 'SLES'], gentoo: ['gentoo', 'Gentoo'],
  linuxmint: ['linuxmint', 'Linux Mint'], kali: ['kalilinux', 'Kali'], manjaro: ['manjaro', 'Manjaro'], nixos: ['nixos', 'NixOS'], ol: ['oracle', 'Oracle Linux'],
  amzn: ['amazonwebservices', 'Amazon Linux'], raspbian: ['raspberrypi', 'Raspberry Pi OS'], deepin: ['deepin', 'Deepin'], elementary: ['elementary', 'elementary OS'],
  pop: ['popos', 'Pop!_OS'], void: ['voidlinux', 'Void'], zorin: ['zorin', 'Zorin OS'], endeavouros: ['endeavouros', 'EndeavourOS'], slackware: ['slackware', 'Slackware'],
  mx: ['mxlinux', 'MX Linux'], alinux: ['alibabacloud', 'Alibaba Cloud Linux'], freebsd: ['freebsd', 'FreeBSD'], openbsd: ['openbsd', 'OpenBSD'], netbsd: ['netbsd', 'NetBSD'],
  android: ['android', 'Android'], windows: ['windows', 'Windows'], darwin: ['apple', 'macOS'], macos: ['apple', 'macOS'], asahi: ['asahilinux', 'Asahi'],
  proxmox: ['proxmox', 'Proxmox VE'], openwrt: ['openwrt', 'OpenWrt'], istoreos: ['openwrt', 'iStoreOS'], immortalwrt: ['openwrt', 'ImmortalWrt'],
  dsm: ['synology', 'Synology DSM'], qts: ['qnap', 'QNAP QTS'], quts: ['qnap', 'QNAP QuTS hero'], truenas: ['truenas', 'TrueNAS'], unraid: ['unraid', 'Unraid'],
  openmediavault: ['openmediavault', 'OpenMediaVault'], fnos: ['linux', '飞牛 fnOS'], openeuler: ['linux', 'openEuler'], anolis: ['linux', 'Anolis OS'],
  kylin: ['linux', '麒麟 Kylin'], uos: ['linux', 'UOS'], opencloudos: ['linux', 'OpenCloudOS'], tencentos: ['linux', 'TencentOS'], armbian: ['linux', 'Armbian'],
};
let osIcons = null;
const osIconsReady = fetch('/static/vendor/os-icons.json').then(r => r.json()).then(j => { osIcons = j; }).catch(() => { osIcons = {}; });
const osName = ho => { const id = (ho && ho.os || '').toLowerCase(); return id ? ((OS[id] || [, id.charAt(0).toUpperCase() + id.slice(1)])[1] + (ho.os_version ? ' ' + ho.os_version : '')) : ''; };
function osIcon(ho, size = 14) {
  const id = (ho && ho.os || '').toLowerCase();
  const slug = (OS[id] || ['linux'])[0];
  const ic = osIcons && (osIcons[slug] || osIcons.linux);
  const el = h('span', { class: 'osi', title: osName(ho) || '未知系统' });
  if (!ic) return el;
  const ns = 'http://www.w3.org/2000/svg', svg = document.createElementNS(ns, 'svg'), path = document.createElementNS(ns, 'path');
  svg.setAttribute('viewBox', '0 0 24 24'); svg.setAttribute('width', size); svg.setAttribute('height', size);
  path.setAttribute('d', ic[1]); path.setAttribute('fill', '#' + ic[0]); svg.append(path); el.append(svg);
  return el;
}
// Windows has no country-flag emoji glyphs; there only, load a flags-only font (Twemoji Country Flags, CC-BY 4.0, bundled).
if (/Windows/.test(navigator.userAgent)) {
  const st = document.createElement('style');
  st.textContent = '@font-face{font-family:"Twemoji Country Flags";font-display:swap;src:url("/static/vendor/TwemojiCountryFlags.woff2") format("woff2");' +
    'unicode-range:U+1F1E6-1F1FF,U+1F3F4,U+E0062-E0063,U+E0065,U+E0067,U+E006C,U+E006E,U+E0073-E0074,U+E0077,U+E007F}' +
    'body,select,option,input,button,textarea{font-family:"Twemoji Country Flags",-apple-system,BlinkMacSystemFont,"Segoe UI","PingFang SC","Hiragino Sans GB","Microsoft YaHei",sans-serif}';
  document.head.appendChild(st);
}
const flag = cc => (cc && /^[a-z]{2}$/.test(cc)) ? String.fromCodePoint(...[...cc.toUpperCase()].map(c => 127397 + c.charCodeAt(0))) : '🌐';
const latCls = (ms, loss) => (loss >= 1 || !ms) ? 'lat-x' : ms < 80 ? 'lat-g' : ms < 200 ? 'lat-y' : 'lat-r';
const cycleName = { month: '月付', quarter: '季付', halfyear: '半年付', year: '年付', '2year': '两年付', '3year': '三年付', once: '一次性', free: '免费', '': '' };
const ago = t => { if (!t) return '从未'; const s = Date.now() / 1000 - t; return s < 60 ? '刚刚' : s < 3600 ? Math.floor(s / 60) + ' 分钟前' : s < 86400 ? Math.floor(s / 3600) + ' 小时前' : Math.floor(s / 86400) + ' 天前'; };
const statusOf = s => s.online ? 'on' : (s.last_seen ? 'off' : 'unk');

function every(ms, fn) { fn(); const id = setInterval(() => { if (!document.hidden) fn(); }, ms); state.timers.push(id); }
function clearPage() {
  state.timers.forEach(clearInterval); state.timers = [];
  state.cleanup.forEach(f => { try { f(); } catch (e) { /* ignore */ } }); state.cleanup = [];
  hideTip();
}

// tooltip
const tipEl = () => $('#tooltip');
function showTip(x, y, content) {
  const t = tipEl(); t.replaceChildren(content); t.classList.remove('hidden');
  const r = t.getBoundingClientRect();
  t.style.left = Math.min(x + 14, innerWidth - r.width - 8) + 'px';
  t.style.top = Math.min(y + 14, innerHeight - r.height - 8) + 'px';
}
function hideTip() { tipEl().classList.add('hidden'); }

// modal
function modal(title, body, buttons) {
  const root = $('#modal-root');
  const close = () => root.replaceChildren();
  const bg = h('div', { class: 'modal-bg', onmousedown: e => { if (e.target === bg) close(); } },
    h('div', { class: 'modal' }, h('h2', null, title), body,
      h('div', { class: 'foot' }, (buttons || []).map(b => h('button', { class: 'btn ' + (b.cls || ''), onclick: () => b.fn(close) }, b.label)),
        h('button', { class: 'btn', onclick: close }, buttons && buttons.length ? '取消' : '关闭'))));
  root.replaceChildren(bg);
  return close;
}
function copyBox(text) {
  const b = h('button', { class: 'btn sm', onclick: async () => { await navigator.clipboard.writeText(text); b.textContent = '已复制'; setTimeout(() => b.textContent = '复制', 1500); } }, '复制');
  return h('div', { class: 'codebox mono' }, text, b);
}
const sw = (checked, onchange, disabled) => h('label', { class: 'switch' }, h('input', { type: 'checkbox', checked, disabled, onchange }), h('span'));

// ---------------------------------------------------------------- router
const routes = [];
function route(re, fn) { routes.push([re, fn]); }
async function render() {
  clearPage();
  const hash = location.hash.slice(1) || '/';
  for (const a of document.querySelectorAll('#nav a')) {
    const r = a.dataset.r;
    a.classList.toggle('on', (r === 'home' && (hash === '/' || hash.startsWith('/server'))) || (r !== 'home' && hash.startsWith('/' + r)));
  }
  for (const [re, fn] of routes) {
    const m = hash.match(re);
    if (m) { try { await fn(...m.slice(1)); } catch (e) { $('#app').replaceChildren(h('div', { class: 'loading' }, '出错了：' + e.message)); } return; }
  }
  location.hash = '#/';
}
addEventListener('hashchange', render);

async function loadMe() {
  state.me = await api('GET', '/api/me');
  document.body.classList.toggle('is-admin', !!state.me.admin);
  $('#brand-title').textContent = state.me.title || 'Argus';
  document.title = state.me.title || 'Argus';
  const box = $('#userbox');
  if (state.me.admin) {
    box.replaceChildren(h('span', null, '👤 ' + state.me.login),
      h('button', { class: 'btn sm', onclick: async () => { await api('POST', '/api/logout', {}); location.hash = '#/'; location.reload(); } }, '退出'));
  } else if (state.me.setup) {
    box.replaceChildren(h('a', { class: 'btn sm pri', href: '#/setup' }, '初始化管理员'));
  } else {
    box.replaceChildren(h('a', { class: 'btn sm', href: '/auth/github/login' }, 'GitHub 登录'));
  }
}

// ---------------------------------------------------------------- globe
let worldData = null;
// 110m world map + small countries/territories it lacks (Singapore, Hong Kong, Macao, Malta, ...)
// taken from the 50m map, keyed by ISO 3166 numeric id; plus an alpha-2 -> numeric table.
async function loadWorld() {
  if (!worldData) {
    const get = u => fetch('/static/vendor/' + u).then(r => r.json());
    const [topo, extra, iso] = await Promise.all([get('countries-110m.json'), get('countries-extra.json'), get('iso-a2.json')]);
    const feats = topojson.feature(topo, topo.objects.countries).features.concat(extra.features);
    const byId = new Map();
    for (const f of feats) if (f.id) {
      f.small = extra.features.includes(f);
      f.centroid = d3.geoCentroid(f);
      byId.set(f.id, f);
    }
    worldData = { land: topojson.feature(topo, topo.objects.countries), borders: topojson.mesh(topo, topo.objects.countries, (a, b) => a !== b), byId, iso };
  }
  return worldData;
}
const regionName = (() => { let dn = null; try { dn = new Intl.DisplayNames(['zh-CN'], { type: 'region' }); } catch (e) {} return cc => { try { return (dn && cc && dn.of(cc.toUpperCase())) || (cc || '').toUpperCase(); } catch (e) { return (cc || '').toUpperCase(); } }; })();

function createGlobe(container, onPick) {
  const canvas = h('canvas');
  container.append(canvas, h('div', { class: 'globe-hint' }, '拖动旋转 · 滚轮缩放 · 点击国家或节点查看详情'),
    h('div', { class: 'globe-legend' }, h('span', null, h('i', { class: 'lit on' }), '有节点在线'), h('span', null, h('i', { class: 'lit off' }), '节点全部离线'), h('span', null, h('i', { class: 'dot unk' }), '未接入')));
  const ctx = canvas.getContext('2d');
  const proj = d3.geoOrthographic().clipAngle(90).precision(0.6);
  const path = d3.geoPath(proj, ctx);
  const grat = d3.geoGraticule10();
  let world = null, points = [], lit = [], zoom = 1, W = 0, H = 0, dpr = 1, pending = null;
  let rot = [-60, -25, 0], dragging = false, lastInteract = 0, hover = null, alive = true, lastFrame = 0;
  loadWorld().then(w => { world = w; if (pending) api.setServers(pending); });

  function resize() {
    const r = canvas.getBoundingClientRect(); dpr = Math.min(devicePixelRatio || 1, 2);
    W = r.width; H = r.height; canvas.width = W * dpr; canvas.height = H * dpr;
  }
  resize();
  const ro = new ResizeObserver(resize); ro.observe(canvas);

  function project(p) {
    const vis = d3.geoDistance([p.lon, p.lat], [-rot[0], -rot[1]]) < Math.PI / 2 - 0.02;
    const xy = proj([p.lon, p.lat]);
    return vis && xy ? xy : null;
  }

  function draw(ts) {
    if (!alive) return;
    requestAnimationFrame(draw);
    if (document.hidden || ts - lastFrame < 33) return; // ~30 fps cap
    lastFrame = ts;
    if (!dragging && ts - lastInteract > 2500) rot[0] += 0.12;
    const R = Math.min(W, H) * 0.42 * zoom;
    proj.scale(R).translate([W / 2, H / 2]).rotate(rot);
    ctx.setTransform(dpr, 0, 0, dpr, 0, 0);
    ctx.clearRect(0, 0, W, H);
    // atmosphere glow
    const g = ctx.createRadialGradient(W / 2, H / 2, R * 0.9, W / 2, H / 2, R * 1.25);
    g.addColorStop(0, 'rgba(56,189,248,0.18)'); g.addColorStop(1, 'rgba(56,189,248,0)');
    ctx.fillStyle = g; ctx.beginPath(); ctx.arc(W / 2, H / 2, R * 1.25, 0, 2 * Math.PI); ctx.fill();
    // ocean
    const og = ctx.createRadialGradient(W / 2 - R * 0.35, H / 2 - R * 0.35, R * 0.1, W / 2, H / 2, R);
    og.addColorStop(0, '#12305a'); og.addColorStop(1, '#081429');
    ctx.fillStyle = og; ctx.beginPath(); path({ type: 'Sphere' }); ctx.fill();
    ctx.beginPath(); path(grat); ctx.strokeStyle = 'rgba(148,163,184,0.08)'; ctx.lineWidth = 0.7; ctx.stroke();
    if (world) {
      ctx.beginPath(); path(world.land); ctx.fillStyle = '#1d3b63'; ctx.fill();
      ctx.beginPath(); path(world.borders); ctx.strokeStyle = 'rgba(125,211,252,0.18)'; ctx.lineWidth = 0.6; ctx.stroke();
      // countries / regions with at least one node light up
      const breath = 0.8 + 0.2 * Math.sin(ts / 700);
      for (const c of lit) {
        const col = c.status === 'on' ? '56,189,248' : c.status === 'off' ? '239,68,68' : '100,116,139';
        const hot = hover === c;
        ctx.beginPath(); path(c.f);
        ctx.fillStyle = `rgba(${col},${(hot ? 0.75 : 0.5) * breath})`; ctx.shadowColor = `rgb(${col})`; ctx.shadowBlur = hot ? 18 : 12; ctx.fill(); ctx.shadowBlur = 0;
        ctx.strokeStyle = `rgba(${col},0.95)`; ctx.lineWidth = hot ? 1.4 : 1; ctx.stroke();
        // tiny places (Singapore, Hong Kong, Macao...) get a halo so they stay visible
        const xy = project({ lon: c.f.centroid[0], lat: c.f.centroid[1] }); c.xy = xy;
        if (xy && (c.f.small || path.area(c.f) < 40)) {
          ctx.beginPath(); ctx.arc(xy[0], xy[1], 7 * Math.max(1, zoom * 0.7), 0, 2 * Math.PI);
          ctx.fillStyle = `rgba(${col},${0.35 * breath})`; ctx.shadowColor = `rgb(${col})`; ctx.shadowBlur = 14; ctx.fill(); ctx.shadowBlur = 0;
          ctx.strokeStyle = `rgba(${col},0.9)`; ctx.lineWidth = 1.2; ctx.stroke();
        }
      }
    }
    ctx.beginPath(); path({ type: 'Sphere' }); ctx.strokeStyle = 'rgba(56,189,248,0.35)'; ctx.lineWidth = 1; ctx.stroke();
    // links from online nodes to each other (subtle great-circle arcs)
    const on = points.filter(p => p.status === 'on');
    ctx.lineWidth = 0.8;
    for (let i = 1; i < on.length; i++) {
      ctx.beginPath(); path({ type: 'LineString', coordinates: [[on[0].lon, on[0].lat], [on[i].lon, on[i].lat]] });
      ctx.strokeStyle = 'rgba(56,189,248,0.13)'; ctx.stroke();
    }
    // markers
    const pulse = (ts / 1000) % 2 / 2;
    for (const p of points) {
      const xy = project(p); p.xy = xy;
      if (!xy) continue;
      const col = p.status === 'on' ? '226,248,255' : p.status === 'off' ? '252,165,165' : '148,163,184';
      if (p.status === 'on') {
        ctx.beginPath(); ctx.arc(xy[0], xy[1], 3 + pulse * 9, 0, 2 * Math.PI);
        ctx.strokeStyle = `rgba(${col},${0.6 * (1 - pulse)})`; ctx.lineWidth = 1.2; ctx.stroke();
      }
      ctx.beginPath(); ctx.arc(xy[0], xy[1], hover === p ? 5 : 3, 0, 2 * Math.PI);
      ctx.fillStyle = `rgb(${col})`; ctx.shadowColor = `rgb(${col})`; ctx.shadowBlur = 10; ctx.fill(); ctx.shadowBlur = 0;
      if (p.servers.length > 1) {
        ctx.font = '600 10px sans-serif'; ctx.fillStyle = '#e2e8f0'; ctx.fillText('×' + p.servers.length, xy[0] + 7, xy[1] - 6);
      }
    }
  }
  requestAnimationFrame(draw);

  function pick(ev) {
    const r = canvas.getBoundingClientRect(); const x = ev.clientX - r.left, y = ev.clientY - r.top;
    let best = null, bd = 12;
    for (const p of points) if (p.xy) { const d = Math.hypot(p.xy[0] - x, p.xy[1] - y); if (d < bd) { bd = d; best = p; } }
    if (best) return best;
    for (const c of lit) if (c.xy && (c.f.small || path.area(c.f) < 40) && Math.hypot(c.xy[0] - x, c.xy[1] - y) < 12) return c;
    const ll = proj.invert([x, y]);
    if (!ll || d3.geoDistance(ll, [-rot[0], -rot[1]]) > Math.PI / 2) return null;
    return lit.find(c => d3.geoContains(c.f, ll)) || null;
  }
  let start = null;
  canvas.addEventListener('pointerdown', e => { dragging = true; start = { x: e.clientX, y: e.clientY, r: rot.slice(), moved: false }; canvas.setPointerCapture(e.pointerId); canvas.classList.add('drag'); });
  canvas.addEventListener('pointermove', e => {
    lastInteract = performance.now();
    if (dragging && start) {
      const k = 0.25 / zoom, dx = e.clientX - start.x, dy = e.clientY - start.y;
      if (Math.abs(dx) + Math.abs(dy) > 3) start.moved = true;
      rot = [start.r[0] + dx * k, Math.max(-80, Math.min(80, start.r[1] - dy * k)), 0];
      return;
    }
    const p = pick(e); hover = p;
    if (p) showTip(e.clientX, e.clientY, globeTip(p)); else hideTip();
    canvas.style.cursor = p ? 'pointer' : '';
  });
  const end = e => {
    if (dragging && start && !start.moved) { const p = pick(e); if (p) onPick(p.servers[0]); }
    dragging = false; start = null; canvas.classList.remove('drag');
  };
  canvas.addEventListener('pointerup', end);
  canvas.addEventListener('pointerleave', () => { hover = null; hideTip(); });
  canvas.addEventListener('wheel', e => { e.preventDefault(); lastInteract = performance.now(); zoom = Math.max(0.7, Math.min(4, zoom * (e.deltaY < 0 ? 1.12 : 0.89))); }, { passive: false });

  function globeTip(p) {
    return h('div', null, p.cc ? h('div', { class: 'tt-t' }, flag(p.cc) + ' ' + regionName(p.cc) + ` · ${p.servers.length} 台`) : null, p.servers.map(s => h('div', null,
      h('div', { class: 'tt-t' }, h('span', { class: 'dot ' + statusOf(s) }), flag(s.country) + ' ' + s.name),
      h('div', { class: 'mute' }, s.location || ''),
      s.online && s.state ? h('div', null, `CPU ${s.state.cpu.toFixed(0)}% · 内存 ${pct(s.state.mem_used, s.host.mem_total).toFixed(0)}% · ↓${fmtSpeed(s.state.net_rx)} ↑${fmtSpeed(s.state.net_tx)}`) : h('div', { class: 'bad' }, s.last_seen ? '离线 · ' + ago(s.last_seen) : '未接入'),
      s.online ? h('div', { class: 'pingrow' }, pingChips(s)) : null)));
  }
  const api = {
    setServers(list) {
      pending = list;
      const byCc = new Map();
      for (const s of list) if (s.country) { if (!byCc.has(s.country)) byCc.set(s.country, []); byCc.get(s.country).push(s); }
      const status = ss => ss.some(s => s.online) ? 'on' : ss.some(s => s.last_seen) ? 'off' : 'unk';
      lit = [];
      if (world) for (const [cc, ss] of byCc) {
        const f = world.byId.get(world.iso[cc]);
        if (f) lit.push({ cc, f, servers: ss, status: status(ss) });
      }
      const groups = new Map();
      for (const s of list) {
        if (!s.lat && !s.lon) continue;
        const k = s.lat.toFixed(1) + ',' + s.lon.toFixed(1);
        if (!groups.has(k)) groups.set(k, { lat: s.lat, lon: s.lon, servers: [] });
        groups.get(k).servers.push(s);
      }
      points = [...groups.values()].map(g => ({ ...g, status: g.servers.some(s => s.online) ? (g.servers.every(s => s.online) ? 'on' : 'off') : (g.servers.some(s => s.last_seen) ? 'off' : 'unk') }));
    },
    focus(s) { rot = [-s.lon, -s.lat, 0]; lastInteract = performance.now() + 4000; },
    destroy() { alive = false; ro.disconnect(); },
  };
  return api;
}

// ---------------------------------------------------------------- small widgets
function bar(label, p, text) {
  const cls = p > 90 ? 'fill c' : p > 70 ? 'fill w' : 'fill';
  const f = h('div', { class: cls }); f.style.width = Math.max(0, Math.min(100, p)).toFixed(1) + '%';
  return h('div', { class: 'bar' }, h('span', { class: 'k' }, label), h('div', { class: 'track' }, f), h('span', { class: 'v' }, text));
}
function pingChips(s) {
  const ts = (state.ov && state.ov.targets) || [];
  return ts.map(t => {
    const r = s.ping && s.ping[t.id];
    const i = h('i'); i.style.background = t.color;
    const txt = !r ? '--' : r.loss >= 1 ? '超时' : r.ms.toFixed(0) + 'ms' + (r.loss > 0 ? ` ${(r.loss * 100).toFixed(0)}%丢` : '');
    return h('span', { class: 'pchip', title: t.name }, i, t.name + ' ', h('b', { class: latCls(r && r.ms, r ? r.loss : 1) }, txt));
  });
}
function billLine(s) {
  const b = s.billing || {};
  if (!b.cycle && !b.amount) return null;
  const left = b.days_left;
  const leftTxt = b.cycle === 'free' ? '免费' : b.end ? (left < 0 ? '已过期' : `剩 ${left} 天`) : '';
  return h('div', { class: 'bill' },
    h('span', null, '💳 ', [b.amount, cycleName[b.cycle]].filter(Boolean).join(' / ') || '-'),
    h('span', { class: left != null && left <= 7 && b.cycle !== 'free' ? 'warn' : '' }, b.end && b.cycle !== 'free' ? `${b.end} 到期 · ${leftTxt}` : leftTxt));
}

const modeName = { sum: '双向', out: '仅出站', in: '仅入站', max: '取较大' };
const trafText = t => `↓${fmtBytes(t.rx)} ↑${fmtBytes(t.tx)}`;
const trafPct = t => t.limit_gb ? t.used / (t.limit_gb * 1073741824) * 100 : 0;
const trafNote = t => `${t.start} 起 · ${t.next.slice(5)} 重置 · ${modeName[t.mode] || '双向'}计费` + (t.since ? ` · ${new Date(t.since * 1000).toLocaleDateString('zh-CN')} 开始统计` : '');

function serverCard(s) {
  const st = s.state || {}, ho = s.host || {};
  const online = s.online;
  return h('div', { class: 'panel card' + (online ? '' : ' offline'), onclick: () => { location.hash = '#/server/' + s.id; } },
    h('div', { class: 'card-h' },
      h('span', { class: 'flag' }, flag(s.country)),
      h('div', { style: { minWidth: 0, flex: 1 } }, h('div', { class: 'nm' }, s.name),
        h('div', { class: 'sub' }, ho.os ? [osIcon(ho, 12), ' '] : null, [osName(ho), s.location, ho.arch].filter(Boolean).join(' · '))),
      s.tag ? h('span', { class: 'tag' }, s.tag) : null,
      h('span', { class: 'dot ' + statusOf(s), title: online ? '在线' : '离线' })),
    online ? [
      h('div', { class: 'bars' },
        bar('CPU', st.cpu, `${st.cpu.toFixed(1)}% · ${ho.cpu_cores}核`),
        bar('内存', pct(st.mem_used, ho.mem_total), `${fmtBytes(st.mem_used)} / ${fmtBytes(ho.mem_total, 0)}`),
        bar('硬盘', pct(st.disk_used, st.disk_total), `${fmtBytes(st.disk_used, 0)} / ${fmtBytes(st.disk_total, 0)}`),
        s.traffic && s.traffic.limit_gb ? bar('流量', trafPct(s.traffic), `${fmtBytes(s.traffic.used, 0)} / ${s.traffic.limit_gb >= 1024 ? (s.traffic.limit_gb / 1024).toFixed(s.traffic.limit_gb % 1024 ? 1 : 0) + ' TB' : s.traffic.limit_gb + ' GB'}`) : null),
      h('div', { class: 'kv' },
        h('span', null, '网速 ', h('b', null, `↓${fmtSpeed(st.net_rx)} ↑${fmtSpeed(st.net_tx)}`)),
        h('span', { title: s.traffic ? trafNote(s.traffic) : '' }, '本月 ', h('b', null, s.traffic ? trafText(s.traffic) : '-')),
        h('span', null, '负载 ', h('b', null, `${st.load1.toFixed(2)} ${st.load5.toFixed(2)} ${st.load15.toFixed(2)}`)),
        h('span', null, '运行 ', h('b', null, fmtDur(st.uptime)))),
      h('div', { class: 'pingrow' }, pingChips(s)),
    ] : h('div', { class: 'mute', style: { padding: '18px 0' } }, s.last_seen ? `离线 · 最后在线 ${ago(s.last_seen)}` : '尚未接入 agent'),
    billLine(s));
}

// ---------------------------------------------------------------- pages: home
route(/^\/$/, async () => {
  const app = $('#app');
  const statsEl = h('div', { class: 'stats' });
  const globeBox = h('div', { class: 'panel globe-wrap' });
  const listBox = h('div', { class: 'panel nodelist' });
  const cards = h('div', { class: 'cards' });
  const sitesBox = h('div', { class: 'sites' });
  const sitesTitle = h('div', { class: 'sec-title' }, '网站可用性', h('a', { href: '#/sites', class: 'mute' }, '查看全部 →'));
  app.replaceChildren(statsEl, h('div', { class: 'hero' }, globeBox, listBox),
    h('div', { class: 'sec-title' }, '服务器', h('span', { class: 'mute', id: 'srv-count' })), cards, sitesTitle, sitesBox);
  const globe = createGlobe(globeBox, s => { location.hash = '#/server/' + s.id; });
  state.cleanup.push(() => globe.destroy());

  every(3000, async () => {
    const ov = await api('GET', '/api/overview'); state.ov = ov;
    const srv = ov.servers;
    const on = srv.filter(s => s.online);
    const rx = on.reduce((a, s) => a + s.state.net_rx, 0), tx = on.reduce((a, s) => a + s.state.net_tx, 0);
    const trx = srv.reduce((a, s) => a + (s.traffic ? s.traffic.rx : 0), 0), ttx = srv.reduce((a, s) => a + (s.traffic ? s.traffic.tx : 0), 0);
    const sitesUp = ov.sites.filter(s => s.status === 'up').length;
    statsEl.replaceChildren(
      h('div', { class: 'panel stat' }, h('div', { class: 'k' }, '在线机器'), h('div', { class: 'v' }, on.length, h('small', null, ' / ' + srv.length))),
      h('div', { class: 'panel stat' }, h('div', { class: 'k' }, '实时下行'), h('div', { class: 'v' }, fmtSpeed(rx))),
      h('div', { class: 'panel stat' }, h('div', { class: 'k' }, '实时上行'), h('div', { class: 'v' }, fmtSpeed(tx))),
      h('div', { class: 'panel stat' }, h('div', { class: 'k' }, '本月流量 ↓/↑'), h('div', { class: 'v' }, fmtBytes(trx, 1), h('small', null, ' / ' + fmtBytes(ttx, 1)))),
      h('div', { class: 'panel stat' }, h('div', { class: 'k' }, '网站正常'), h('div', { class: 'v' }, sitesUp, h('small', null, ' / ' + ov.sites.length))));
    globe.setServers(srv);
    listBox.replaceChildren(...srv.map(s => h('div', { class: 'nl-item', onclick: () => globe.focus(s), ondblclick: () => { location.hash = '#/server/' + s.id; } },
      h('span', { class: 'flag' }, flag(s.country)),
      h('div', { style: { minWidth: 0 } }, h('div', { class: 'nm' }, h('span', { class: 'dot ' + statusOf(s) }), s.name),
        h('div', { class: 'sub' }, s.online ? `CPU ${s.state.cpu.toFixed(0)}% · ↓${fmtSpeed(s.state.net_rx)} ↑${fmtSpeed(s.state.net_tx)}` : (s.location || ''))),
      h('div', { class: 'pings' }, s.online ? ((ov.targets || []).map(t => { const r = s.ping[t.id]; return h('span', { class: 'mono ' + latCls(r && r.ms, r ? r.loss : 1), title: t.name }, r && r.loss < 1 ? r.ms.toFixed(0) : '-'); })) : null))));
    $('#srv-count').textContent = `${on.length} 在线 / ${srv.length} 台`;
    cards.replaceChildren(...srv.map(serverCard));
    sitesTitle.classList.toggle('hidden', !ov.sites.length);
    sitesBox.replaceChildren(...ov.sites.slice(0, 8).map(siteRow));
  });
});

// ---------------------------------------------------------------- charts
function lineChart(canvas, series, opt = {}) {
  const ctx = canvas.getContext('2d');
  const hidden = new Set();
  let hoverX = null;
  function draw() {
    const r = canvas.getBoundingClientRect(), dpr = Math.min(devicePixelRatio || 1, 2);
    if (!r.width) return;
    canvas.width = r.width * dpr; canvas.height = r.height * dpr;
    ctx.setTransform(dpr, 0, 0, dpr, 0, 0);
    const W = r.width, H = r.height, L = 52, B = 20, T = 6, Rr = 8;
    ctx.clearRect(0, 0, W, H);
    const vis = series.filter(s => !hidden.has(s.name));
    let t0 = Infinity, t1 = -Infinity, vmax = opt.max || 0;
    for (const s of series) for (const p of s.points) { t0 = Math.min(t0, p[0]); t1 = Math.max(t1, p[0]); }
    for (const s of vis) for (const p of s.points) if (p[1] != null && !opt.max) vmax = Math.max(vmax, p[1]);
    if (!isFinite(t0)) { ctx.fillStyle = '#56657f'; ctx.font = '13px sans-serif'; ctx.fillText('暂无数据', W / 2 - 28, H / 2); return; }
    if (t1 === t0) t1 = t0 + 60;
    vmax = vmax ? vmax * (opt.max ? 1 : 1.12) : 1;
    const x = t => L + (t - t0) / (t1 - t0) * (W - L - Rr), y = v => T + (1 - v / vmax) * (H - T - B);
    ctx.font = '11px sans-serif'; ctx.fillStyle = '#56657f'; ctx.strokeStyle = 'rgba(148,163,184,0.09)'; ctx.lineWidth = 1;
    for (let i = 0; i <= 4; i++) {
      const v = vmax * i / 4, yy = y(v);
      ctx.beginPath(); ctx.moveTo(L, yy); ctx.lineTo(W - Rr, yy); ctx.stroke();
      ctx.fillText((opt.fmt || (v => v.toFixed(0)))(v), 4, yy + 4);
    }
    // pick the smallest hour step that keeps time labels >= 60px apart (narrow phone screens)
    const pxPerSec = (W - L - Rr) / (t1 - t0);
    const step = [1, 2, 3, 6, 12, 24].map(h => h * 3600).find(st => st * pxPerSec >= 60) || 86400;
    for (let t = Math.ceil(t0 / step) * step; t <= t1; t += step) {
      const d = new Date(t * 1000);
      ctx.fillText(`${String(d.getHours()).padStart(2, '0')}:00`, x(t) - 14, H - 4);
    }
    for (const s of vis) {
      ctx.beginPath(); let pen = false, prev = null;
      for (const p of s.points) {
        if (p[1] == null || (prev && p[0] - prev > 300)) { pen = false; }
        if (p[1] == null) { prev = p[0]; continue; }
        const xx = x(p[0]), yy = y(Math.min(p[1], vmax));
        if (pen) ctx.lineTo(xx, yy); else { ctx.moveTo(xx, yy); pen = true; }
        prev = p[0];
      }
      ctx.strokeStyle = s.color; ctx.lineWidth = 1.4; ctx.stroke();
      if (s.marks) { // e.g. packet loss markers
        ctx.fillStyle = s.color;
        for (const m of s.marks) ctx.fillRect(x(m[0]) - 1, H - B - 3, 2, 3);
      }
    }
    if (hoverX != null && hoverX > L) {
      const t = t0 + (hoverX - L) / (W - L - Rr) * (t1 - t0);
      ctx.strokeStyle = 'rgba(226,232,240,0.35)'; ctx.beginPath(); ctx.moveTo(hoverX, T); ctx.lineTo(hoverX, H - B); ctx.stroke();
      return t;
    }
  }
  canvas.addEventListener('mousemove', e => {
    const r = canvas.getBoundingClientRect(); hoverX = e.clientX - r.left;
    const t = draw();
    if (t == null) return hideTip();
    const rows = series.filter(s => !hidden.has(s.name)).map(s => {
      let best = null;
      for (const p of s.points) if (!best || Math.abs(p[0] - t) < Math.abs(best[0] - t)) best = p;
      const i = h('i'); i.style.cssText = `display:inline-block;width:8px;height:8px;border-radius:50%;margin-right:6px;background:${s.color}`;
      return best ? h('div', null, i, s.name + '：', h('b', null, best[1] == null ? '-' : (opt.fmt || (v => v.toFixed(1)))(best[1])), best[2] ? h('span', { class: 'mute' }, ' ' + best[2]) : null) : null;
    });
    const d = new Date(t * 1000);
    showTip(e.clientX, e.clientY, h('div', null, h('div', { class: 'tt-t' }, d.toLocaleString('zh-CN', { hour12: false })), rows));
  });
  canvas.addEventListener('mouseleave', () => { hoverX = null; draw(); hideTip(); });
  const ro = new ResizeObserver(() => draw()); ro.observe(canvas); state.cleanup.push(() => ro.disconnect());
  draw();
  return { toggle(name) { hidden.has(name) ? hidden.delete(name) : hidden.add(name); draw(); }, set(s) { series = s; draw(); } };
}

function chartBox(title, series, opt, cls) {
  const canvas = h('canvas');
  const lg = h('div', { class: 'lg' });
  const box = h('div', { class: 'panel chart-box ' + (cls || '') }, h('div', { class: 'chart-head' }, title, opt && opt.extra, lg), canvas);
  let ch = null;
  const setLegend = ss => lg.replaceChildren(...ss.map(s => { const i = h('i'); i.style.background = s.color; const sp = h('span', { onclick: () => { ch.toggle(s.name); sp.classList.toggle('off'); } }, i, s.name); return sp; }));
  requestAnimationFrame(() => { ch = lineChart(canvas, series, opt); setLegend(series); });
  box.update = ss => { if (ch) ch.set(ss); setLegend(ss); };
  return box;
}

// ---------------------------------------------------------------- pages: server detail
route(/^\/server\/([a-z0-9]+)$/, async (id) => {
  const app = $('#app');
  const ov = state.ov || await api('GET', '/api/overview'); state.ov = ov;
  let s = ov.servers.find(x => x.id === id);
  if (!s) { app.replaceChildren(h('div', { class: 'loading' }, '机器不存在')); return; }
  const head = h('div'), specs = h('div', { class: 'specs' }), charts = h('div', { class: 'charts' });
  app.replaceChildren(h('a', { href: '#/', class: 'mute' }, '← 返回概览'), head, specs, charts);

  function renderHead() {
    const ho = s.host || {}, st = s.state || {};
    head.replaceChildren(h('div', { class: 'detail-h', style: { marginTop: '12px' } },
      h('span', { class: 'flag', style: { fontSize: '30px' } }, flag(s.country)),
      h('div', null, h('h2', null, s.name), h('div', { class: 'mute' }, [s.location, s.tag].filter(Boolean).join(' · '))),
      h('span', { class: 'status-pill' }, h('span', { class: 'dot ' + statusOf(s) }), s.online ? '在线 ' + fmtDur(Date.now() / 1000 - s.since) : '离线'),
      h('div', { class: 'spacer' }),
      state.me.admin && s.agent_term && state.ov.terminal && s.terminal_enabled && s.online ? h('a', { class: 'btn', href: '#/term/' + s.id }, '🖥 终端') : null));
    const b = s.billing || {};
    const cell = (k, v) => h('div', { class: 'panel spec' }, h('div', { class: 'k' }, k), h('div', { class: 'v' }, v || '-'));
    specs.replaceChildren(...[
      cell('系统', h('span', null, osIcon(ho, 16), ' ', [osName(ho) || '-', ho.arch].filter(Boolean).join(' ') + (ho.virt ? ` (${ho.virt})` : ''))),
      cell('CPU', `${ho.cpu_model || '-'} · ${ho.cpu_cores || '-'} 核`),
      cell('内存 / Swap', `${fmtBytes(st.mem_used)} / ${fmtBytes(ho.mem_total)} · Swap ${fmtBytes(st.swap_used)} / ${fmtBytes(ho.swap_total)}`),
      cell('硬盘', `${fmtBytes(st.disk_used)} / ${fmtBytes(st.disk_total)}`),
      cell('内核', ho.kernel), cell('连接 / 进程', s.online ? `TCP ${st.tcp} · UDP ${st.udp} · 进程 ${st.procs}` : '-'),
      cell('本月流量', s.traffic ? h('span', null, `${trafText(s.traffic)} · 已用 ${fmtBytes(s.traffic.used)}` + (s.traffic.limit_gb ? ` / ${s.traffic.limit_gb} GB（${trafPct(s.traffic).toFixed(1)}%）` : ''), h('div', { class: 'help' }, trafNote(s.traffic))) : '-'),
      cell('开机以来流量', s.online ? `↓ ${fmtBytes(st.net_rx_sum)} · ↑ ${fmtBytes(st.net_tx_sum)}` : '-'),
      cell('订阅', b.cycle === 'free' ? '免费' : [b.amount, cycleName[b.cycle], b.end ? `${b.end} 到期（剩 ${b.days_left} 天）` : '', b.auto_renew ? '自动续费' : ''].filter(Boolean).join(' · ')),
      state.me.admin ? cell('IP / Agent', `${s.ip || '-'} · v${s.agent_ver || '-'}${s.agent_term ? ' · 允许终端' : ''}`) : null,
      s.bandwidth ? cell('带宽', s.bandwidth) : null].filter(Boolean));
  }
  renderHead();

  let range = 24;
  const seg = h('div', { class: 'seg' }, [6, 24, 48].map(n => h('button', { class: n === range ? 'on' : '', onclick: e => { range = n; for (const b of seg.children) b.classList.toggle('on', b === e.target); load(); } }, n + 'h')));
  const pingBox = chartBox('三网 + Telekom 延迟（ms）', [], { extra: seg, fmt: v => v.toFixed(0) }, 'tall');
  const cpuBox = chartBox('CPU / 内存 / 硬盘（%）', [], { max: 100, fmt: v => v.toFixed(0) + '%' });
  const netBox = chartBox('网络', [], { fmt: v => fmtSpeed(v) });
  const loadBox = chartBox('负载', [], { fmt: v => v.toFixed(2) });
  charts.replaceChildren(pingBox, cpuBox, netBox, loadBox);

  async function load() {
    const hist = await api('GET', `/api/servers/${id}/history`);
    const since = Date.now() / 1000 - range * 3600;
    const ts = state.ov.targets || [];
    pingBox.update(ts.map(t => {
      const pts = (hist.ping[t.id] || []).filter(p => p.t >= since);
      return { name: t.name, color: t.color, points: pts.map(p => [p.t, p.loss >= 1 ? null : p.ms, p.loss > 0 ? `丢包 ${(p.loss * 100).toFixed(0)}%` : '']), marks: pts.filter(p => p.loss > 0).map(p => [p.t]) };
    }));
    const st = hist.stats.filter(p => p.t >= Date.now() / 1000 - 24 * 3600);
    cpuBox.update([{ name: 'CPU', color: '#38bdf8', points: st.map(p => [p.t, p.cpu]) }, { name: '内存', color: '#a78bfa', points: st.map(p => [p.t, p.mem]) }, { name: '硬盘', color: '#f59e0b', points: st.map(p => [p.t, p.disk]) }]);
    netBox.update([{ name: '下行', color: '#22c55e', points: st.map(p => [p.t, p.rx]) }, { name: '上行', color: '#f472b6', points: st.map(p => [p.t, p.tx]) }]);
    loadBox.update([{ name: 'Load1', color: '#fbbf24', points: st.map(p => [p.t, p.load]) }]);
  }
  every(60000, load);
  every(3000, async () => { const o = await api('GET', '/api/overview'); state.ov = o; const n = o.servers.find(x => x.id === id); if (n) { s = n; renderHead(); } });
});

// ---------------------------------------------------------------- pages: sites
function siteRow(s) {
  const bars = h('div', { class: 'uptime-bars' }, (s.daily || []).map((v, i) => {
    const el = h('i', { class: v < 0 ? '' : v >= 99.5 ? 'g' : v >= 95 ? 'y' : 'r' });
    el.addEventListener('mousemove', e => { const d = new Date(Date.now() - (29 - i) * 86400000); showTip(e.clientX, e.clientY, h('div', null, `${d.getMonth() + 1}/${d.getDate()}：`, v < 0 ? '无数据' : v.toFixed(2) + '%')); });
    el.addEventListener('mouseleave', hideTip);
    return el;
  }));
  const label = { up: ['on', '正常'], down: ['off', '故障'], unknown: ['unk', '无数据'] }[s.status] || ['unk', s.status];
  return h('div', { class: 'panel site' },
    h('span', { class: 'dot ' + label[0], title: label[1] }),
    h('div', null, h('div', { class: 'nm' }, s.name), h('div', { class: 'host' }, s.host + (s.probes ? ` · ${s.probes_ok}/${s.probes} 探测点正常` : ''))),
    bars,
    h('div', { class: 'num hide-m' }, s.ms ? s.ms.toFixed(0) + ' ms' : '-', h('small', null, '平均响应')),
    h('div', { class: 'num' }, s.up24 ? s.up24.toFixed(2) + '%' : '-', h('small', null, '24h 可用率')),
    h('div', { class: 'num hide-m ' + (s.cert_days >= 0 && s.cert_days < 14 ? 'warn' : '') }, s.cert_days >= 0 ? s.cert_days + ' 天' : '-', h('small', null, '证书剩余')));
}
route(/^\/sites$/, async () => {
  const box = h('div', { class: 'sites' });
  $('#app').replaceChildren(h('div', { class: 'sec-title' }, '网站可用性', h('span', { class: 'mute' }, '由各台机器分布式探测，多数探测点失败才判定故障')), box);
  every(10000, async () => {
    const ov = await api('GET', '/api/overview'); state.ov = ov;
    box.replaceChildren(...(ov.sites.length ? ov.sites.map(siteRow) : [h('div', { class: 'panel mute' }, '还没有监控的网站。' + (state.me.admin ? '在「管理 → 网站监控」中添加。' : ''))]));
  });
});

// ---------------------------------------------------------------- setup
route(/^\/setup$/, async () => {
  if (!state.me.setup) { location.hash = '#/'; return; }
  const cb = location.origin + '/auth/github/callback';
  const code = h('input', { type: 'text', placeholder: '数据目录中 setup-code 文件的内容', autocomplete: 'off' });
  const cid = h('input', { type: 'text', placeholder: 'Client ID', autocomplete: 'off' });
  const sec = h('input', { type: 'password', placeholder: 'Client Secret', autocomplete: 'off' });
  $('#app').replaceChildren(h('div', { class: 'setup panel' },
    h('h2', null, '初始化管理员'),
    h('ol', null,
      h('li', null, '打开 ', h('a', { href: 'https://github.com/settings/applications/new', target: '_blank', rel: 'noopener' }, 'GitHub → New OAuth App'), '。'),
      h('li', null, 'Homepage URL 填 ', h('b', { class: 'mono' }, location.origin), '，Authorization callback URL 填 ', h('b', { class: 'mono' }, cb), '。'),
      h('li', null, '创建后复制 Client ID，再点击 Generate a new client secret 生成密钥。'),
      h('li', null, '获取一次性初始化码：Docker 部署执行 ', h('b', { class: 'mono' }, 'docker exec argus argus-server setup-code'), '，二进制部署执行 ', h('b', { class: 'mono' }, 'cat /var/lib/argus/setup-code'), '。'),
      h('li', null, '提交后会跳转到 GitHub 授权，完成授权的 GitHub 账号将成为唯一管理员。')),
    h('div', { class: 'stack', style: { display: 'grid', gap: '12px', marginTop: '12px' } },
      h('label', { class: 'f' }, '初始化码', code), h('label', { class: 'f' }, 'GitHub OAuth Client ID', cid), h('label', { class: 'f' }, 'GitHub OAuth Client Secret', sec),
      h('div', { class: 'row' }, h('button', { class: 'btn pri', onclick: async () => {
        try { const r = await api('POST', '/api/setup', { code: code.value, client_id: cid.value, client_secret: sec.value }); location.href = r.redirect; } catch (e) { toast(e.message, true); }
      } }, '保存并用 GitHub 登录绑定')))));
});

// ---------------------------------------------------------------- admin
let adminData = null;
async function loadAdmin() { adminData = await api('GET', '/api/admin/data'); return adminData; }
const sections = [['servers', '机器'], ['sites', '网站监控'], ['ping', 'Ping 目标'], ['alerts', '告警 / Telegram'], ['security', '安全与设置'], ['audit', '审计日志']];
function adminShell(cur, content) {
  $('#app').replaceChildren(h('div', { class: 'admin' },
    h('div', { class: 'side' }, sections.map(([k, n]) => h('a', { href: '#/admin/' + k, class: k === cur ? 'on' : '' }, n))),
    h('div', null, content)));
}
route(/^\/admin$/, async () => { location.hash = '#/admin/servers'; });
route(/^\/admin\/(\w+)$/, async (sec) => {
  if (!state.me.admin) { location.hash = '#/'; return; }
  await loadAdmin();
  const page = { servers: adminServers, sites: adminSites, ping: adminPing, alerts: adminAlerts, security: adminSecurity, audit: adminAudit }[sec];
  if (!page) { location.hash = '#/admin/servers'; return; }
  await page();
});

// city presets for quick location entry
const CITIES = [
  ['法兰克福', 'de', 50.11, 8.68], ['纽伦堡', 'de', 49.45, 11.08], ['杜塞尔多夫', 'de', 51.23, 6.78], ['柏林', 'de', 52.52, 13.40], ['鲁贝 (OVH)', 'fr', 50.69, 3.18], ['格拉沃利讷 (OVH)', 'fr', 50.99, 2.13], ['斯特拉斯堡', 'fr', 48.57, 7.75], ['巴黎', 'fr', 48.86, 2.35],
  ['阿姆斯特丹', 'nl', 52.37, 4.90], ['伦敦', 'gb', 51.51, -0.13], ['斯德哥尔摩', 'se', 59.33, 18.07], ['赫尔辛基', 'fi', 60.17, 24.94], ['华沙', 'pl', 52.23, 21.01], ['维也纳', 'at', 48.21, 16.37], ['苏黎世', 'ch', 47.38, 8.54], ['米兰', 'it', 45.46, 9.19], ['马德里', 'es', 40.42, -3.70], ['卢森堡', 'lu', 49.61, 6.13], ['莫斯科', 'ru', 55.76, 37.62],
  ['洛杉矶', 'us', 34.05, -118.24], ['圣何塞', 'us', 37.34, -121.89], ['西雅图', 'us', 47.61, -122.33], ['拉斯维加斯', 'us', 36.17, -115.14], ['达拉斯', 'us', 32.78, -96.80], ['芝加哥', 'us', 41.88, -87.63], ['纽约', 'us', 40.71, -74.01], ['阿什本', 'us', 39.04, -77.49], ['迈阿密', 'us', 25.76, -80.19], ['多伦多', 'ca', 43.65, -79.38], ['圣保罗', 'br', -23.55, -46.63],
  ['香港', 'hk', 22.32, 114.17], ['台北', 'tw', 25.03, 121.56], ['东京', 'jp', 35.68, 139.69], ['大阪', 'jp', 34.69, 135.50], ['首尔', 'kr', 37.57, 126.98], ['新加坡', 'sg', 1.35, 103.82], ['吉隆坡', 'my', 3.14, 101.69], ['胡志明市', 'vn', 10.82, 106.63], ['孟买', 'in', 19.08, 72.88], ['悉尼', 'au', -33.87, 151.21], ['迪拜', 'ae', 25.20, 55.27],
  ['深圳', 'cn', 22.54, 114.06], ['广州', 'cn', 23.13, 113.26], ['上海', 'cn', 31.23, 121.47], ['北京', 'cn', 39.90, 116.41], ['杭州', 'cn', 30.27, 120.15], ['成都', 'cn', 30.57, 104.07], ['武汉', 'cn', 30.59, 114.31],
];

function serverForm(s) {
  s = s || { name: '', tag: '', order: 0, hidden: false, geo_manual: false, location: '', country: '', lat: 0, lon: 0, bandwidth: '', traffic_gb: 0, traffic_reset_day: 0, traffic_mode: 'sum', billing: { start: '', end: '', cycle: '', amount: '', auto_renew: true }, terminal_enabled: false };
  const f = {};
  const inp = (k, v, type = 'text', ph = '') => (f[k] = h('input', { type, value: v ?? '', placeholder: ph }));
  const city = h('select', { onchange: () => { const c = CITIES[city.value]; if (c) { f.location.value = c[0]; f.country.value = c[1]; f.lat.value = c[2]; f.lon.value = c[3]; } } },
    h('option', { value: '' }, '— 快速选择城市 —'), CITIES.map((c, i) => h('option', { value: i }, `${flag(c[1])} ${c[0]}`)));
  f.cycle = h('select', null, Object.entries({ '': '未设置', month: '月付', quarter: '季付', halfyear: '半年付', year: '年付', '2year': '两年付', '3year': '三年付', once: '一次性', free: '免费' }).map(([k, v]) => h('option', { value: k, selected: s.billing.cycle === k }, v)));
  f.auto = h('input', { type: 'checkbox', checked: s.billing.auto_renew });
  f.hidden = h('input', { type: 'checkbox', checked: s.hidden });
  f.term = h('input', { type: 'checkbox', checked: s.terminal_enabled });
  f.manual = h('input', { type: 'checkbox', checked: !!s.geo_manual });
  f.reset = h('select', null, h('option', { value: 0, selected: !s.traffic_reset_day }, '自动：与到期日同一天（免费机器为每月 1 号）'),
    Array.from({ length: 31 }, (_, i) => h('option', { value: i + 1, selected: s.traffic_reset_day === i + 1 }, `每月 ${i + 1} 号` + (i >= 28 ? '（小月取月末）' : ''))));
  f.mode = h('select', null, Object.entries({ sum: '双向（入站 + 出站）', out: '仅出站', in: '仅入站', max: '入站、出站取较大值' }).map(([k, v]) => h('option', { value: k, selected: (s.traffic_mode || 'sum') === k }, v)));
  const geoNow = h('div', { class: 'help' });
  const manualBox = h('div', { class: 'stack' });
  const el = h('div', { class: 'stack' },
    h('div', { class: 'grid2' }, h('label', { class: 'f' }, '名称 *', inp('name', s.name)), h('label', { class: 'f' }, '标签（分组）', inp('tag', s.tag, 'text', '如 Europe'))),
    h('div', { class: 'f' }, h('span', { class: 'mute', style: { fontSize: '12.5px' } }, '位置（用于地球显示）'),
      h('label', { class: 'chk' }, f.manual, '手动指定位置'), geoNow,
      manualBox),
    h('div', { class: 'grid3' }, h('label', { class: 'f' }, '带宽', inp('bandwidth', s.bandwidth, 'text', '1Gbps')), h('label', { class: 'f' }, '月流量限额 (GB，0 为不限)', inp('traffic', s.traffic_gb, 'number')), h('label', { class: 'f' }, '排序（越小越前）', inp('order', s.order, 'number'))),
    h('div', { class: 'grid2' }, h('label', { class: 'f' }, '流量重置日', f.reset), h('label', { class: 'f' }, '流量计算方式', f.mode)),
    h('div', { class: 'grid4' }, h('label', { class: 'f' }, '价格', inp('amount', s.billing.amount, 'text', '€9.9')), h('label', { class: 'f' }, '计费周期', f.cycle),
      h('label', { class: 'f' }, '开始日期', inp('start', s.billing.start, 'date')), h('label', { class: 'f' }, '到期日期', inp('end', s.billing.end, 'date'))),
    h('div', { class: 'row' }, h('label', { class: 'chk' }, f.auto, '自动续费（到期日自动按周期顺延）'), h('label', { class: 'chk' }, f.hidden, '对访客隐藏'), h('label', { class: 'chk' }, f.term, '允许此机器的网页终端')));
  manualBox.append(city,
    h('div', { class: 'grid4' }, h('label', { class: 'f' }, '地点名称', inp('location', s.location)), h('label', { class: 'f' }, '国家/地区代码', inp('country', s.country, 'text', 'de')),
      h('label', { class: 'f' }, '纬度', inp('lat', s.lat, 'number')), h('label', { class: 'f' }, '经度', inp('lon', s.lon, 'number'))));
  const syncGeo = () => {
    manualBox.classList.toggle('hidden', !f.manual.checked);
    geoNow.textContent = f.manual.checked ? '手动填写后，不再根据 IP 自动更新。'
      : '默认根据 agent 连接时的公网 IP，用本地 IP 库自动定位（IP geolocation by DB-IP）。' + (s.country ? `当前：${flag(s.country)} ${regionName(s.country)}${s.location ? ' · ' + s.location : ''}` : '当前：等待 agent 连接');
  };
  f.manual.addEventListener('change', syncGeo); syncGeo();
  el.value = () => ({
    geo_manual: f.manual.checked,
    name: f.name.value, tag: f.tag.value, order: +f.order.value || 0, hidden: f.hidden.checked, location: f.location.value, country: f.country.value.toLowerCase(),
    lat: +f.lat.value || 0, lon: +f.lon.value || 0, bandwidth: f.bandwidth.value, traffic_gb: +f.traffic.value || 0, traffic_reset_day: +f.reset.value || 0, traffic_mode: f.mode.value, terminal_enabled: f.term.checked,
    billing: { amount: f.amount.value, cycle: f.cycle.value, start: f.start.value, end: f.end.value, auto_renew: f.auto.checked },
  });
  return el;
}

const toReq = s => ({ name: s.name, tag: s.tag, order: s.order, hidden: s.hidden, geo_manual: !!s.geo_manual, location: s.location, country: s.country, lat: s.lat, lon: s.lon,
  bandwidth: s.bandwidth, traffic_gb: s.traffic_gb, traffic_reset_day: s.traffic_reset_day || 0, traffic_mode: s.traffic_mode || '', billing: s.billing, terminal_enabled: s.terminal_enabled });

function showInstall(name, inst) {
  const rmNezha = h('input', { type: 'checkbox' });
  const a = h('div'), b = h('div'), u = h('div');
  const upd = () => { const x = rmNezha.checked ? ' --remove-nezha' : ''; a.replaceChildren(copyBox(inst.cmd + x)); b.replaceChildren(copyBox(inst.cmd_terminal + x)); };
  if (inst.cmd_unraid) u.replaceChildren(copyBox(inst.cmd_unraid), h('div', { class: 'mute', style: { margin: '6px 0' } }, '允许网页终端：'), copyBox(inst.cmd_unraid_terminal));
  rmNezha.addEventListener('change', upd); upd();
  modal('安装 agent：' + name, h('div', { class: 'stack' },
    h('div', { class: 'infobox' }, '在目标机器上以 root 执行下面的命令。命令中的令牌一次性有效，', h('b', null, inst.expires), ' 前可用；重新生成会使旧令牌失效。安装脚本会校验二进制的 SHA-256。'),
    h('label', { class: 'chk' }, rmNezha, '同时卸载旧的哪吒 agent'),
    h('div', null, h('div', { class: 'mute', style: { marginBottom: '6px' } }, '① 标准安装（推荐）：以低权限用户运行，并启用 systemd 沙箱，无法开启终端'), a),
    h('div', null, h('div', { class: 'mute', style: { marginBottom: '6px' } }, '② 允许网页 root 终端：以 root 运行（仍需在网页中同时打开全局开关和单机开关）'), b),
    inst.cmd_unraid ? h('details', null, h('summary', null, '③ Unraid（没有 sudo 和 systemd）'), h('div', { class: 'mute', style: { margin: '6px 0' } }, '在 Unraid 终端里以 root 执行。程序和配置保存在 U 盘 /boot/config/argus，开机由 /boot/config/go 自动启动；Unraid 上 agent 总是以 root 运行，没有 systemd 沙箱。'), u) : null));
}

async function adminServers() {
  const ov = await api('GET', '/api/overview');
  const live = Object.fromEntries(ov.servers.map(s => [s.id, s]));
  const rows = adminData.servers.sort((a, b) => a.order - b.order).map(s => {
    const l = live[s.id] || {};
    return h('tr', null,
      h('td', null, h('span', { class: 'dot ' + statusOf(l) }), flag(s.country), ' ', l && l.host && l.host.os ? [osIcon(l.host), ' '] : null, h('b', null, s.name), s.hidden ? h('span', { class: 'tag', style: { marginLeft: '6px' } }, '隐藏') : null,
        h('div', { class: 'help' }, s.location || '')),
      h('td', { class: 'mono' }, l.ip || '-', h('div', { class: 'help' }, l.agent_ver ? 'agent v' + l.agent_ver : (l.enrolled ? '已注册' : '未安装'))),
      h('td', null, l.online ? h('span', { class: 'ok' }, '在线') : h('span', { class: 'mute' }, ago(l.last_seen))),
      h('td', null, h('div', { class: 'row' }, sw(s.terminal_enabled, async e => {
        try { await api('PUT', '/api/admin/servers/' + s.id, { ...toReq(s), terminal_enabled: e.target.checked }); toast('已更新'); await loadAdmin(); } catch (err) { toast(err.message, true); e.target.checked = !e.target.checked; }
      }), h('span', { class: 'help' }, l.agent_term ? 'agent 允许' : 'agent 未允许'))),
      h('td', null, h('div', { class: 'actions' },
        h('button', { class: 'btn sm', disabled: !(l.online && l.agent_term && s.terminal_enabled && adminData.settings.terminal_enabled), title: '需要：全局开关 + 单机开关 + agent 以 --terminal 安装 + 在线', onclick: () => { location.hash = '#/term/' + s.id; } }, '终端'),
        h('button', { class: 'btn sm', onclick: () => editServer(s) }, '编辑'),
        h('button', { class: 'btn sm', onclick: async () => { try { showInstall(s.name, await api('POST', `/api/admin/servers/${s.id}/install`, {})); } catch (e) { toast(e.message, true); } } }, '安装命令'),
        h('button', { class: 'btn sm danger', onclick: () => modal('删除机器', h('p', null, `确定删除「${s.name}」？该机器上的 agent 将无法再连接（需在机器上用 --uninstall 卸载）。`), [{ label: '删除', cls: 'danger', fn: async c => { await api('DELETE', '/api/admin/servers/' + s.id); c(); toast('已删除'); render(); } }]) }, '删除'))));
  });
  adminShell('servers', [
    h('div', { class: 'row', style: { marginBottom: '14px' } }, h('h2', { style: { margin: 0 } }, '机器'), h('div', { class: 'spacer' }),
      h('button', { class: 'btn pri', onclick: () => {
        const form = serverForm();
        modal('添加机器', form, [{ label: '添加并生成安装命令', cls: 'pri', fn: async c => {
          try { const r = await api('POST', '/api/admin/servers', form.value()); c(); showInstall(form.value().name, r.install); render(); } catch (e) { toast(e.message, true); }
        } }]);
      } }, '+ 添加机器')),
    h('div', { class: 'panel' }, h('table', { class: 't' }, h('thead', null, h('tr', null, ['机器', 'IP / Agent', '状态', '网页终端', ''].map(x => h('th', null, x)))), h('tbody', null, rows.length ? rows : h('tr', null, h('td', { colspan: 5, class: 'mute' }, '还没有机器'))))),
  ]);
}
function editServer(s) {
  const form = serverForm({ ...s, traffic_gb: s.traffic_gb });
  modal('编辑机器：' + s.name, form, [{ label: '保存', cls: 'pri', fn: async c => { try { await api('PUT', '/api/admin/servers/' + s.id, form.value()); c(); toast('已保存'); render(); } catch (e) { toast(e.message, true); } } }]);
}

function siteForm(s) {
  s = s || { name: '', url: 'https://', method: 'GET', interval_s: 60, timeout_s: 10, expect_min: 200, expect_max: 399, keyword: '', probes: [], enabled: true, public: true, order: 0 };
  const f = {};
  const inp = (k, v, type = 'text', ph = '') => (f[k] = h('input', { type, value: v ?? '', placeholder: ph }));
  f.method = h('select', null, ['GET', 'HEAD'].map(m => h('option', { value: m, selected: s.method === m }, m)));
  f.enabled = h('input', { type: 'checkbox', checked: s.enabled }); f.public = h('input', { type: 'checkbox', checked: s.public });
  const probes = adminData.servers.map(sv => { const c = h('input', { type: 'checkbox', checked: (s.probes || []).includes(sv.id), value: sv.id }); return [c, h('label', { class: 'chk' }, c, flag(sv.country) + ' ' + sv.name)]; });
  const el = h('div', { class: 'stack' },
    h('div', { class: 'grid2' }, h('label', { class: 'f' }, '名称 *', inp('name', s.name)), h('label', { class: 'f' }, 'URL *', inp('url', s.url, 'text', 'https://example.com/health'))),
    h('div', { class: 'grid4' }, h('label', { class: 'f' }, '方法', f.method), h('label', { class: 'f' }, '间隔（秒，≥30）', inp('interval', s.interval_s, 'number')), h('label', { class: 'f' }, '超时（秒）', inp('timeout', s.timeout_s, 'number')), h('label', { class: 'f' }, '排序', inp('order', s.order, 'number'))),
    h('div', { class: 'grid3' }, h('label', { class: 'f' }, '期望状态码 最小', inp('min', s.expect_min, 'number')), h('label', { class: 'f' }, '最大', inp('max', s.expect_max, 'number')), h('label', { class: 'f' }, '页面需包含关键字（可选）', inp('kw', s.keyword))),
    h('div', null, h('div', { class: 'mute', style: { marginBottom: '6px' } }, '探测机器（不选 = 全部机器参与，多数失败才判定故障）'), h('div', { class: 'grid3' }, probes.map(p => p[1]))),
    h('div', { class: 'row' }, h('label', { class: 'chk' }, f.enabled, '启用'), h('label', { class: 'chk' }, f.public, '在公开页面展示')));
  el.value = () => ({ name: f.name.value, url: f.url.value, method: f.method.value, interval_s: +f.interval.value, timeout_s: +f.timeout.value, expect_min: +f.min.value, expect_max: +f.max.value,
    keyword: f.kw.value, probes: probes.filter(p => p[0].checked).map(p => p[0].value), enabled: f.enabled.checked, public: f.public.checked, order: +f.order.value || 0 });
  return el;
}
async function adminSites() {
  const ov = await api('GET', '/api/overview');
  const st = Object.fromEntries(ov.sites.map(s => [s.id, s]));
  const name = id => (adminData.servers.find(s => s.id === id) || {}).name || id;
  const rows = (adminData.sites || []).map(s => {
    const x = st[s.id] || {};
    return h('tr', null,
      h('td', null, h('span', { class: 'dot ' + ({ up: 'on', down: 'off' }[x.status] || 'unk') }), h('b', null, s.name), s.public ? null : h('span', { class: 'tag', style: { marginLeft: '6px' } }, '不公开'), s.enabled ? null : h('span', { class: 'tag', style: { marginLeft: '6px' } }, '已停用'), h('div', { class: 'help mono' }, s.url)),
      h('td', null, x.probes ? `${x.probes_ok}/${x.probes}` : '-', h('div', { class: 'help' }, s.probes && s.probes.length ? s.probes.map(name).join('、') : '全部机器')),
      h('td', null, x.up24 ? x.up24.toFixed(2) + '%' : '-'),
      h('td', null, x.cert_days >= 0 ? x.cert_days + ' 天' : '-'),
      h('td', null, h('div', { class: 'actions' },
        h('button', { class: 'btn sm', onclick: async () => {
          const d = await api('GET', `/api/sites/${s.id}/history`);
          modal('探测详情：' + s.name, h('table', { class: 't' }, h('thead', null, h('tr', null, ['机器', '结果', '状态码', '耗时', '时间'].map(x => h('th', null, x)))),
            h('tbody', null, (d.probes || []).map(p => h('tr', null, h('td', null, name(p.server)), h('td', { class: p.ok ? 'ok' : 'bad' }, p.ok ? '正常' : (p.err || '失败')), h('td', null, p.code || '-'), h('td', null, p.ms.toFixed(0) + ' ms'), h('td', null, ago(p.at)))))));
        } }, '详情'),
        h('button', { class: 'btn sm', onclick: () => { const form = siteForm(s); modal('编辑网站：' + s.name, form, [{ label: '保存', cls: 'pri', fn: async c => { try { await api('PUT', '/api/admin/sites/' + s.id, form.value()); c(); toast('已保存'); render(); } catch (e) { toast(e.message, true); } } }]); } }, '编辑'),
        h('button', { class: 'btn sm danger', onclick: () => modal('删除网站', h('p', null, `确定删除「${s.name}」的监控？`), [{ label: '删除', cls: 'danger', fn: async c => { await api('DELETE', '/api/admin/sites/' + s.id); c(); render(); } }]) }, '删除'))));
  });
  adminShell('sites', [
    h('div', { class: 'row', style: { marginBottom: '14px' } }, h('h2', { style: { margin: 0 } }, '网站监控'), h('div', { class: 'spacer' }),
      h('button', { class: 'btn pri', onclick: () => { const form = siteForm(); modal('添加网站', form, [{ label: '添加', cls: 'pri', fn: async c => { try { await api('POST', '/api/admin/sites', form.value()); c(); toast('已添加，约 1 分钟后出结果'); render(); } catch (e) { toast(e.message, true); } } }]); } }, '+ 添加网站')),
    h('div', { class: 'panel' }, h('table', { class: 't' }, h('thead', null, h('tr', null, ['网站', '探测点', '24h 可用率', '证书', ''].map(x => h('th', null, x)))), h('tbody', null, rows.length ? rows : h('tr', null, h('td', { colspan: 5, class: 'mute' }, '还没有网站'))))),
  ]);
}

async function adminPing() {
  const list = adminData.ping_targets.map(t => ({ ...t }));
  const body = h('tbody');
  const interval = h('input', { type: 'number', value: adminData.settings.ping_interval_s });
  const draw = () => body.replaceChildren(...list.map((t, i) => h('tr', null,
    h('td', null, h('input', { type: 'text', value: t.id, oninput: e => t.id = e.target.value })),
    h('td', null, h('input', { type: 'text', value: t.name, oninput: e => t.name = e.target.value })),
    h('td', null, h('input', { type: 'text', value: t.host, oninput: e => t.host = e.target.value })),
    h('td', null, h('input', { type: 'number', value: t.port, oninput: e => t.port = +e.target.value })),
    h('td', null, h('input', { type: 'color', value: t.color || '#64748b', oninput: e => t.color = e.target.value })),
    h('td', null, h('button', { class: 'btn sm danger', onclick: () => { list.splice(i, 1); draw(); } }, '删除')))));
  draw();
  adminShell('ping', [
    h('h2', { style: { marginTop: 0 } }, 'Ping 目标'),
    h('div', { class: 'infobox', style: { marginBottom: '14px' } }, '每台机器定期向这些目标发起 TCP 连接测速（每轮 5 次，计算平均延迟和丢包率）。国内运营商普遍屏蔽 ICMP，因此使用 TCP ping，并且不需要 root 权限。默认目标为广东电信/联通/移动的测速节点（端口 80）和德国电信 DNS 194.25.0.60（AS3320，端口 53）。'),
    h('div', { class: 'panel' }, h('table', { class: 't' }, h('thead', null, h('tr', null, ['ID', '名称', '主机', '端口', '颜色', ''].map(x => h('th', null, x)))), body),
      h('div', { class: 'row', style: { marginTop: '12px' } },
        h('button', { class: 'btn', onclick: () => { list.push({ id: 't' + (list.length + 1), name: '', host: '', port: 80, color: '#64748b' }); draw(); } }, '+ 添加目标'),
        h('div', { class: 'spacer' }), h('label', { class: 'f', style: { flexDirection: 'row', alignItems: 'center', gap: '8px' } }, '测速间隔（秒）', interval),
        h('button', { class: 'btn pri', onclick: async () => {
          try {
            await api('PUT', '/api/admin/ping-targets', list);
            await api('PUT', '/api/admin/settings', { title: adminData.settings.title, terminal_enabled: adminData.settings.terminal_enabled, ping_interval_s: +interval.value });
            toast('已保存并下发到所有 agent'); await loadAdmin();
          } catch (e) { toast(e.message, true); }
        } }, '保存'))),
  ]);
}

async function adminAlerts() {
  const a = adminData.alerts;
  const f = {};
  const num = (k, v) => (f[k] = h('input', { type: 'number', value: v }));
  f.enabled = h('input', { type: 'checkbox', checked: a.enabled });
  f.token = h('input', { type: 'text', value: a.telegram_token, placeholder: '123456789:AA...', autocomplete: 'off' });
  f.chat = h('input', { type: 'text', value: a.telegram_chat, placeholder: '你的 chat id，例如 123456789' });
  f.login = h('input', { type: 'checkbox', checked: a.notify_login }); f.term = h('input', { type: 'checkbox', checked: a.notify_terminal });
  const val = () => ({ enabled: f.enabled.checked, telegram_token: f.token.value, telegram_chat: f.chat.value, offline_after_s: +f.off.value, cpu_pct: +f.cpu.value, mem_pct: +f.mem.value, disk_pct: +f.disk.value,
    ping_loss_pct: +f.loss.value, site_failures: +f.sitef.value, cert_days: +f.cert.value, billing_days: +f.bill.value, digest_hour: +f.digest.value, notify_login: f.login.checked, notify_terminal: f.term.checked });
  adminShell('alerts', [
    h('h2', { style: { marginTop: 0 } }, '告警 / Telegram'),
    h('div', { class: 'panel stack', style: { display: 'grid', gap: '14px' } },
      h('div', { class: 'infobox' }, '1. 在 Telegram 里找 ', h('b', null, '@BotFather'), '，发送 /newbot 创建机器人，得到 Bot Token。 2. 先给你的机器人发一条消息，然后找 ', h('b', null, '@userinfobot'), ' 获取你的 chat id（群组的 chat id 以 -100 开头）。 3. 填好后点「保存」，再点「发送测试消息」。'),
      h('label', { class: 'chk' }, f.enabled, h('b', null, '启用 Telegram 告警')),
      h('div', { class: 'grid2' }, h('label', { class: 'f' }, 'Bot Token', f.token), h('label', { class: 'f' }, 'Chat ID', f.chat)),
      h('h3', null, '阈值'),
      h('div', { class: 'grid4' }, h('label', { class: 'f' }, '离线判定（秒）', num('off', a.offline_after_s)), h('label', { class: 'f' }, 'CPU 5 分钟均值 %', num('cpu', a.cpu_pct)), h('label', { class: 'f' }, '内存 %', num('mem', a.mem_pct)), h('label', { class: 'f' }, '硬盘 %', num('disk', a.disk_pct))),
      h('div', { class: 'grid4' }, h('label', { class: 'f' }, 'Ping 丢包 %（10 分钟均值）', num('loss', a.ping_loss_pct)), h('label', { class: 'f' }, '网站连续失败次数', num('sitef', a.site_failures)), h('label', { class: 'f' }, '证书剩余天数提醒', num('cert', a.cert_days)), h('label', { class: 'f' }, '订阅到期提前天数', num('bill', a.billing_days))),
      h('div', { class: 'grid4' }, h('label', { class: 'f' }, '每日摘要时间（0-23 点，-1 关闭）', num('digest', a.digest_hour))),
      h('div', { class: 'row' }, h('label', { class: 'chk' }, f.login, '管理员登录时通知'), h('label', { class: 'chk' }, f.term, '打开网页终端时通知')),
      h('div', { class: 'help' }, '为避免刷屏，同一条告警 30 分钟内只发送一次；指标恢复后会发送恢复通知。'),
      h('div', { class: 'row' }, h('div', { class: 'spacer' }),
        h('button', { class: 'btn', onclick: async () => { try { await api('POST', '/api/admin/alerts/test', {}); toast('测试消息已发送'); } catch (e) { toast('发送失败：' + e.message, true); } } }, '发送测试消息'),
        h('button', { class: 'btn pri', onclick: async () => { try { await api('PUT', '/api/admin/alerts', val()); toast('已保存'); await loadAdmin(); } catch (e) { toast(e.message, true); } } }, '保存'))),
  ]);
}

async function adminSecurity() {
  const s = adminData.settings;
  const title = h('input', { type: 'text', value: s.title });
  const termSw = sw(s.terminal_enabled, async e => {
    try { await api('PUT', '/api/admin/settings', { title: s.title, terminal_enabled: e.target.checked, ping_interval_s: s.ping_interval_s }); toast(e.target.checked ? '已开启全局网页终端' : '已关闭全局网页终端'); await loadAdmin(); render(); } catch (err) { toast(err.message, true); e.target.checked = !e.target.checked; }
  });
  adminShell('security', [
    h('h2', { style: { marginTop: 0 } }, '安全与设置'),
    h('div', { class: 'panel', style: { marginBottom: '14px' } },
      h('div', { class: 'row' }, termSw, h('b', null, '允许网页 root 终端（全局开关）'), h('span', { class: s.terminal_enabled ? 'warn' : 'mute' }, s.terminal_enabled ? '当前：开启' : '当前：关闭')),
      h('div', { class: 'warnbox', style: { marginTop: '12px' } }, '网页终端需要同时满足四个条件才能使用：', h('br'),
        '① 此全局开关开启　② 单台机器的开关开启　③ 该机器安装 agent 时使用了 --terminal（以 root 运行）　④ 管理员已通过 GitHub 登录。', h('br'),
        '标准安装的 agent 以低权限用户运行，并启用了 systemd 沙箱，即使面板被攻破也无法在这些机器上执行命令。每次打开终端都会写入审计日志，并发送 Telegram 通知。不用时建议关闭此开关。')),
    h('div', { class: 'panel stack', style: { display: 'grid', gap: '12px' } },
      h('div', { class: 'grid2' }, h('label', { class: 'f' }, '站点标题', title), h('label', { class: 'f' }, '管理员（GitHub）', h('input', { type: 'text', value: s.admin_login, disabled: true }))),
      h('div', { class: 'help' }, '管理员绑定在 GitHub 用户的数字 ID 上（即使对方改了用户名，也无法冒用）。如需更换管理员，在服务器上执行：argus-server reset-admin，然后重启服务，再用新的初始化码重新绑定。'),
      h('div', { class: 'row' }, h('div', { class: 'spacer' }), h('button', { class: 'btn pri', onclick: async () => { try { await api('PUT', '/api/admin/settings', { title: title.value, terminal_enabled: s.terminal_enabled, ping_interval_s: s.ping_interval_s }); toast('已保存'); await loadMe(); } catch (e) { toast(e.message, true); } } }, '保存'))),
  ]);
}

async function adminAudit() {
  const list = await api('GET', '/api/admin/audit');
  adminShell('audit', [h('h2', { style: { marginTop: 0 } }, '审计日志'),
    h('div', { class: 'panel' }, h('table', { class: 't' }, h('thead', null, h('tr', null, ['时间', '操作者', 'IP', '操作', '详情'].map(x => h('th', null, x)))),
      h('tbody', null, (list || []).map(e => h('tr', null, h('td', { class: 'mono' }, new Date(e.at).toLocaleString('zh-CN', { hour12: false })), h('td', null, e.actor), h('td', { class: 'mono' }, e.ip),
        h('td', { class: /denied|bad/.test(e.action) ? 'bad' : /terminal/.test(e.action) ? 'warn' : '' }, e.action), h('td', { class: 'mute' }, e.detail))))))]);
}

// ---------------------------------------------------------------- terminal
function loadScript(src) { return new Promise((res, rej) => { if (document.querySelector(`script[src="${src}"]`)) return res(); const s = h('script', { src }); s.onload = res; s.onerror = rej; document.body.append(s); }); }
function loadCss(href) { if (!document.querySelector(`link[href="${href}"]`)) document.head.append(h('link', { rel: 'stylesheet', href })); }
route(/^\/term\/([a-z0-9]+)$/, async (id) => {
  if (!state.me.admin) { location.hash = '#/'; return; }
  loadCss('/static/vendor/xterm.css');
  await loadScript('/static/vendor/xterm.js'); await loadScript('/static/vendor/addon-fit.js');
  const ov = await api('GET', '/api/overview'); const s = ov.servers.find(x => x.id === id) || { name: id };
  const status = h('span', { class: 'mute' }, '连接中…');
  const box = h('div', { id: 'term' });
  $('#app').replaceChildren(h('div', { class: 'row', style: { marginBottom: '10px' } }, h('a', { href: '#/server/' + id, class: 'mute' }, '← 返回'), h('b', null, '🖥 ' + s.name), status), h('div', { class: 'term-wrap' }, box));
  const term = new Terminal({ cursorBlink: true, fontSize: 14, fontFamily: 'ui-monospace, Menlo, Consolas, monospace', theme: { background: '#000000' }, scrollback: 5000 });
  const fit = new FitAddon.FitAddon(); term.loadAddon(fit); term.open(box); fit.fit(); term.focus();
  let ws;
  try {
    const { sid } = await api('POST', `/api/admin/servers/${id}/terminal`, {});
    ws = new WebSocket(`${location.protocol === 'https:' ? 'wss' : 'ws'}://${location.host}/api/admin/term?sid=${sid}`);
  } catch (e) { status.textContent = '无法打开终端：' + e.message; status.className = 'bad'; return; }
  ws.binaryType = 'arraybuffer';
  const enc = new TextEncoder();
  const sendSize = () => { if (ws.readyState === 1) ws.send(JSON.stringify({ t: 'resize', c: term.cols, r: term.rows })); };
  ws.onopen = () => { status.textContent = '已连接（30 分钟无操作自动断开）'; status.className = 'ok'; setTimeout(sendSize, 300); };
  ws.onmessage = ev => term.write(new Uint8Array(ev.data));
  ws.onclose = ev => { status.textContent = '连接已关闭' + (ev.reason ? '：' + ev.reason : ''); status.className = 'mute'; term.write('\r\n\x1b[90m[session closed]\x1b[0m\r\n'); };
  const d1 = term.onData(d => { if (ws.readyState === 1) ws.send(enc.encode(d)); });
  const d2 = term.onResize(sendSize);
  const onR = () => fit.fit(); addEventListener('resize', onR);
  state.cleanup.push(() => { d1.dispose(); d2.dispose(); removeEventListener('resize', onR); try { ws.close(); } catch (e) { /* */ } term.dispose(); });
});

// ---------------------------------------------------------------- boot
(async () => {
  try { await loadMe(); } catch (e) { /* public view still works */ state.me = { admin: false }; }
  await osIconsReady;
  render();
})();
