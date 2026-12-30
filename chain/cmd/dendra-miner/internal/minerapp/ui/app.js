'use strict';
const main = document.querySelector('main');
const card = document.querySelector('#card-choice');
if (card) {
  card.form.querySelector('button').hidden = true;
  card.addEventListener('change', () => card.form.requestSubmit());
}
// The server sends the original log lines to an unlocked page only.
const originals = async () => {
  const tab = sessionStorage.getItem('dendra-tab');
  if (main.dataset.view !== 'logs' || !tab) return;
  const response = await fetch(location.href, {cache: 'no-store', credentials: 'same-origin', redirect: 'error', headers: {'X-Dendra-Tab': tab}});
  if (!response.ok) throw new Error('The log could not be read. Try again shortly.');
  const fresh = new DOMParser().parseFromString(await response.text(), 'text/html').querySelector('#readings');
  if (!fresh) return;
  if (fresh.querySelector('[data-locked]')) sessionStorage.removeItem('dendra-tab');
  else document.querySelector('#readings').replaceChildren(...fresh.childNodes);
};
originals().catch(() => {});
let replaceMiner;
const form = document.querySelector('#unlock');
if (form) {
  const message = document.querySelector('#message');
  const alertForm = document.querySelector('#alert-settings');
  const alertURL = document.querySelector('#alert-url');
  const saveAlert = document.querySelector('#save-alert');
  const amountInput = document.querySelector('#stake-amount');
  const autoStake = document.querySelector('#auto-stake');
  const autoMode = document.querySelector('#auto-stake-mode');
  const autoTarget = document.querySelector('#auto-stake-target');
  const saveAutoStake = document.querySelector('#save-auto-stake');
  const autoMessage = document.querySelector('#auto-stake-message');
  let buttons = [...document.querySelectorAll('[data-verb]')];
  const stakeButtons = [...document.querySelectorAll('[data-stake]')];
  const isStop = button => ['stop', 'gpu-off'].includes(button.dataset.verb);
  let busy = 0;
  let stopping = false;
  // A stake change in the page's hands (plan, confirmation, send) is not to be cancelled or raced by another action.
  let staking = 0;
  const refresh = () => {
    const unlocked = Boolean(sessionStorage.getItem('dendra-tab'));
    for (const button of buttons) {
      button.disabled = !unlocked || !main.dataset.cid || stopping || staking > 0 || (busy > 0 && !isStop(button));
    }
    for (const button of stakeButtons) {
      button.disabled = !unlocked || !main.dataset.cid || !button.dataset.cap || busy > 0;
    }
    if (amountInput) amountInput.disabled = !unlocked || busy > 0;
    if (autoStake) {
      autoMode.disabled = saveAutoStake.disabled = !unlocked || busy > 0 || !main.dataset.cid;
      autoTarget.disabled = autoMode.disabled || autoMode.value !== 'target';
    }
    form.hidden = unlocked;
    if (alertURL) alertURL.disabled = saveAlert.disabled = busy > 0 || !unlocked;
  };
  async function post(path, body) {
    const response = await fetch(path, {method: 'POST', credentials: 'same-origin',
      headers: {'Content-Type': 'application/json', 'X-Dendra-Tab': sessionStorage.getItem('dendra-tab') || ''},
      body: JSON.stringify(body)});
    const result = await response.text();
    if (!response.ok) {
      if (response.status === 403) { sessionStorage.removeItem('dendra-tab'); refresh(); }
      throw new Error(result.trim() || 'The miner could not confirm the action.');
    }
    return result;
  }
  // DNDR as typed (at most 12 whole digits and 6 decimals) to whole udndr, or '' when it is not an amount above 0.
  const toUdndr = typed => {
    const m = /^(\d{1,12})(?:\.(\d{1,6}))?$/.exec(String(typed).trim());
    if (!m) return '';
    const n = (m[1] + (m[2] || '').padEnd(6, '0')).replace(/^0+(?=\d)/, '');
    return n === '0' ? '' : n;
  };
  form.addEventListener('submit', async event => {
    event.preventDefault();
    const input = document.querySelector('#token');
    const token = input.value; input.value = '';
    try {sessionStorage.setItem('dendra-tab', await post('/session', {token})); refresh();
      await originals();}
    catch (error) {message.textContent = error.message;}
  });
  const bindControls = () => buttons.forEach(button => button.addEventListener('click', async () => {
    if (button.disabled) return;
    const label = button.dataset.verb;
    const action = button.textContent;
    if (!window.confirm(action + ' for card g' + main.dataset.slot + '?')) return;
    const stop = isStop(button);
    if (stop) stopping = true;
    busy++;
    refresh();
    message.textContent = button.textContent + ' requested for ' + main.dataset.name + '.';
    try {
      const result = await post('/action', {verb: label, slot: Number(main.dataset.slot), cid: main.dataset.cid, name: main.dataset.name, confirm: true});
      if (result) message.textContent = result;
      else if (!stopping || stop) location.reload();
    } catch (error) {message.textContent = error.message;}
    finally {
      if (stop) stopping = false;
      busy--;
      refresh();
    }
  }));
  bindControls();
  replaceMiner = (doc, cid) => {
    if (busy) return false;
    const groups = ['#controls', '#checks'].map(key => [document.querySelector(key), doc.querySelector(key)]);
    if (groups.some(([current, next]) => !current || !next)) throw Error();
    for (const button of buttons) button.disabled = true;
    for (const [current, next] of groups) current.replaceChildren(...next.childNodes);
    main.dataset.cid = cid;
    buttons = [...document.querySelectorAll('[data-verb]')];
    bindControls();
    message.textContent = '';
    refresh();
    return true;
  };
  // Stake and withdraw move funds. The amount is checked here against the cap the page was served with, the miner
  // checks it again and answers with its plan, and nothing is sent until the amount is typed back.
  for (const button of stakeButtons) button.addEventListener('click', async () => {
    const kind = button.dataset.stake;
    const shown = amountInput.value.trim();
    const udndr = toUdndr(shown);
    if (!udndr) { message.textContent = 'Enter an amount in DNDR above 0, with at most 6 decimals.'; return; }
    const cap = button.dataset.cap || '';
    if (!/^[1-9]\d{0,19}$/.test(cap) || BigInt(udndr) > BigInt(cap)) {
      message.textContent = 'That amount is more than this action can carry (' + (button.dataset.capText || 'none') + ').';
      return;
    }
    busy++;
    staking++;
    refresh();
    const base = {slot: Number(main.dataset.slot), cid: main.dataset.cid, name: main.dataset.name, amount: udndr, confirm: true};
    try {
      message.textContent = 'Checking with the miner.';
      const plan = await post('/action', Object.assign({verb: 'stake-' + kind + '-plan'}, base));
      const typed = window.prompt(plan.trim() + '\n\nThis moves funds and cannot be undone. Type the amount in DNDR (' + shown + ') to send it.');
      if (typed === null || toUdndr(typed) !== udndr) { message.textContent = 'Nothing was sent.'; return; }
      message.textContent = 'Sending, then waiting for the chain to record it.';
      const result = await post('/action', Object.assign({verb: 'stake-' + kind}, base));
      amountInput.value = '';
      message.textContent = result.trim() + '\nReload this page to read the new figures.';
    } catch (error) {message.textContent = error.message;}
    finally {busy--; staking--; refresh();}
  });
  if (autoStake) {
    autoMode.addEventListener('change', refresh);
    autoStake.addEventListener('submit', async event => {
      event.preventDefault();
      const mode = autoMode.value;
      const amount = mode === 'target' ? toUdndr(autoTarget.value) : '';
      if (mode === 'target' && !amount) {
        autoMessage.textContent = 'Enter a target in DNDR above 0, with at most 6 decimals.';
        return;
      }
      if (!window.confirm('Save automatic staking for slot ' + main.dataset.slot + '?')) return;
      busy++;
      refresh();
      try {
        autoMessage.textContent = await post('/action', {verb: 'stake-auto-' + mode, amount,
          slot: Number(main.dataset.slot), cid: main.dataset.cid, name: main.dataset.name, confirm: true});
      } catch (error) {autoMessage.textContent = error.message;}
      finally {busy--; refresh();}
    });
  }
  if (alertForm) alertForm.addEventListener('submit', async event => {
    event.preventDefault();
    const address = alertURL.value.trim();
    if (!window.confirm(address ? 'Save this webhook for health alerts?' : 'Turn health alerts off?')) return;
    alertURL.value = '';
    busy++;
    refresh();
    const feedback = document.querySelector('#alert-message');
    try {
      const result = await post('/action', {verb: 'set-alerts', alertURL: address, confirm: true});
      document.querySelector('#alert-state').textContent = result;
      feedback.textContent = '';
    } catch (error) {feedback.textContent = error.message;}
    finally {busy--; refresh();}
  });
  refresh();
}


