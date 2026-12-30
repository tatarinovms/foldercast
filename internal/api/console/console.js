'use strict';

const $ = id => document.getElementById(id);
const text = (id, value) => { $(id).textContent = value; };
const node = (tag, value, className) => {
  const element = document.createElement(tag);
  if (value !== undefined) element.textContent = value;
  if (className) element.className = className;
  return element;
};
const button = (label, action) => {
  const b = node('button', label);
  b.type = 'button';
  b.addEventListener('click', action);
  return b;
};
const pages = { 'on-air': 'On Air', library: 'Library', schedule: 'Schedule', history: 'History', settings: 'Settings' };
const errors = {
  authentication_required: 'Sign in again to use the console.',
  invalid_origin: 'Use the exact local address or configured private HTTPS address.',
  invalid_settings: 'Invalid settings. Check the ranges and whether the requested output or monitor is configured.',
  settings_locked: 'A setting is managed by the environment or YAML structure. Reload before editing.',
  settings_storage_unavailable: 'YAML is not writable by the panel or changed outside it. Check the service configuration and restart if needed.',
  no_active_item: 'There is no active item to skip.',
  rescan_pending: 'A rescan is already pending.',
  invalid_queue: 'The queue includes tracks that are no longer in the library, or is over the limit.',
  queue_save_failed: 'The queue could not be written. Check service storage.'
};
let view = 'on-air', live = null, draft = null, draftBase = '', queueLimit = 0;
let lookup = { offset: 0, q: '', pageSize: 50 };
let queueRead = 0, libraryRead = 0, saving = false, polling = false, skipPending = false, rescanPending = false;
let scanStamp = '', statusOnline = true;
const queueKey = entries => JSON.stringify(entries.map(entry => entry.id));
const stale = () => draft !== null && live !== null && draftBase !== queueKey(live);

function feedback(message, error = false) {
  text('feedback', message);
  $('feedback').dataset.error = String(error);
  $('feedback').hidden = !message;
}
function showError(error) { feedback(error.message || 'Console request failed.', true); }

async function request(path, options = {}) {
  const response = await fetch('/api/admin/' + path, { cache: 'no-store', credentials: 'same-origin', ...options });
  if (!response.ok) {
    const data = await response.json().catch(() => ({}));
    throw new Error(errors[data.error] || `Console request failed (${response.status}).`);
  }
  if (response.status === 202 || response.status === 204) return null;
  return response.json();
}
const time = value => value ? new Date(value).toLocaleString() : '—';
function elapsed(value) {
  if (!Number.isFinite(value)) return '—';
  const s = Math.max(0, Math.floor(value));
  const hh = Math.floor(s / 3600), mm = Math.floor(s / 60) % 60;
  const pad = x => String(x).padStart(2, '0');
  return hh ? `${hh}:${pad(mm)}:${pad(s % 60)}` : `${mm}:${pad(s % 60)}`;
}

