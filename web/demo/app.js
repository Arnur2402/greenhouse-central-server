'use strict';
// Временная демо-страница центрального сервера: чистый JS, без фреймворков и сборки.

const $ = (sel, root = document) => root.querySelector(sel);
const esc = (s) => String(s ?? '').replace(/[&<>"']/g, (c) => (
  { '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;' }[c]));

const S = {
  token: sessionStorage.getItem('gh_token'),
  user: null,
  meta: null,
  gh: new Map(),   // uid → теплица
  selected: null,  // uid открытой теплицы
  events: [],
  commands: [],
  ws: null,
  wsRetry: 1000,
  stopped: true,
};

const CARD_FIELDS = ['temp_in', 'rh_in', 'soil_moisture', 'water_level', 'ppfd'];
const SHORT = { temp_in: 'Температура', rh_in: 'Влажность', soil_moisture: 'Субстрат', water_level: 'Вода в баке', ppfd: 'Свет (PPFD)' };
const DECIMALS = { co2: 0, air_quality: 0, ppfd: 0, o2: 2, r_fr: 2, soil_ph: 2, soil_ec: 2, v_main: 2, vpd: 2 };
const QUALITY = { STALE: 'устарело', SENSOR_ERROR: 'ошибка датчика' };
const ALARMS = {
  LEAK: 'Протечка', LOW_WATER: 'Мало воды в баке', BROWNOUT: 'Просадка питания', SENSOR_ERROR: 'Ошибка датчика',
  CONFIG_ERROR: 'Ошибка конфигурации', WATCHDOG_RESET: 'Перезапуск по watchdog', DEVICE_OFFLINE: 'Нет связи с теплицей',
};
const EVENTS = {
  pump_start: 'Насос включён', pump_stop: 'Насос выключен', door_open: 'Дверь открыта', door_close: 'Дверь закрыта',
  mode_change: 'Смена режима', tank_refill: 'Бак долит',
};
const STATUSES = {
  SENT: 'отправлена', APPLIED: 'выполнена', REJECTED: 'отклонена', PENDING_OFFLINE: 'теплица офлайн',
  EXPIRED: 'не доставлена', TIMEOUT: 'нет ответа',
};
// режимы, которые роль может включить (сервер проверяет то же самое)
const MODES_BY_ROLE = {
  STUDENT: ['IDLE', 'MANUAL', 'AUTO'],
  TEACHER: ['IDLE', 'MANUAL', 'AUTO', 'EXPERIMENT'],
  ENGINEER: ['IDLE', 'MANUAL', 'AUTO', 'EXPERIMENT', 'SERVICE'],
};

// ---------- сервер ----------

async function api(method, path, body) {
  const headers = {};
  if (S.token) headers.Authorization = 'Bearer ' + S.token;
  if (body !== undefined) headers['Content-Type'] = 'application/json';
  const res = await fetch(path, { method, headers, body: body !== undefined ? JSON.stringify(body) : undefined });
  if (res.status === 401 && path !== '/api/auth/login') {
    logout();
    throw new Error('Сессия истекла, войдите снова');
  }
  const data = res.status === 204 ? null : await res.json().catch(() => null);
  if (!res.ok) throw new Error((data && data.error) || 'Ошибка ' + res.status);
  return data;
}

function toast(text, isError) {
  const el = document.createElement('div');
  el.className = 'toast' + (isError ? ' err' : '');
  el.textContent = text;
  $('#toasts').append(el);
  setTimeout(() => el.remove(), 4500);
}

// ---------- вход ----------

$('#login-form').addEventListener('submit', async (ev) => {
  ev.preventDefault();
  $('#login-error').textContent = '';
  try {
    const r = await api('POST', '/api/auth/login', { login: $('#login-name').value, password: $('#login-pass').value });
    S.token = r.token;
    sessionStorage.setItem('gh_token', r.token);
    $('#login-pass').value = '';
    await start();
  } catch (e) {
    $('#login-error').textContent = e.message;
  }
});

$('#logout').addEventListener('click', logout);

function logout() {
  S.token = null;
  S.stopped = true;
  sessionStorage.removeItem('gh_token');
  if (S.ws) S.ws.close();
  closeDetail();
  $('#app').classList.add('hidden');
  $('#login').classList.remove('hidden');
}

async function start() {
  const me = await api('GET', '/api/auth/me');
  S.user = me.user;
  S.meta = await api('GET', '/api/meta');
  S.fields = new Map([...S.meta.fields, ...(S.meta.derived || [])].map((f) => [f.name, f]));
  await loadAll();
  $('#who').textContent = `${S.user.full_name || S.user.login} · ${S.user.role}`;
  $('#login').classList.add('hidden');
  $('#app').classList.remove('hidden');
  S.stopped = false;
  connectLive();
}