(function(){
'use strict';
const area=document.querySelector('#rig-monitor');
const refreshBar=document.querySelector('#refresh');
if(!refreshBar)return;
refreshBar.hidden=false;
if(area)area.hidden=false;
const samples=[];
function power(doc) {
  const raw=doc.querySelector('[data-watts]')?.dataset.watts;
  samples.push(raw && Number.isFinite(+raw) ? Number(raw) : null);
  if(samples.length>30)samples.shift();
  const figure=document.querySelector('#power');
  figure.hidden=false;
  const max=Math.max(1,...samples);
  figure.querySelector('div').replaceChildren(...samples.map(n=>{
    const bar=document.createElement(n==null?'span':'meter');
    bar.title=n==null?'Not read':n+' W';
    if(n==null)bar.setAttribute('aria-label','Not read');
    else {bar.max=max;bar.value=n;bar.textContent=bar.title;}
    return bar;
  }));
}
function copyButtons(){
  for(const button of document.querySelectorAll('.copy')){
    button.hidden=false;
    button.onclick=async()=>{
      const code=button.previousElementSibling;
      try{
        await navigator.clipboard.writeText(code.textContent);
        button.textContent='Copied';
      }catch{
        const selection=window.getSelection();
        selection.selectAllChildren(code);
        button.textContent='Copy selected text';
      }
    };
  }
}
const $=id=>document.querySelector('#'+id);
let last=null,working=false,alerts=false,failures=0;
function fields(doc){
 const m=new Map();
 doc.querySelectorAll('.grid section dl>div').forEach(row=>{
   const name=row.querySelector('dt')?.textContent.trim();
   const v=row.querySelector('dd')?.textContent.trim();
   if(name&&v&&v!=='Not read'&&!m.has(name))m.set(name,v);
 });
 return m;
}
function notify(text){
 $('rig-notice').textContent=text;
 if(alerts&&Notification.permission==='granted')try{new Notification('Dendra miner',{body:text,tag:'dendra-health'})}catch{}
}
function show(doc){
 power(doc);
 $('rig-stamp').textContent='Read at '+new Date().toISOString().slice(11,19)+' UTC';
 if(!area){failures=0;$('rig-notice').textContent='';return;}
 const m=fields(doc),get=k=>m.get(k),num=k=>get(k)&&Number.isFinite(+get(k))?+get(k):null;
 const now=Date.now(),state=get('Container');
 const paused=['Stopped by request','Memory check in progress','paused'].includes(state);
 const status=paused?'paused':state==='running'?'online':['stopped','exited','dead'].includes(state)?'offline':'unknown';
 if(['online','paused'].includes(last?.status)&&status==='offline')notify('The container is '+state+'. Mining requires a running container. Check the miner logs before restarting.');
 const mib=k=>num(k)==null?null:Math.round(num(k)*1024);
 const total=mib('Host RAM (GB)'),free=mib('Available host RAM (GB)');
 const sensors={cpuC:num('CPU temperature (C)'),gpuC:num('GPU temperature (C)'),gpuW:num('GPU power (W)'),gpuUse:num('GPU utilization (%)'),
   cpuW:null,cpuUse:num('CPU load (%)'),
   ramTotal:total,ramUsed:total>=free&&total!=null&&free!=null?total-free:null,vramUsed:mib('VRAM used (GB)'),vramTotal:mib('VRAM total (GB)')};
 const id=get('Miner ID')||get('Identity name');
 last={id,status,gpu:get('GPU')?.split(',')[0]||'Not reported',kit:get('Installed kit')||'Unknown',
   end:new Date(now-86400000).toISOString().slice(0,10),days:[],captured:new Date(now).toISOString(),sensors,
   failed:num('Failed checks'),health:get('Result')||'Unknown'};
 const out=$('rig-values');out.replaceChildren();
 for(const [name,key,unit] of [['CPU load','cpuUse','%'],['CPU','cpuC',' °C'],['GPU load','gpuUse','%'],['GPU','gpuC',' °C'],['GPU power','gpuW',' W'],['RAM used','ramUsed',' GB'],['VRAM used','vramUsed',' GB']]){
   if(sensors[key]==null)continue;
   const cell=document.createElement('div'),label=document.createElement('dt'),value=document.createElement('dd');
   label.textContent=name;value.textContent=(unit===' GB'?Number((sensors[key]/1024).toFixed(1)):sensors[key])+unit;cell.append(label,value);out.append(cell);
 }
 $('rig-export').disabled=!id||!/^[\w.-]{1,64}$/.test(id);
 $('rig-stamp').textContent+=' · '+status;
 $('rig-advice').textContent=[get('Reading'),get('Next step'),get('Kit')].filter(Boolean).join(' ');
 if(failures||status==='online'||paused)$('rig-notice').textContent='';
 failures=0;
}
async function refresh(manual=false){
 if(working||document.hidden||(!manual&&!$('rig-auto').checked))return;
 working=true;
 const controller=new AbortController(),timer=setTimeout(()=>controller.abort(),24000);
 try{
   const url=new URL(location.href);
   const r=await fetch(url,{cache:'no-store',credentials:'same-origin',signal:controller.signal,redirect:'error'});
   if(!r.ok)throw Error();
   const doc=new DOMParser().parseFromString(await r.text(),'text/html');
   const fresh=doc.querySelector('#readings'), identity=doc.querySelector('main')?.dataset;
   if(!fresh||!identity||['slot','view','name'].some(k=>identity[k]!==main.dataset[k]))throw Error();
   const current=$('readings');
   if(current.contains(document.activeElement))return;
   if(identity.cid!==main.dataset.cid){
     if(!identity.name||!/^[a-f0-9]{64}$/.test(identity.cid)||!replaceMiner)throw Error();
     if(!replaceMiner(doc,identity.cid))return;
     last=null;
     samples.length=0;
   }
   const expanded=[...document.querySelectorAll('#readings details')].map(d=>d.open);
   show(doc);
   current.replaceChildren(...fresh.childNodes);
   document.querySelectorAll('#readings details').forEach((d,k)=>{if(expanded[k])d.open=true;});
   copyButtons();
 }catch{
   failures++;$('rig-notice').textContent='Reading unavailable. Values refer to the previous check.';
   if(failures===2)notify('Two consecutive checks failed. Check this rig.');
 }finally{clearTimeout(timer);working=false}
}
if(area)$('rig-alert').onclick=async()=>{
 if(!('Notification' in window)){notify('Browser notifications unavailable.');return}
 try{alerts=!alerts&&await Notification.requestPermission()==='granted'}catch{alerts=false}
 $('rig-alert').textContent=alerts?'Mute notifications':'Enable notifications';
 if(!alerts)$('rig-notice').textContent='Browser notifications are off.';
};
if(area)$('rig-export').onclick=()=>{
 if(!last||!last.id)return;
 const a=document.createElement('a');a.download='rig-'+last.id+'.json';
 a.href=URL.createObjectURL(new Blob([JSON.stringify([last])],{type:'application/json'}));a.click();setTimeout(()=>URL.revokeObjectURL(a.href),1000);
};
$('now').onclick=()=>refresh(true);
copyButtons();
show(document);
setInterval(refresh,20000);
})();