function renderStatus(status) {
  const states = { streaming: 'On air · Streaming', fallback: 'On air · Fallback', reconnecting: 'Connecting…', error: 'Stream error' };
  $('air-state').dataset.state = status.stream_state;
  text('air-state', states[status.stream_state] || 'Unknown state');
  text('version', `Foldercast · ${status.version}`);
  const item = status.jingle ? 'Station jingle' : status.now_playing || status.current_track;
  text('current', status.mode === 'fallback' ? 'Fallback playout' : item || 'No active track');
  text('elapsed', item ? elapsed(status.position_seconds) : '—');
  const notes = { operator: 'Operator queue', rotation: 'Scheduled rotation', resume: 'Interrupted item will resume first', jingle: 'Scheduled insertion', at_boundary: 'A new rotation draw is due', unavailable: 'No eligible tracks' };
  text('next', status.next_track || (status.next_kind === 'jingle' ? 'Station jingle' : status.next_kind === 'at_boundary' ? 'Selected at item boundary' : '—'));
  text('next-detail', notes[status.next_kind] || '');
  text('uptime', elapsed(status.uptime_seconds));
  text('restarts', String(status.ffmpeg_restarts));
  text('progress', time(status.last_progress_at));
  text('last-scan', time(status.last_rescan));
  $('skip').disabled = skipPending || !status.can_skip;
  $('rescan').disabled = rescanPending || status.rescan_pending;
  text('rescan', status.rescan_pending ? 'Scanning…' : 'Rescan');
  const diagnostics = { ffmpeg_start_failed: 'Encoder failed to start.', ffmpeg_exited: 'Encoder exited; reconnecting.', ffmpeg_stalled: 'Encoder output stopped advancing.', library_scan_failed: 'A library folder could not be scanned.' };
  const messages = [status.last_error, status.scan_error].filter(Boolean).map(code => diagnostics[code] || 'A service operation failed.');
  $('diagnostics').hidden = !messages.length;
  text('diagnostics', messages.join(' '));
  if (scanStamp !== status.last_rescan && view === 'library') loadLibrary();
  scanStamp = status.last_rescan;
}

async function loadStatus() {
  try {
    renderStatus(await request('on-air'));
    if (!statusOnline) feedback('Connection restored.');
    statusOnline = true;
  } catch (error) {
    $('air-state').dataset.state = 'error';
    text('air-state', 'Monitor unavailable');
    $('skip').disabled = $('rescan').disabled = true;
    if (statusOnline) showError(error);
    statusOnline = false;
  }
}
async function loadQueue() {
  const id = ++queueRead;
  try {
    const data = await request('queue');
    if (id !== queueRead) return;
    if (JSON.stringify(live) !== JSON.stringify(data.entries) || queueLimit !== data.limit) {
      live = data.entries;
      queueLimit = data.limit;
      renderQueue();
    }
  } catch (error) {
    if (id === queueRead && live === null) text('queue-empty', error.message);
  }
}
function renderQueue(focusRow = -1, focusAction = 0) {
  const entries = draft || live || [];
  const list = $('queue-list');
  list.replaceChildren();
  $('queue-empty').hidden = entries.length > 0;
  text('queue-empty', live === null ? 'Loading queue…' : 'No overrides. Automated rotation continues.');
  text('queue-count', live === null ? '—' : `${entries.length} / ${queueLimit}`);
  $('queue-edit').hidden = draft !== null;
  $('queue-edit').disabled = live === null;
  $('queue-save').hidden = $('queue-cancel').hidden = draft === null;
  $('queue-save').disabled = saving || stale() || entries.some(entry => !entry.name);
  $('queue-cancel').disabled = saving;
  $('queue-stale').hidden = !stale();
  for (const [i, entry] of entries.entries()) {
    const row = node('li');
    const label = node('div');
    label.append(node('small', `#${i + 1}`), node('strong', entry.name || 'Track no longer indexed'));
    row.append(label);
    if (draft) {
      const actions = node('div', undefined, 'item-actions');
      const up = button('↑', () => move(i, -1));
      const down = button('↓', () => move(i, 1));
      const remove = button('Remove', () => { draft.splice(i, 1); renderQueue(Math.min(i, draft.length - 1), 2); });
      up.setAttribute('aria-label', `Move item ${i + 1} up`);
      down.setAttribute('aria-label', `Move item ${i + 1} down`);
      remove.setAttribute('aria-label', `Remove item ${i + 1}`);
      up.disabled = saving || i === 0;
      down.disabled = saving || i + 1 === entries.length;
      remove.disabled = saving;
      actions.append(up, down, remove);
      row.append(actions);
    }
    list.append(row);
  }
  if (focusRow >= 0) {
    const buttons = list.children[focusRow]?.querySelectorAll('button');
    const target = buttons?.[focusAction];
    (target && !target.disabled ? target : buttons?.[2])?.focus();
  }
}
function move(i, step) {
  [draft[i], draft[i + step]] = [draft[i + step], draft[i]];
  renderQueue(i + step, step < 0 ? 0 : 1);
}
function editQueue() {
  if (draft || live === null) return;
  draftBase = queueKey(live);
  draft = live.slice();
  renderQueue();
}
function addTrack(track) {
  if (live === null || saving) { feedback('Wait for the operator queue to load.', true); return; }
  editQueue();
  if (stale() || draft.length >= queueLimit) { feedback('Queue changed or is full. Review the queue before adding tracks.', true); return; }
  draft.push(track);
  renderQueue();
  feedback('Track added to draft. Save queue to apply live.');
}