async function loadAll() {
  const list = await api('GET', '/api/greenhouses');
  S.gh = new Map(list.map((g) => [g.uid, g]));
  renderGrid();
}

// ---------- живые данные ----------

function connectLive() {
  if (S.stopped) return;
  const proto = location.protocol === 'https:' ? 'wss' : 'ws';
  const ws = new WebSocket(`${proto}://${location.host}/ws/live?token=${encodeURIComponent(S.token)}`);
  S.ws = ws;
  ws.onopen = () => {
    S.wsRetry = 1000;
    setLive(true);
    loadAll().then(() => S.selected && refreshDetail()).catch(() => {});
  };
  ws.onmessage = (ev) => {
    try { onLive(JSON.parse(ev.data)); } catch (e) { console.error(e); }
  };
  ws.onclose = (ev) => {
    setLive(false);
    if (S.stopped) return;
    if (ev.code === 1008) { // сервер закрыл: токен истёк или отозван
      logout();
      $('#login-error').textContent = 'Сессия завершена, войдите снова';
      return;
    }
    setTimeout(connectLive, S.wsRetry);
    S.wsRetry = Math.min(S.wsRetry * 2, 15000);
  };
}

function setLive(on) {
  $('#live-dot').classList.toggle('on', on);
  $('#live-text').textContent = on ? 'данные в реальном времени' : 'нет связи с сервером';
}

function onLive(m) {
  const g = S.gh.get(m.device_uid);
  if (!g) {
    if (m.device_uid) loadAll().catch(() => {}); // появилась новая теплица
    return;
  }
  const d = m.data;
  const open = S.selected === g.uid;
  switch (m.type) {
    case 'device_status':
      g.status = d.status;
      g.last_seen = d.last_seen;
      g.channels_stale = d.status !== 'ONLINE';
      g.latest_stale = g.channels_stale;
      if (open) { renderChannels(g); renderReadings(g); }
      break;
    case 'telemetry':
      // досланные после обрыва кадры старше уже показанного — последним значением не считаются
      if (g.latest && d.ts < g.latest.ts) return;
      g.latest = d;
      g.last_seen = m.ts;
      if (open) renderReadings(g);
      break;
    case 'state':
      g.mode = d.mode;
      g.channels = g.channels || {};
      for (const [id, st] of Object.entries(d.channels || {})) g.channels[id] = st;
      if (open) { renderModes(g); renderChannels(g); }
      break;
    case 'alarm':
      g.active_alarms = (g.active_alarms || []).filter((a) => a.id !== d.id);
      if (!d.closed_at) g.active_alarms.unshift(d);
      if (open) renderAlarms(g);
      break;
    case 'command_update':
      if (open) { upsert(S.commands, d); renderCommands(); }
      if (d.status === 'REJECTED') toast(`${g.name}: команда отклонена — ${d.reason || 'без причины'}`, true);
      if (d.status === 'TIMEOUT') toast(`${g.name}: теплица не ответила на команду`, true);
      return;
    case 'event':
      if (open) { S.events.unshift(d); S.events.length = Math.min(S.events.length, 30); renderEvents(); }
      return;
    default:
      return;
  }
  renderCard(g);
  renderSummary();
  if (open) renderHead(g);
}

function upsert(list, item) {
  const i = list.findIndex((x) => x.id === item.id);
  if (i < 0) list.unshift(item);
  // ответ на POST (SENT) может прийти позже live-обновления с итоговым статусом — итог не затираем
  else if (!(item.status === 'SENT' && list[i].status !== 'SENT')) list[i] = item;
  list.length = Math.min(list.length, 15);
}

// ---------- форматирование ----------

const time = (ms) => (ms ? new Date(ms).toLocaleTimeString('ru-RU') : '—');

// Значение с quality ≠ VALID никогда не показывается числом.
function value(name, pv) {
  if (!pv) return '<span class="bad">нет данных</span>';
  if (pv.quality !== 'VALID' || pv.value === null || pv.value === undefined) {
    return `<span class="bad">${esc(QUALITY[pv.quality] || pv.quality)}</span>`;
  }
  if (typeof pv.value === 'boolean') {
    if (name === 'door_open') return pv.value ? 'открыта' : 'закрыта';
    return pv.value ? 'ДА' : 'нет';
  }
  const f = S.fields.get(name) || {};
  const digits = name in DECIMALS ? DECIMALS[name] : 1;
  return `${pv.value.toFixed(digits)}${f.unit ? ` <small>${esc(f.unit)}</small>` : ''}`;
}

