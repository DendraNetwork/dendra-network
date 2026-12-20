'use strict';
// The Stake page's buttons, run against the embedded script with a simulated browser document: nothing is sent without the session,
// an amount that is not above 0 or is above the cap the page carries stops in the page, the plan comes first, and the
// transaction goes only after the amount is typed back.
const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const vm = require('node:vm');

function page({caps = {add: '99980000', withdraw: '500000000'}, answer, unlocked = true, auto = false} = {}) {
  const handlers = {};
  const posts = [];
  const prompts = [];
  const storage = new Map(unlocked ? [['dendra-tab', 'tab-key']] : []);
  const cid = 'a'.repeat(64);
  const stake = kind => ({dataset: {stake: kind, cap: caps[kind] || '', capText: caps[kind] ? 'cap ' + kind : ''},
    addEventListener(_, fn) { handlers[kind] = fn; }});
  const stakeButtons = [stake('add'), stake('withdraw')];
  const control = verb => ({dataset: {verb}, textContent: verb, addEventListener() {}});
  const controls = [control('start'), control('stop'), control('restart'), control('gpu-off')];
  const elements = {
    main: {dataset: {slot: '1', name: 'card-b', cid}},
    '#unlock': {addEventListener(_, fn) { handlers.unlock = fn; }},
    '#token': {value: ''}, '#message': {textContent: ''}, '#stake-amount': {value: '', disabled: true}
  };
  if (auto) Object.assign(elements, {
    '#auto-stake': {addEventListener(_, fn) { handlers.saveAuto = fn; }},
    '#auto-stake-mode': {value: 'minimum', addEventListener(_, fn) { handlers.autoMode = fn; }},
    '#auto-stake-target': {value: ''},
    '#save-auto-stake': {},
    '#auto-stake-message': {textContent: ''}
  });
  const ctx = {
    document: {querySelector: key => elements[key], querySelectorAll: key => key === '[data-stake]' ? stakeButtons : key === '[data-verb]' ? controls : []},
    sessionStorage: {getItem: k => storage.get(k), setItem: (k, v) => storage.set(k, v), removeItem: k => storage.delete(k)},
    window: {confirm: auto ? () => ctx.confirm() : () => { throw new Error('confirm is not the stake gesture'); },
      prompt: text => { prompts.push(text); return ctx.typed(text); }},
    location: {reload() {}},
    typed: () => null,
    confirm: () => false,
    async fetch(url, options) {
      const data = JSON.parse(options.body);
      posts.push({url, data, options});
      const reply = answer ? await answer(data) : {ok: true, text: data.verb.endsWith('-plan') ? 'withdraw 1 DNDR' : 'Recorded at height 91.'};
      return {ok: reply.ok, status: reply.ok ? 200 : 409, text: async () => reply.text};
    }
  };
  vm.runInNewContext(fs.readFileSync(path.join(__dirname, '../ui/app.js'), 'utf8'), ctx);
  return {ctx, handlers, posts, prompts, elements, stakeButtons, controls, cid};
}