async function loadLibrary() {
  const id = ++libraryRead;
  const params = new URLSearchParams({ offset: lookup.offset, q: lookup.q });
  try {
    const data = await request('library?' + params);
    if (id !== libraryRead || view !== 'library') return;
    if (data.offset >= data.total && data.offset > 0) { lookup.offset = 0; loadLibrary(); return; }
    lookup.pageSize = data.page_size;
    const list = $('tracks');
    list.replaceChildren();
    text('track-count', data.total ? `${data.offset + 1}–${data.offset + data.tracks.length} / ${data.total}` : 'No matching tracks');
    $('prev-page').disabled = data.offset === 0;
    $('next-page').disabled = data.offset + data.tracks.length >= data.total;
    for (const track of data.tracks) {
      const row = node('li'), label = node('div');
      label.append(node('strong', track.name), node('small', track.folder));
      const add = button('Add', () => addTrack(track));
      add.setAttribute('aria-label', `Add ${track.name} to queue draft`);
      row.append(label, add);
      list.append(row);
    }
  } catch (error) { if (id === libraryRead && view === 'library') showError(error); }
}

async function loadDetail(tab) {
  try {
    const data = await request(tab);
    if (view !== tab) return;
    if (tab === 'schedule') {
      text('schedule-summary', `${data.timezone} · Current automatic program: ${data.active_rotation || 'library order'} · ${data.active_folders.join(', ') || 'all folders'}. Blocks apply at item boundaries.`);
      const list = $('schedule-list');
      list.replaceChildren();
      if (!data.week.length) list.append(node('li', 'No weekly blocks; the default rotation is used.'));
      for (const b of data.week) {
        const row = node('li'), label = node('div');
        label.append(node('strong', `${b.days.join(', ')} · ${b.start}–${b.end}`), node('small', `${b.folders.join(', ') || 'All folders'} · ${b.rotation || 'Default rotation'}`));
        row.append(label, node('span', `Priority ${b.priority}`, 'count'));
        list.append(row);
      }
    } else if (tab === 'history') {
      const list = $('history-list');
      list.replaceChildren();
      if (!data.length) list.append(node('li', 'No playback history yet.'));
      for (const entry of data) {
        const row = node('li');
        row.append(node('strong', entry.name || 'Track no longer indexed'), node('small', time(entry.at)));
        list.append(row);
      }
    }
  } catch (error) { if (view === tab) showError(error); }
}