function alarmItem(a, withAck) {
  const canAck = withAck && !a.acked_at && S.user.role !== 'STUDENT';
  return `<li class="${esc(a.severity)}"><span><b>${esc(ALARMS[a.code] || a.code)}</b>${a.message ? ' — ' + esc(a.message) : ''}
    <span class="sub">с ${time(a.opened_at)}${a.cleared_at ? ' · причина устранена, ждёт подтверждения' : ''}${a.acked_at ? ' · подтверждена' : ''}</span></span>
    ${canAck ? `<button type="button" data-ack="${a.id}">Подтвердить</button>` : ''}</li>`;
}

function channelText(id, v) {
  if (v === undefined || v === null) return '—';
  if (id === 'PUMP_IRR') return v ? 'ВКЛ' : 'ВЫКЛ';
  return (v / 10).toFixed(1) + ' %';
}

// ---------- сетка ----------

function cardHTML(g) {
  const online = g.status === 'ONLINE';
  const alarms = g.active_alarms || [];
  const values = (g.latest && g.latest.values) || {};
  return `
    <div class="row"><h3>${esc(g.name)}</h3><span class="badge ${online ? 'online' : 'offline'}">${esc(g.status)}</span></div>
    <div class="row sub"><span>${esc(g.uid)}${g.student ? ' · ' + esc(g.student.full_name || g.student.login) : ''}</span>
      <span class="badge mode-${esc(g.mode)}">${esc(g.mode || 'нет режима')}</span></div>
    <dl class="metrics">${CARD_FIELDS.map((n) => `<div><dt>${SHORT[n]}</dt><dd>${value(n, values[n])}</dd></div>`).join('')}</dl>
    ${alarms.length ? `<ul class="alarms">${alarms.map((a) => alarmItem(a, false)).join('')}</ul>` : ''}
    <div class="sub">${online ? 'обновлено' : 'последние данные'}: ${time(g.latest ? g.latest.ts : g.last_seen)}</div>`;
}

function cardClass(g) {
  return 'card' + (g.status === 'ONLINE' ? '' : ' offline') + ((g.active_alarms || []).length ? ' alarm' : '');
}

function renderGrid() {
  const grid = $('#grid');
  grid.innerHTML = '';
  if (!S.gh.size) grid.innerHTML = '<p class="muted">Нет доступных теплиц.</p>';
  for (const g of S.gh.values()) {
    const el = document.createElement('article');
    el.id = 'card-' + g.uid;
    el.tabIndex = 0;
    el.dataset.uid = g.uid;
    el.className = cardClass(g);
    el.innerHTML = cardHTML(g);
    grid.append(el);
  }
  renderSummary();
}

function renderCard(g) {
  const el = document.getElementById('card-' + g.uid);
  if (!el) return;
  el.className = cardClass(g);
  el.innerHTML = cardHTML(g);
}

function renderSummary() {
  const all = [...S.gh.values()];
  const online = all.filter((g) => g.status === 'ONLINE').length;
  const alarms = all.reduce((n, g) => n + (g.active_alarms || []).length, 0);
  $('#summary').textContent = `Теплиц: ${all.length} · на связи: ${online} · активных аварий: ${alarms}`;
}

$('#grid').addEventListener('click', (ev) => {
  const card = ev.target.closest('.card');
  if (card) openDetail(card.dataset.uid);
});
$('#grid').addEventListener('keydown', (ev) => {
  if (ev.key === 'Enter' && ev.target.classList.contains('card')) openDetail(ev.target.dataset.uid);
});

// ---------- панель теплицы ----------

async function openDetail(uid) {
  S.selected = uid;
  S.events = [];
  S.commands = [];
  S.dli = null;
  const g = S.gh.get(uid);
  const channels = S.meta.channels;
  $('#detail').innerHTML = `
    <div class="row"><div><h2 id="d-name"></h2><div class="sub" id="d-sub"></div></div>
      <button type="button" id="d-close">Закрыть</button></div>
    <section><h4>Аварии</h4><ul class="alarms" id="d-alarms"></ul></section>
    <section><h4>Режим</h4><div class="modes" id="d-modes"></div>
      <div class="sub" style="margin-top:8px">Ручные команды теплица принимает только в режиме MANUAL.</div></section>
    <section><h4>Каналы: запрошено / подтверждено</h4>
      <div class="sub hidden" id="d-stale" style="margin-bottom:8px">Теплица не на связи: показано последнее известное состояние, команды не будут выполнены.</div>
      ${channels.map((c) => `
        <div class="channel" data-ch="${c.id}">
          <span class="name">${esc(c.title)}</span><span class="vals" id="d-vals-${c.id}"></span>
          ${c.id === 'PUMP_IRR'
            ? `<div><button type="button" data-pump="1">Включить</button> <button type="button" data-pump="0">Выключить</button></div>`
            : `<input type="range" min="${c.min}" max="${c.max}" step="10" value="0" aria-label="${esc(c.title)}">
               <div class="bar"><i id="d-bar-${c.id}"></i></div>`}
        </div>`).join('')}
    </section>
    <section><h4>Последние значения</h4><dl class="readings" id="d-readings"></dl></section>
    <section><h4>Команды</h4><ul class="log" id="d-commands"></ul></section>
    <section><h4>События</h4><ul class="log" id="d-events"></ul></section>`;
  $('#overlay').classList.remove('hidden');
  $('#detail').classList.remove('hidden');
  renderHead(g); renderAlarms(g); renderModes(g); renderChannels(g); renderReadings(g); renderCommands(); renderEvents();
  await refreshDetail();
}