(async () => {
  {
    const locked = page({auto: true, unlocked: false});
    assert.equal(locked.elements['#save-auto-stake'].disabled, true);
    const p = page({auto: true});
    const e = p.elements;
    assert.equal(e['#auto-stake-target'].disabled, true);
    e['#auto-stake-mode'].value = 'target';
    p.handlers.autoMode();
    assert.equal(e['#auto-stake-target'].disabled, false);
    e['#auto-stake-target'].value = '23.123456';
    const event = {preventDefault() {}};
    await p.handlers.saveAuto(event);
    assert.equal(p.posts.length, 0);
    p.ctx.confirm = () => true;
    await p.handlers.saveAuto(event);
    assert.deepEqual(p.posts[0].data, {verb: 'stake-auto-target', slot: 1, cid: p.cid, name: 'card-b', amount: '23123456', confirm: true});
    e['#auto-stake-mode'].value = 'off';
    await p.handlers.saveAuto(event);
    assert.equal(p.posts[1].data.verb, 'stake-auto-off');
    assert.equal(p.posts[1].data.amount, '');
    assert.notEqual(e['#auto-stake-message'].textContent, '');
  }
  // A target the page cannot read as DNDR sends nothing, even once the gesture is confirmed.
  {
    const p = page({auto: true});
    const e = p.elements;
    p.ctx.confirm = () => true;
    e['#auto-stake-mode'].value = 'target';
    p.handlers.autoMode();
    for (const bad of ['', '0', '0.000000', 'abc', '1.1234567', '1,5', '-3', '1e3', '1000000000000000']) {
      e['#auto-stake-target'].value = bad;
      e['#auto-stake-message'].textContent = '';
      await p.handlers.saveAuto({preventDefault() {}});
      assert.equal(p.posts.length, 0, 'sent for ' + JSON.stringify(bad));
      assert.notEqual(e['#auto-stake-message'].textContent, '', 'silent for ' + JSON.stringify(bad));
    }
  }
  // Buttons are off without a session or without a cap, on with both.
  {
    const p = page({caps: {add: '', withdraw: '5'}});
    assert.equal(p.stakeButtons[0].disabled, true);
    assert.equal(p.stakeButtons[1].disabled, false);
    assert.equal(p.elements['#stake-amount'].disabled, false);
    const locked = page({unlocked: false});
    assert.ok(locked.stakeButtons.every(b => b.disabled));
    assert.equal(locked.elements['#stake-amount'].disabled, true);
  }

  // Amounts that stop in the page: no request leaves.
  for (const [typed, why] of [['', 'empty'], ['0', 'zero'], ['0.000000', 'zero decimals'], ['-1', 'negative'], ['1e3', 'exponent'],
    ['0.0000001', 'seven decimals'], ['abc', 'text'], ['1,5', 'comma'], ['1234567890123', 'thirteen digits'], ['100', 'above the add cap']]) {
    const p = page();
    p.elements['#stake-amount'].value = typed;
    await p.handlers.add();
    assert.equal(p.posts.length, 0, why);
    assert.notEqual(p.elements['#message'].textContent, '', why);
  }

  // The plan comes first; a cancelled or wrong confirmation sends nothing.
  for (const typed of [null, '', '99', '12.4', 'yes']) {
    const p = page();
    p.elements['#stake-amount'].value = '12.5';
    p.ctx.typed = () => typed;
    await p.handlers.add();
    assert.equal(p.posts.length, 1, 'only the plan leaves: ' + typed);
    assert.deepEqual(p.posts[0].data, {verb: 'stake-add-plan', slot: 1, cid: p.cid, name: 'card-b', amount: '12500000', confirm: true});
    assert.equal(p.elements['#message'].textContent, 'Nothing was sent.');
    assert.match(p.prompts[0], /withdraw 1 DNDR/);
    assert.match(p.prompts[0], /cannot be undone/);
  }

  // Typed back, the transaction goes for the same amount, with the session.
  {
    const p = page();
    p.elements['#stake-amount'].value = ' 12.5 ';
    p.ctx.typed = () => '12.50';
    await p.handlers.add();
    assert.equal(p.posts.length, 2);
    assert.deepEqual(p.posts[1].data, {verb: 'stake-add', slot: 1, cid: p.cid, name: 'card-b', amount: '12500000', confirm: true});
    assert.equal(p.posts[1].options.headers['X-Dendra-Tab'], 'tab-key');
    assert.match(p.elements['#message'].textContent, /Recorded at height 91\./);
    assert.equal(p.elements['#stake-amount'].value, '');
  }
  {
    const p = page();
    p.elements['#stake-amount'].value = '0.000001';
    p.ctx.typed = () => '0.000001';
    await p.handlers.withdraw();
    assert.equal(p.posts[1].data.verb, 'stake-withdraw');
    assert.equal(p.posts[1].data.amount, '1');
  }
  // The cap is inclusive: exactly the cap goes, one udndr above does not.
  {
    const p = page();
    p.elements['#stake-amount'].value = '99.98';
    p.ctx.typed = () => '99.98';
    await p.handlers.add();
    assert.equal(p.posts.length, 2);
    const q = page();
    q.elements['#stake-amount'].value = '99.980001';
    await q.handlers.add();
    assert.equal(q.posts.length, 0);
  }
  // A refusal of the plan stops there and shows the reason.
  {
    const p = page({answer: () => ({ok: false, text: 'More than the key can add.'})});
    p.elements['#stake-amount'].value = '1';
    p.ctx.typed = () => '1';
    await p.handlers.add();
    assert.equal(p.posts.length, 1);
    assert.equal(p.prompts.length, 0);
    assert.equal(p.elements['#message'].textContent, 'More than the key can add.');
  }
  // While a stake change is in the page's hands (the plan, the confirmation, the send), nothing else can act on the
  // miner: Stop, Restart and the rest are off, and a Stop would cancel the send. They are back with the answer.
  {
    let release;
    const gate = new Promise(resolve => { release = resolve; });
    const seen = [];
    const p = page({answer: async data => {
      if (data.verb === 'stake-add') await gate;
      seen.push(p.controls.map(c => c.disabled));
      return {ok: true, text: data.verb.endsWith('-plan') ? 'add 1 DNDR' : 'Recorded at height 91.'};
    }});
    assert.ok(p.controls.every(c => c.disabled === false), 'controls are on before a stake change');
    p.elements['#stake-amount'].value = '1';
    p.ctx.typed = () => {
      assert.ok(p.controls.every(c => c.disabled), 'controls are off at the confirmation');
      return '1';
    };
    const run = p.handlers.add();
    await new Promise(resolve => setImmediate(resolve));
    assert.equal(p.posts.length, 2, 'the send is in flight');
    assert.ok(p.controls.every(c => c.disabled), 'controls are off during the send');
    assert.ok(p.stakeButtons.every(b => b.disabled));
    release();
    await run;
    assert.ok(seen[0].every(Boolean), 'controls are off while the plan is answered');
    assert.ok(p.controls.every(c => c.disabled === false), 'controls are back with the answer');
  }
  // A refused plan gives the controls back too.
  {
    const p = page({answer: () => ({ok: false, text: 'No.'})});
    p.elements['#stake-amount'].value = '1';
    await p.handlers.add();
    assert.ok(p.controls.every(c => c.disabled === false));
  }
  console.log('Stake controls passed');
})().catch(err => { console.error(err); process.exitCode = 1; });