const settingGroups = [
  ['RTMP', [
    ['rtmp.disabled', 'Disable RTMP output', 'Requires HTTP audio to be configured and enabled; enabling RTMP uses the existing destination.']
  ]],
  ['Audio & jingles', [
    ['audio.shuffle', 'Shuffle library'],
    ['audio.rescan_interval', 'Rescan interval', '5s–24h (e.g. 1m).'],
    ['audio.jingle_every_n_tracks', 'Jingle every N tracks', '0–1000; 0 disables count-based inserts.'],
    ['audio.processing.normalize_lufs', 'Loudness target (LUFS)', '−30 to −5; 0 disables.'],
    ['audio.processing.limiter_dbfs', 'Peak limiter (dBFS)', '−12 to −1; 0 disables.'],
    ['audio.processing.fade_duration', 'Fade duration', '1ms–100ms; 0s disables.']
  ]],
  ['Video', [
    ['video.width', 'Width (px)', 'Even, 160–1920.'],
    ['video.height', 'Height (px)', 'Even, 120–1080.'],
    ['video.fps', 'Frames per second', '1–60.']
  ]],
  ['Uptime Kuma', [
    ['uptime_kuma.enabled', 'Enable Kuma', 'Requires an existing push URL.'],
    ['uptime_kuma.interval', 'Push interval', '10s–24h.'],
    ['uptime_kuma.timeout', 'Request timeout', '1s–30s.'],
    ['uptime_kuma.fallback_alert_delay', 'Fallback alert delay', '1s–24h; 0s keeps healthy fallback up.']
  ]]
];
let settings = null, settingsBusy = false;
const settingID = key => 'setting-' + key;

function renderSettings(data) {
  settings = data;
  $('settings-pending').hidden = !data.pending_restart;
  text('settings-message', data.editable ? 'Edit the saved values below. Locked fields are managed outside the panel.' : 'Read-only: Settings writes are disabled, the YAML cannot safely be replaced, or all fields are locked.');
  const list = $('settings-fields');
  list.replaceChildren();
  for (const [title, fields] of settingGroups) {
    const group = node('fieldset');
    group.append(node('legend', title));
    for (const [key, label, hint] of fields) {
      const value = data.values[key], locked = Boolean(data.locked[key]);
      const row = node('div', undefined, 'setting-row'), input = node('input'), name = node('label', label);
      input.id = name.htmlFor = settingID(key);
      input.type = typeof value === 'boolean' ? 'checkbox' : typeof value === 'number' ? 'number' : 'text';
      if (input.type === 'checkbox') input.checked = value;
      else input.value = value;
      if (input.type === 'text') { input.maxLength = 32; input.spellcheck = false; }
      if (input.type === 'number') input.inputMode = 'numeric';
      row.append(name, input);
      if (hint || locked) {
        const note = node('small', [hint, locked ? 'Read-only.' : ''].filter(Boolean).join(' '));
        note.id = input.id + '-hint';
        input.setAttribute('aria-describedby', note.id);
        row.append(note);
      }
      group.append(row);
    }
    list.append(group);
  }
  const active = $('settings-list');
  active.replaceChildren();
  for (const [key, title] of [['audio', 'Audio'], ['video', 'Video'], ['encoder', 'Encoder'], ['monitoring', 'Monitoring']]) {
    const group = node('div'), fields = node('dl');
    group.append(node('h3', title), fields);
    for (const [name, value] of Object.entries(data[key])) {
      const field = node('div');
      field.append(node('dt', name.replaceAll('_', ' ')), node('dd', Array.isArray(value) ? value.join(', ') : typeof value === 'boolean' ? (value ? 'Yes' : 'No') : String(value)));
      fields.append(field);
    }
    active.append(group);
  }
}

function settingsPatch() {
  const patch = {};
  if (!settings?.editable) return patch;
  for (const [key, value] of Object.entries(settings.values)) {
    const input = $(settingID(key));
    if (!input || settings.locked[key]) continue;
    const updated = typeof value === 'boolean' ? input.checked : typeof value === 'number' ? input.valueAsNumber : input.value.trim();
    if (updated !== value) patch[key] = updated;
  }
  return patch;
}

function syncSettingsControls() {
  $('settings-reload').disabled = settingsBusy;
  $('settings-save').disabled = settingsBusy || !Object.keys(settingsPatch()).length;
  for (const input of $('settings-fields').querySelectorAll('input')) {
    input.disabled = settingsBusy || !settings.editable || Boolean(settings.locked[input.id.slice('setting-'.length)]);
  }
}

