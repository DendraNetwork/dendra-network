'use strict';
const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const vm = require('node:vm');

function page(cid) {
  const handlers = {};
  const actions = [];
  const prompts = [];
  const storage = new Map();
  const control = ([verb, textContent]) => ({dataset: {verb}, textContent, addEventListener(_, fn) { handlers[verb] = fn; }});
  const buttons = [['start', 'Start miner'], ['stop', 'Stop miner'], ['restart', 'Restart miner']].map(control);
  const elements = {
    main: {dataset: {slot: '1', name: 'card-b', cid}},
    '#unlock': {addEventListener(_, fn) { handlers.unlock = fn; }},
    '#token': {value: 'one-use'}, '#message': {},
    '#alert-settings': {addEventListener() {}}, '#alert-url': {}, '#save-alert': {}
  };
  const ctx = {
    document: {querySelector: key => elements[key], querySelectorAll: key => key === '[data-stake]' ? [] : buttons},
    sessionStorage: {getItem: k => storage.get(k), setItem: (k,v) => storage.set(k,v), removeItem: k => storage.delete(k)},
    window: {confirm: msg => { prompts.push(msg); return ctx.accept; }},
    location: {reload() { ctx.reloaded = true; }},
    async fetch(url, options) {
      actions.push({url, data: JSON.parse(options.body), options});
      return {ok: true, text: async () => url === '/session' ? 'tab-key' : ''};
    }
  };
  vm.runInNewContext(fs.readFileSync(path.join(__dirname, '../ui/app.js'), 'utf8'), ctx);
  return {ctx, buttons, elements, handlers, actions, prompts};
}
(async () => {
  for (const cid of ['', 'a'.repeat(64)]) {
    const {ctx, buttons, elements, handlers, actions, prompts} = page(cid);
    assert.ok(buttons.every(b => b.disabled));
    await handlers.unlock({preventDefault() {}});
    assert.equal(elements['#token'].value, '');
    assert.ok(buttons.every(b => b.disabled === !cid));
    if (!cid) continue;
    await handlers.restart();
    assert.equal(actions.length, 1);
    assert.match(prompts[0], /Restart miner for card g1\?/);
    ctx.accept = true;
    await handlers.restart();
    assert.deepEqual(actions[1].data, {verb:'restart',slot:1,cid,name:'card-b',confirm:true});
    assert.equal(actions[1].options.headers['X-Dendra-Tab'], 'tab-key');
    assert.equal(ctx.reloaded, true);
  }
  console.log('Browser controls passed');
})().catch(err => { console.error(err); process.exitCode = 1; });
