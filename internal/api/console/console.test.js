'use strict';

const assert = require('node:assert/strict');
const { readFileSync } = require('node:fs');
const { join } = require('node:path');
const { test } = require('node:test');
const { runInNewContext } = require('node:vm');

// A minimal DOM double tests the Settings state transitions without downloading
// a browser. The Go integration tests separately exercise the real REST routes.
class Element {
  constructor(tag = 'div') {
    this.tag = tag;
    this.children = [];
    this.dataset = {};
    this.events = {};
    this.hidden = false;
    this.disabled = false;
  }
  get valueAsNumber() { return this.value === '' ? NaN : Number(this.value); }
  append(...items) { this.children.push(...items); }
  replaceChildren(...items) { this.children = items; }
  setAttribute() {}
  addEventListener(name, fn) { this.events[name] = fn; }
  querySelectorAll(tag) {
    return this.children.flatMap(child => [...(child.tag === tag ? [child] : []), ...child.querySelectorAll(tag)]);
  }
}

const settle = () => new Promise(resolve => setImmediate(resolve));
const patchResponse = values => ({
  editable: true, pending_restart: values['video.width'] !== 1280, values,
  locked: { 'video.fps': true }, audio: {}, video: { width: 1280, fps: 30 }, encoder: {}, monitoring: {}
});

test('Settings submits only changed typed values and keeps restart manual', async () => {
  const elements = new Map();
  const $ = id => {
    if (id.startsWith('setting-')) return elements.get('settings-fields')?.querySelectorAll('input').find(input => input.id === id);
    if (!elements.has(id)) elements.set(id, new Element());
    return elements.get(id);
  };
  let values = { 'video.width': 1280, 'video.fps': 30, 'audio.shuffle': false };
  let fail = true;
  const changes = [];
  const fetch = async (path, options) => {
    let body;
    if (path.endsWith('/settings')) {
      if (options.method === 'PATCH') {
        const patch = JSON.parse(options.body);
        changes.push(patch);
        if (fail) return { ok: false, status: 503, json: async () => ({ error: 'settings_storage_unavailable' }) };
        values = { ...values, ...patch };
      }
      body = patchResponse(values);
    } else if (path.endsWith('/queue')) body = { entries: [], limit: 100 };
    else if (path.endsWith('/on-air')) body = {};
    else assert.fail(`Unexpected operation: ${path}`);
    return { ok: true, status: 200, json: async () => body };
  };
  runInNewContext(readFileSync(join(__dirname, 'console.js'), 'utf8'), {
    document: { getElementById: $, createElement: tag => new Element(tag), querySelectorAll: () => [] },
    window: { addEventListener() {} }, location: { hash: '#settings' }, fetch, setInterval() {}
  });
  await settle();
  assert.equal($('setting-video.fps').disabled, true);
  assert.equal($('settings-save').disabled, true);
  assert.equal($('settings-pending').hidden, true);
  const submit = () => $('settings-form').events.submit({ preventDefault() {} });
  $('setting-video.width').value = '640';
  $('setting-audio.shuffle').checked = true;
  $('settings-form').events.input();
  assert.equal($('settings-save').disabled, false);
  await submit();
  assert.match($('settings-message').textContent, /YAML is not writable/);
  assert.equal($('setting-video.width').value, '640');
  assert.equal($('settings-pending').hidden, true);
  fail = false;
  await submit();
  assert.deepEqual(changes, [{ 'video.width': 640, 'audio.shuffle': true }, { 'video.width': 640, 'audio.shuffle': true }]);
  assert.equal($('settings-pending').hidden, false);
  assert.equal($('settings-save').disabled, true);
  await $('settings-reload').events.click();
  assert.equal($('settings-pending').hidden, false);
  $('setting-video.width').value = '1280';
  $('setting-audio.shuffle').checked = false;
  await submit();
  assert.equal($('settings-pending').hidden, true);
  assert.match($('settings-message').textContent, /No restart is pending/);
});
