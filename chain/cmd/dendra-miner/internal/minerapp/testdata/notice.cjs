'use strict';
const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const vm = require('node:vm');

const source = fs.readFileSync(path.join(__dirname, '../ui/app.js'), 'utf8');
const settle = () => new Promise(resolve => setImmediate(resolve));

// One tab. The store is the browser's, shared by the tabs of one app address.
async function open(store, site, permission = 'default') {
  const tab = {asked: 0, shown: [], reads: 0, ticks: []};
  const button = {}, state = {textContent: ''};
  class Notification {
    constructor(title, options) {
      if (site.broken) throw new TypeError('Illegal constructor');
      tab.shown.push({title, ...options});
    }
    static async requestPermission() { tab.asked++; Notification.permission = site.answer || 'granted'; return Notification.permission; }
  }
  Notification.permission = permission;
  const nodes = {main: {dataset: {}}, '#notice-alert': button, '#notice-state': state};
  const ctx = {window: site.missing ? {} : {Notification}, BigInt,
    document: {hidden: true, querySelector: k => nodes[k], querySelectorAll: () => []},
    localStorage: {getItem: k => store.has(k) ? store.get(k) : null, setItem: (k, v) => store.set(k, String(v)), removeItem: k => store.delete(k)},
    setInterval: (f, every) => { tab.ticks.push({f, every}); },
    async fetch(url, options) {
      tab.reads++;
      assert.equal(url, '/notice');
      assert.deepEqual({...options}, {cache: 'no-store', credentials: 'same-origin', redirect: 'error'});
      if (site.down) throw Error('down');
      return {ok: !site.refused, json: async () => site.notice || {}};
    }};
  if (!site.missing) ctx.Notification = Notification;
  vm.runInNewContext(source, ctx);
  await settle();
  return Object.assign(tab, {button, state, click: async () => { await button.onclick(); await settle(); },
    tick: async () => { for (const t of tab.ticks) await t.f(); await settle(); }});
}

(async () => {
  const store = new Map();
  const site = {notice: {serial: '8', severity: 'warning', text: 'Update to v1.0.8.', title: 'Not ours', url: 'https://elsewhere.example'}};
  let tab = await open(store, site);
  await tab.tick();
  assert.deepEqual([tab.asked, tab.reads, tab.shown.length], [0, 0, 0], 'nothing happens before the click');

  await tab.click();
  assert.equal(tab.asked, 1);
  assert.deepEqual(tab.shown, [{title: 'Dendra project notice', body: 'warning · Update to v1.0.8.', tag: 'dendra-notice-8'}]);
  await tab.tick();
  const second = await open(store, site, 'granted');
  await second.tick();
  assert.deepEqual([tab.shown.length, second.shown.length, second.asked], [1, 0, 0], 'one notice was shown twice');
  assert.match(second.button.textContent, /^Stop/, 'the choice was lost with the tab');
  assert.ok(second.ticks.length === 1 && second.ticks[0].every >= 60000, 'the notice is read too often');

  // A cleared or expired notice, a damaged reply, then an older and a newer serial.
  for (const notice of [{}, {serial: 'x', severity: 'info', text: 'bad'}, {serial: '7', severity: 'info', text: 'older'}]) {
    site.notice = notice;
    await second.tick();
  }
  assert.equal(second.shown.length, 0);
  // Serials are numbers: 10 comes after 9.
  for (const serial of ['9', '10', '9']) {
    site.notice = {serial, severity: 'info', text: 'Notice ' + serial};
    await second.tick();
  }
  assert.deepEqual(second.shown.splice(0).map(n => n.body), ['info · Notice 9', 'info · Notice 10']);
  // Two serials that a script number would round to the same value.
  for (const [serial, text] of [['9007199254740992', 'Newer.'], ['9007199254740993', 'Newest.'], ['9007199254740992', 'older']]) {
    site.notice = {serial, severity: 'critical', text};
    await second.tick();
  }
  assert.deepEqual(second.shown.map(n => n.body), ['critical · Newer.', 'critical · Newest.']);

  // The second click turns it off, in every tab.
  await second.click();
  site.notice = {serial: '9007199254740994', severity: 'info', text: 'After the stop.'};
  await second.tick();
  await tab.tick();
  assert.deepEqual([second.shown.length, tab.shown.length], [2, 1]);
  assert.match(second.state.textContent, /are off/);

  // An app or browser that cannot answer says so, and the notice is not counted as shown.
  for (const site of [{down: true}, {refused: true}]) {
    tab = await open(new Map(), site);
    await tab.click();
    assert.match(tab.state.textContent, /could not be read/);
  }
  tab = await open(new Map(), {});
  await tab.click();
  assert.match(tab.state.textContent, /No current notice/);
  tab = await open(new Map(), {answer: 'denied', notice: site.notice});
  await tab.click();
  assert.match(tab.state.textContent, /blocks notifications/);
  assert.equal(tab.reads, 0);
  tab = await open(new Map(), {missing: true});
  await tab.click();
  assert.match(tab.state.textContent, /cannot show notifications/);
  const kept = new Map(), refusing = {broken: true, notice: site.notice};
  tab = await open(kept, refusing);
  await tab.click();
  assert.match(tab.state.textContent, /cannot show notifications/);
  refusing.broken = false;
  await tab.tick();
  assert.equal(tab.shown.length, 1, 'a notice the browser refused to show was lost');
  // The permission can be withdrawn in the browser settings.
  const withdrawn = await open(kept, {notice: {serial: '9007199254740999', severity: 'info', text: 'x'}}, 'denied');
  await withdrawn.tick();
  assert.deepEqual([withdrawn.shown.length, withdrawn.reads], [0, 0]);
  assert.match(withdrawn.button.textContent, /^Notify/);
  console.log('Notice notifications passed');
})().catch(e => { console.error(e); process.exitCode = 1; });