// Project notices as browser notifications, asked for by a click. The server gives only the text of a verified notice.
(function(){
'use strict';
const button=document.querySelector('#notice-alert');
if(!button)return;
const state=document.querySelector('#notice-state');
const wanted=()=>{
 try{return 'Notification' in window&&Notification.permission==='granted'&&localStorage.getItem('dendra-notices')==='on'}catch{return false}
};
const label=()=>{button.textContent=wanted()?'Stop project notice notifications':'Notify me of project notices'};
async function check(asked=false){
 label();
 if(!wanted())return;
 let notice;
 try{
  const reply=await fetch('/notice',{cache:'no-store',credentials:'same-origin',redirect:'error'});
  if(!reply.ok)throw Error();
  notice=await reply.json();
 }catch{if(asked)state.textContent='The notice could not be read. This page tries again within 10 minutes.';return}
 if(!/^[1-9][0-9]{0,18}$/.test(notice.serial)||!notice.text){
  if(asked)state.textContent='No current notice. The next one appears while a page of this app stays open.';
  return;
 }
 const seen=localStorage.getItem('dendra-notice-seen');
 if(!wanted()||(/^[0-9]+$/.test(seen)&&BigInt(notice.serial)<=BigInt(seen)))return;
 try{new Notification('Dendra project notice',{body:notice.severity+' · '+notice.text,tag:'dendra-notice-'+notice.serial})}
 catch{state.textContent='This browser cannot show notifications from this page. Read the notice here.';return}
 localStorage.setItem('dendra-notice-seen',notice.serial);
}
button.onclick=async()=>{
 state.textContent='';
 if(!('Notification' in window)){state.textContent='This browser cannot show notifications. Read the notice on this page.';return}
 try{
  if(wanted()){localStorage.removeItem('dendra-notices');label();state.textContent='Project notice notifications are off.';return}
  if(await Notification.requestPermission()!=='granted'){
   state.textContent='The browser blocks notifications for this address. Allow them in its site settings, then click again.';
   return;
  }
  localStorage.setItem('dendra-notices','on');
 }catch{state.textContent='This browser did not save the choice. Allow site data for this address, then click again.';return}
 await check(true);
};
check();
setInterval(check,600000);
})();
