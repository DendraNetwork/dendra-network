'use strict';
const main = document.querySelector('main');
const form = document.querySelector('#unlock');
if (form) {
  const message = document.querySelector('#message');
  const buttons = [...document.querySelectorAll('[data-verb]')];
  const refresh = () => {
    const unlocked = Boolean(sessionStorage.getItem('dendra-tab'));
    for (const button of buttons) button.disabled = !unlocked || !main.dataset.cid;
    form.hidden = unlocked;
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
  const effects = {Start: 'Start computing with', Stop: 'Stop computing with', Restart: 'Stop and then restart'};
  for (const button of buttons) button.addEventListener('click', async () => {
    const label = button.dataset.verb;
    if (!window.confirm(effects[label] + ' ' + main.dataset.name + ' in slot ' + main.dataset.slot + '?')) return;
    button.disabled = true;
    message.textContent = label + ' requested for ' + main.dataset.name + '.';
    try {
      await post('/action', {verb: label.toLowerCase(), slot: Number(main.dataset.slot), cid: main.dataset.cid, name: main.dataset.name, confirm: true});
      location.reload();
    } catch (error) {message.textContent = error.message; refresh();}
  });
  refresh();
}