async function loadSettings() {
  if (settingsBusy) return;
  settingsBusy = true;
  syncSettingsControls();
  try { renderSettings(await request('settings')); }
  catch (error) { text('settings-message', error.message); }
  finally { settingsBusy = false; syncSettingsControls(); }
}

$('settings-form').addEventListener('input', syncSettingsControls);
$('settings-reload').addEventListener('click', loadSettings);
$('settings-form').addEventListener('submit', async event => {
  event.preventDefault();
  const patch = settingsPatch();
  if (settingsBusy || !Object.keys(patch).length) return;
  if (Object.values(patch).some(value => value === '' || (typeof value === 'number' && !Number.isSafeInteger(value)))) {
    text('settings-message', 'Enter a whole number or duration in each changed field.');
    return;
  }
  settingsBusy = true;
  syncSettingsControls();
  try {
    const data = await request('settings', { method: 'PATCH', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(patch) });
    renderSettings(data);
    if (!data.pending_restart) text('settings-message', 'Saved values match the running settings. No restart is pending.');
  } catch (error) { text('settings-message', error.message); }
  finally { settingsBusy = false; syncSettingsControls(); }
});

function navigate() {
  const tab = location.hash.slice(1);
  if (tab === 'workspace' || tab === 'queue') return;
  view = Object.hasOwn(pages, tab) ? tab : 'on-air';
  text('page-title', pages[view]);
  for (const panel of document.querySelectorAll('[data-view]')) panel.hidden = panel.dataset.view !== view;
  for (const link of document.querySelectorAll('nav a')) {
    if (link.hash === '#' + view) link.setAttribute('aria-current', 'page');
    else link.removeAttribute('aria-current');
  }
  $('queue').hidden = view !== 'on-air' && view !== 'library';
  $('browse').hidden = view === 'library';
  if (view === 'library') loadLibrary();
  else if (view === 'settings') { if (!settings) loadSettings(); }
  else if (view !== 'on-air') loadDetail(view);
}

$('queue-edit').addEventListener('click', () => { editQueue(); $('queue-save').focus(); });
$('queue-cancel').addEventListener('click', () => { draft = null; feedback('Draft discarded.'); renderQueue(); $('queue-edit').focus(); });
$('queue-save').addEventListener('click', async () => {
  if (!draft || saving || stale()) return;
  saving = true;
  renderQueue();
  try {
    await request('queue', { method: 'PUT', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ ids: draft.map(entry => entry.id) }) });
    ++queueRead;
    live = draft;
    draft = null;
    feedback('Queue saved and applied live.');
    await loadQueue();
  } catch (error) { showError(error); }
  finally { saving = false; renderQueue(); }
});
$('search-form').addEventListener('submit', event => { event.preventDefault(); lookup.q = $('search').value; lookup.offset = 0; loadLibrary(); });
$('prev-page').addEventListener('click', () => { lookup.offset = Math.max(0, lookup.offset - lookup.pageSize); loadLibrary(); });
$('next-page').addEventListener('click', () => { lookup.offset += lookup.pageSize; loadLibrary(); });
$('history-refresh').addEventListener('click', () => loadDetail('history'));
$('skip').addEventListener('click', async () => {
  skipPending = $('skip').disabled = true;
  try { await request('skip', { method: 'POST' }); feedback('Skip accepted.'); }
  catch (error) { showError(error); }
  finally { skipPending = false; await loadStatus(); }
});
$('rescan').addEventListener('click', async () => {
  rescanPending = $('rescan').disabled = true;
  try { await request('rescan', { method: 'POST' }); feedback('Rescan requested.'); }
  catch (error) { showError(error); }
  finally { rescanPending = false; await loadStatus(); }
});
async function poll() {
  if (polling) return;
  polling = true;
  try { await Promise.all([loadStatus(), loadQueue()]); }
  finally { polling = false; }
}
window.addEventListener('hashchange', navigate);
navigate();
poll();
setInterval(poll, 2000);
