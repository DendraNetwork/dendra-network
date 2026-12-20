'use strict';
const main = document.querySelector('main');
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
  const buttons = [...document.querySelectorAll('[data-verb]')];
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
    try {sessionStorage.setItem('dendra-tab', await post('/session', {token})); refresh();}
    catch (error) {message.textContent = error.message;}
  });
  for (const button of buttons) button.addEventListener('click', async () => {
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
  });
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
if(!area)return;
const $=id=>document.querySelector('#'+id);
let previous=null,last=null,working=false,alerts=false,failures=0;
function fields(doc){
 const m=new Map();
 doc.querySelectorAll('.grid section dl>div').forEach(row=>{
   const name=row.querySelector('dt')?.textContent.trim();
   const v=row.querySelector('dd')?.textContent.trim();
   if(name&&v&&v!=='?'&&!m.has(name))m.set(name,v);
 });
 return m;
}
function notify(text){
 $('rig-notice').textContent=text;
 if(alerts&&Notification.permission==='granted')try{new Notification('Dendra miner',{body:text,tag:'dendra-health'})}catch{}
}
function show(doc){
 const m=fields(doc),get=k=>m.get(k),num=k=>get(k)&&Number.isFinite(+get(k))?+get(k):null;
 const now=Date.now(),state=get('Container');
 const status=state==='running'?'online':['stopped','exited','dead','paused'].includes(state)?'offline':'unknown';
 if(last?.status==='online'&&status==='offline')notify('The container stopped. Check the miner status.');
 const delta=k=>previous&&num(k)!=null&&previous[k]!=null?num(k)-previous[k]:null;
 const ticks=delta('CPU ticks'),idle=delta('Idle ticks'),energy=delta('CPU package energy (uJ)');
 const total=num('Host RAM (MiB)'),free=num('Available host RAM (MiB)');
 const sensors={cpuC:num('CPU temperature (C)'),gpuC:num('GPU temperature (C)'),gpuW:num('GPU power (W)'),gpuUse:num('GPU utilization (%)'),
   cpuW:energy>=0&&energy!=null&&now>previous.time?Math.round(energy/(now-previous.time)/100)/10:null,
   cpuUse:ticks>0&&idle!=null&&idle>=0&&idle<=ticks?Math.round((1-idle/ticks)*100):null,
   ramTotal:total,ramUsed:total>=free&&total!=null&&free!=null?total-free:null,vramUsed:num('VRAM used (MiB)'),vramTotal:num('VRAM total (MiB)')};
 previous={time:now};for(const k of ['CPU ticks','Idle ticks','CPU package energy (uJ)'])previous[k]=num(k);
 const id=get('Miner ID')||get('Identity name');
 last={id,status,gpu:get('GPU and memory (MiB)')?.split(',')[0]||'Not reported',kit:get('Installed kit')||'Unknown',
   end:new Date(now-86400000).toISOString().slice(0,10),days:[],captured:new Date(now).toISOString(),sensors,
   failed:num('Failed checks'),health:get('Result')||'Unknown'};
 const out=$('rig-values');out.replaceChildren();
 for(const [name,key,unit] of [['CPU load','cpuUse','%'],['CPU','cpuC',' °C'],['CPU package','cpuW',' W'],['GPU load','gpuUse','%'],['GPU','gpuC',' °C'],['GPU power','gpuW',' W'],['RAM used','ramUsed',' MiB'],['VRAM used','vramUsed',' MiB']]){
   const cell=document.createElement('div'),label=document.createElement('dt'),value=document.createElement('dd');
   label.textContent=name;value.textContent=sensors[key]==null?'—':sensors[key]+unit;cell.append(label,value);out.append(cell);
 }
 $('rig-export').disabled=!id||!/^[\w.-]{1,64}$/.test(id);
 $('rig-stamp').textContent=(id||'Waiting for ID')+' · '+status+' · '+new Date(now).toLocaleTimeString();
 $('rig-advice').textContent=[get('Reading'),get('Next step'),get('Kit')].filter(Boolean).join(' ');
 if(failures||status==='online')$('rig-notice').textContent='';
 failures=0;
}
async function refresh(){
 if(working||!$('rig-auto').checked)return;
 working=true;
 const controller=new AbortController(),timer=setTimeout(()=>controller.abort(),12500);
 try{
   const url=new URL(location.href);url.search='';url.searchParams.set('view','status');url.searchParams.set('slot',document.querySelector('main').dataset.slot);
   const r=await fetch(url,{cache:'no-store',credentials:'same-origin',signal:controller.signal,redirect:'error'});
   if(!r.ok)throw Error();
   const doc=new DOMParser().parseFromString(await r.text(),'text/html');
   if(!doc.querySelector('#rig-monitor')||doc.querySelector('main').dataset.slot!==document.querySelector('main').dataset.slot)throw Error();
   show(doc);
 }catch{
   failures++;$('rig-notice').textContent='Reading unavailable. Values refer to the previous check.';
   if(failures===2)notify('Two consecutive checks failed. Check this rig.');
 }finally{clearTimeout(timer);working=false}
}
$('rig-alert').onclick=async()=>{
 if(!('Notification' in window)){notify('Browser notifications unavailable.');return}
 try{alerts=!alerts&&await Notification.requestPermission()==='granted'}catch{alerts=false}
 $('rig-alert').textContent=alerts?'Mute notifications':'Enable notifications';
 if(!alerts)$('rig-notice').textContent='Browser notifications are off.';
};
$('rig-export').onclick=()=>{
 if(!last||!last.id)return;
 const a=document.createElement('a');a.download='rig-'+last.id+'.json';
 a.href=URL.createObjectURL(new Blob([JSON.stringify([last])],{type:'application/json'}));a.click();setTimeout(()=>URL.revokeObjectURL(a.href),1000);
};
show(document);setInterval(refresh,20000);
})();
