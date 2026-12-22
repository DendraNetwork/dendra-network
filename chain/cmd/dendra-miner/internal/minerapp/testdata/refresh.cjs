'use strict';
const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const vm = require('node:vm');

async function check() {
  let tick, finish, reads = 0, swaps = 0;
  const editor = {value: 'unfinished'};
  const root = {dataset: {slot: '0', cid: '', name: '', view: 'rig'}};
  const power = {children: [], replaceChildren(...nodes) { this.children = nodes; }};
  const current = {contains: () => false, replaceChildren() {swaps++;}, querySelector: () => null};
  const nodes = {main: root, '#refresh': {}, '#now': {}, '#rig-stamp': {}, '#rig-auto': {checked: true},
    '#power': {querySelector: () => power}, '#readings': current, '#rig-notice': {}, '[data-watts]': {dataset:{watts:'0'}}};
  const doc = {activeElement: editor, querySelector: k => nodes[k], querySelectorAll: () => [],
    createElement: () => ({}), addEventListener() {}};
  const ctx = {document: doc, location:{href:'https://localhost/'}, URL, AbortController,
    setInterval(f){tick=f;}, setTimeout, clearTimeout, fetch(){reads++;return new Promise(resolve=>{finish=resolve;});},
    DOMParser: class { parseFromString(){return {...doc,querySelector:k=>k==='#readings'?{childNodes:[]}:nodes[k]};} }};
  vm.runInNewContext(fs.readFileSync(path.join(__dirname,'../ui/app.js'),'utf8'),ctx);
  const first=tick();
  await tick();
  assert.equal(reads,1);
  finish({ok:true,text:async()=>''});
  await first;
  assert.equal(swaps,1);
  assert.equal(editor.value,'unfinished');
  assert.equal(power.children.length,2);
  assert.match(power.children[0].title,/0 W/);
  doc.hidden=true;
  await tick();
  assert.equal(reads,1);
  console.log('Refresh passed');
}
check().catch(e=>{console.error(e);process.exitCode=1;});
