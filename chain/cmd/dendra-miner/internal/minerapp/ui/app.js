'use strict';
const main = document.querySelector('main');
const form = document.querySelector('#unlock');
if (form) {
  const message = document.querySelector('#message');
  const alertForm = document.querySelector('#alert-settings');
  const alertURL = document.querySelector('#alert-url');
  const saveAlert = document.querySelector('#save-alert');
  const buttons = [...document.querySelectorAll('[data-verb]')];
  const isStop = button => ['stop', 'gpu-off'].includes(button.dataset.verb);
  let busy = 0;
  let stopping = false;
  const refresh = () => {
    const unlocked = Boolean(sessionStorage.getItem('dendra-tab'));
    for (const button of buttons) {
      button.disabled = !unlocked || !main.dataset.cid || stopping || (busy > 0 && !isStop(button));
    }
    form.hidden = unlocked;
    alertURL.disabled = saveAlert.disabled = busy > 0 || !unlocked;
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
  alertForm.addEventListener('submit', async event => {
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
