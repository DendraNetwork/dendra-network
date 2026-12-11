'use strict';
const main = document.querySelector('main');
const form = document.querySelector('#unlock');
if (form) {
  const message = document.querySelector('#message');
  const alertForm = document.querySelector('#alert-settings');
  const alertURL = document.querySelector('#alert-url');
  const saveAlert = document.querySelector('#save-alert');
  const amountInput = document.querySelector('#stake-amount');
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
    if (!window.confirm(action + ' for slot ' + main.dataset.slot + '?')) return;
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