async function refreshDetail() {
  const uid = S.selected;
  try {
    const [g, events, commands, dli, limits] = await Promise.all([
      api('GET', `/api/greenhouses/${uid}`),
      api('GET', `/api/greenhouses/${uid}/events?limit=30`),
      api('GET', `/api/greenhouses/${uid}/commands?limit=15`),
      api('GET', `/api/greenhouses/${uid}/dli`),
      api('GET', `/api/greenhouses/${uid}/limits`),
    ]);
    if (S.selected !== uid) return;
    S.gh.set(uid, g);
    S.events = events;
    S.commands = commands;
    S.dli = dli;
    S.limits = limits;
    renderCard(g); renderHead(g); renderAlarms(g); renderModes(g); renderChannels(g); renderReadings(g);
    renderCommands(); renderEvents();
  } catch (e) {
    toast(e.message, true);
  }
}

function closeDetail() {
  S.selected = null;
  $('#overlay').classList.add('hidden');
  $('#detail').classList.add('hidden');
}

$('#overlay').addEventListener('click', closeDetail);
document.addEventListener('keydown', (ev) => { if (ev.key === 'Escape') closeDetail(); });

function renderHead(g) {
  $('#d-name').textContent = g.name;
  $('#d-sub').innerHTML = `${esc(g.uid)} · <span class="badge ${g.status === 'ONLINE' ? 'online' : 'offline'}">${esc(g.status)}</span>
    · ПО ${esc(g.sw_version || '—')} / прошивка ${esc(g.fw_version || '—')}
    ${g.student ? ' · студент: ' + esc(g.student.full_name || g.student.login) : ''}`;
}

function renderAlarms(g) {
  const list = g.active_alarms || [];
  $('#d-alarms').innerHTML = list.length ? list.map((a) => alarmItem(a, true)).join('') : '<span class="muted">Активных аварий нет.</span>';
}

function renderModes(g) {
  const modes = MODES_BY_ROLE[S.user.role] || [];
  $('#d-modes').innerHTML = modes.map((m) =>
    `<button type="button" data-mode="${m}" class="${g.mode === m ? 'active' : ''}">${m}</button>`).join('') +
    (modes.includes(g.mode) ? '' : ` <span class="badge mode-${esc(g.mode)}">${esc(g.mode || '—')}</span>`);
}

function renderChannels(g) {
  // теплица не на связи: состояние каналов — последнее известное, а не текущее
  const stale = g.channels_stale || g.status !== 'ONLINE';
  $('#d-stale').classList.toggle('hidden', !stale);
  for (const c of S.meta.channels) {
    const st = (g.channels || {})[c.id] || {};
    const differ = st.requested !== st.confirmed;
    $(`#d-vals-${c.id}`).innerHTML = stale
      ? `<span class="bad">последнее известное: ${channelText(c.id, st.confirmed)}</span>`
      : `запрошено <b>${channelText(c.id, st.requested)}</b> · подтверждено <b class="${differ ? 'diff' : ''}">${channelText(c.id, st.confirmed)}</b>`;
    const bar = $(`#d-bar-${c.id}`);
    if (bar) bar.style.width = ((st.confirmed || 0) / c.max * 100) + '%';
    const slider = $(`.channel[data-ch="${c.id}"] input[type=range]`);
    // студенту ползунок ограничен пределами, которые задал преподаватель
    const lim = S.user.role === 'STUDENT' && S.limits && S.limits[c.id];
    if (slider && lim) { slider.min = lim.min; slider.max = lim.max; }
    if (slider && document.activeElement !== slider && !slider.dataset.busy) slider.value = st.requested || 0;
  }
}

function renderReadings(g) {
  const values = (g.latest && g.latest.values) || {};
  const derived = (g.latest && g.latest.derived) || {};
  $('#d-readings').innerHTML = (g.latest_stale || g.status !== 'ONLINE'
    ? `<div style="grid-column:1/-1" class="bad">Теплица не на связи: значения устарели (получены ${time(g.latest && g.latest.ts)})</div>` : '') +
    S.meta.fields.map((f) =>
    `<div><dt>${esc(f.title)}</dt><dd>${value(f.name, values[f.name])}</dd></div>`).join('') +
    (S.meta.derived || []).map((f) =>
      `<div><dt>${esc(f.title)}</dt><dd>${value(f.name, derived[f.name])}</dd></div>`).join('') +
    `<div><dt>DLI за 24 ч</dt><dd id="d-dli"><span class="bad">…</span></dd></div>`;
  renderDLI();
}

function renderDLI() {
  const el = $('#d-dli');
  if (!el || !S.dli) return;
  const d = S.dli;
  el.innerHTML = `${d.dli_mol_m2.toFixed(2)} <small>моль/м²</small>` +
    (d.complete ? '' : ` <span class="bad">неполный: данные за ${Math.round(d.coverage * 100)} %</span>`);
}

function renderCommands() {
  $('#d-commands').innerHTML = S.commands.length ? S.commands.map((c) => `
    <li><time>${time(c.created_at)}</time>
      <span class="grow">${c.mode ? 'режим ' + esc(c.mode) : esc(c.channel) + ' = ' + channelText(c.channel, c.value)}
        ${c.reason ? `<span class="sub">— ${esc(c.reason)}</span>` : ''}</span>
      <span class="st ${esc(c.status)}">${esc(STATUSES[c.status] || c.status)}</span></li>`).join('')
    : '<span class="muted">Команд ещё не было.</span>';
}

function renderEvents() {
  $('#d-events').innerHTML = S.events.length ? S.events.map((e) => {
    const obj = e.data && typeof e.data === 'object' && !Array.isArray(e.data) ? e.data : {};
    const data = Object.entries(obj).map(([k, v]) => `${k}: ${typeof v === 'object' ? JSON.stringify(v) : v}`).join(', ');
    return `<li><time>${time(e.ts)}</time><span class="grow">${esc(EVENTS[e.kind] || e.kind)}
      ${data ? `<span class="sub">(${esc(data)})</span>` : ''}</span></li>`;
  }).join('') : '<span class="muted">Событий нет.</span>';
}

async function sendCommand(body) {
  const uid = S.selected;
  try {
    const cmd = await api('POST', `/api/greenhouses/${uid}/commands`, body);
    if (S.selected === uid) { upsert(S.commands, cmd); renderCommands(); }
    if (cmd.status === 'PENDING_OFFLINE') toast('Теплица не на связи: команда не отправлена и выполнена не будет', true);
  } catch (e) {
    toast(e.message, true);
  }
}

$('#detail').addEventListener('click', async (ev) => {
  const t = ev.target;
  if (t.id === 'd-close') return closeDetail();
  if (t.dataset.mode) return sendCommand({ mode: t.dataset.mode });
  if (t.dataset.pump) return sendCommand({ channel: 'PUMP_IRR', value: Number(t.dataset.pump) });
  if (t.dataset.ack) {
    try {
      const a = await api('POST', `/api/alarms/${t.dataset.ack}/ack`);
      const g = S.gh.get(a.device_uid);
      if (g) {
        g.active_alarms = (g.active_alarms || []).map((x) => (x.id === a.id ? a : x));
        renderAlarms(g);
      }
    } catch (e) {
      toast(e.message, true);
    }
  }
});

// ползунок: пока тянут — показываем число, отпустили — отправляем команду
$('#detail').addEventListener('input', (ev) => {
  const row = ev.target.closest('.channel');
  if (!row || ev.target.type !== 'range') return;
  ev.target.dataset.busy = '1';
  $(`#d-vals-${row.dataset.ch}`).innerHTML = `будет запрошено <b>${channelText(row.dataset.ch, Number(ev.target.value))}</b>`;
});
$('#detail').addEventListener('change', async (ev) => {
  const row = ev.target.closest('.channel');
  if (!row || ev.target.type !== 'range') return;
  await sendCommand({ channel: row.dataset.ch, value: Number(ev.target.value) });
  delete ev.target.dataset.busy;
  ev.target.blur();
  const g = S.gh.get(S.selected);
  if (g) renderChannels(g);
});

// ---------- запуск ----------

if (S.token) {
  start().catch(() => logout());
}
