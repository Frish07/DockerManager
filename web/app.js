'use strict';

const $ = (id) => document.getElementById(id);
const upload = $('deploy');
const drop = $('drop');
const output = $('output');
const consoleForm = $('console');
const titles = {
  building: 'Сборка', failed: 'Ошибка сборки', running: 'Работает',
  exited: 'Остановлен', created: 'Создан', restarting: 'Перезапуск',
  paused: 'Приостановлен', dead: 'Недоступен', removing: 'Удаляется',
};

let files = [];
let picking = 0;
let apps = [];
let selectedID = null;
let view = 'logs';
let stream = null;
let logKey = '';
let logEnded = false;
let listSignature = '';
let fetching = false;
let dockerReady = false;
let submitting = false;
const busy = new Set();

async function api(url, options = {}) {
  const response = await fetch('/api/apps' + url, {
    ...options,
    headers: {'X-DockerManager': '1', ...options.headers},
  });
  if (!response.ok) {
    const type = response.headers.get('Content-Type') || '';
    const error = type.includes('application/json') ? (await response.json()).error : await response.text();
    throw new Error(error || `HTTP ${response.status}`);
  }
  return response;
}

function notify(id, message) {
  $(id).textContent = message;
  $(id).hidden = !message;
}

function selectFiles(items) {
  const size = items.reduce((total, {file}) => total + file.size, 0);
  if (items.length > 4000 || size >= 64 * 1024 * 1024) {
    throw new Error('В проекте должно быть до 4000 файлов общим размером меньше 64 МБ.');
  }
  files = items;
  $('selection').hidden = !files.length;
  $('selection-text').textContent = files.length === 1
    ? files[0].path
    : `Выбрано файлов: ${files.length} · ${(size / 1024 / 1024).toFixed(2)} МБ`;
  notify('form-error', '');
}

for (const [button, input] of [['pick-files', 'files'], ['pick-folder', 'folder']]) {
  $(button).addEventListener('click', () => $(input).click());
  $(input).addEventListener('change', () => {
    picking++;
    try {
      selectFiles(Array.from($(input).files, file => ({file, path: file.webkitRelativePath || file.name})));
    } catch (error) {
      notify('form-error', error.message);
    }
    $(input).value = '';
  });
}
$('clear-files').addEventListener('click', () => {
  picking++;
  selectFiles([]);
});

function fileFromEntry(entry) {
  return new Promise((resolve, reject) => entry.file(resolve, reject));
}

async function collectEntry(entry, items) {
  if (entry.isFile) {
    if (items.length === 4000) throw new Error('В проекте должно быть до 4000 файлов.');
    items.push({file: await fileFromEntry(entry), path: entry.fullPath.slice(1)});
  } else if (entry.isDirectory) {
    if (['.git', 'node_modules', '.venv', '__pycache__', '__MACOSX'].includes(entry.name)) return;
    const reader = entry.createReader();
    for (;;) {
      const entries = await new Promise((resolve, reject) => reader.readEntries(resolve, reject));
      if (!entries.length) return;
      for (const child of entries) await collectEntry(child, items);
    }
  }
}

for (const event of ['dragenter', 'dragover']) {
  drop.addEventListener(event, (e) => {
    e.preventDefault();
    drop.classList.add('active');
  });
}
drop.addEventListener('dragleave', (e) => {
  if (!drop.contains(e.relatedTarget)) drop.classList.remove('active');
});
drop.addEventListener('drop', async (e) => {
  e.preventDefault();
  drop.classList.remove('active');
  const current = ++picking;
  const entries = Array.from(e.dataTransfer.items, item => item.webkitGetAsEntry?.()).filter(Boolean);
  const items = Array.from(e.dataTransfer.files, file => ({file, path: file.name}));
  try {
    if (entries.length) {
      items.length = 0;
      for (const entry of entries) await collectEntry(entry, items);
    }
    if (current === picking) {
      if (!items.length) throw new Error('В загруженной папке нет файлов проекта.');
      selectFiles(items);
    }
  } catch (error) {
    if (current === picking) notify('form-error', error.message);
  }
});

function updateLaunch() {
  $('launch').disabled = submitting || !dockerReady;
  $('launch').firstChild.textContent = submitting ? 'Загружаем файлы… ' : 'Собрать и запустить ';
}

upload.addEventListener('submit', async (e) => {
  e.preventDefault();
  if (!files.length) {
    notify('form-error', 'Выберите файлы проекта.');
    return;
  }
  notify('form-error', '');
  const data = new FormData(upload);
  for (const {file, path} of files) {
    data.append('files', file);
    data.append('paths', path);
  }
  submitting = true;
  updateLaunch();
  try {
    const response = await api('', {method: 'POST', body: data});
    const {id} = await response.json();
    selectApp(id);
    upload.reset();
    selectFiles([]);
    await refresh();
  } catch (error) {
    notify('form-error', error.message);
  } finally {
    submitting = false;
    updateLaunch();
  }
});

function element(tag, className, text) {
  const node = document.createElement(tag);
  node.className = className;
  if (text) node.textContent = text;
  return node;
}

function selectApp(id) {
  selectedID = id;
  setView('logs');
  renderList();
}

function renderList() {
  const signature = JSON.stringify([apps.map(({id, name, state, ports}) =>
    [id, name, state, ports]), selectedID, dockerReady, [...busy]]);
  if (signature === listSignature) return;
  listSignature = signature;
  $('count').textContent = apps.length;
  if (!apps.length) {
    $('apps').replaceChildren(element('p', 'empty', dockerReady ? 'Здесь появятся запущенные проекты.' : 'Список приложений недоступен.'));
    return;
  }
  const rows = apps.map(app => {
    const row = element('div', 'app' + (app.id === selectedID ? ' selected' : ''));
    const selection = element('button', 'app-select');
    selection.type = 'button';
    selection.setAttribute('aria-pressed', app.id === selectedID);
    const info = element('span', 'app-info');
    const badge = element('span', 'badge ' + app.state, titles[app.state] || app.state);
    badge.title = app.status || badge.textContent;
    info.append(badge);
    if (app.ports) info.append(element('span', '', app.ports));
    selection.append(element('strong', '', app.name), info);
    selection.addEventListener('click', () => selectApp(app.id));
    const actions = element('div', 'app-actions');
    const addAction = (action, text) => {
      const button = element('button', 'app-action' + (action === 'delete' ? ' danger' : ''), text);
      button.type = 'button';
      button.disabled = busy.has(app.id) || (!dockerReady && app.state !== 'failed');
      button.setAttribute('aria-label', text + ' «' + app.name + '»');
      button.addEventListener('click', () => runAction(app, action));
      actions.append(button);
    };
    if (app.state === 'running') {
      addAction('stop', 'Остановить');
      addAction('restart', 'Перезапустить');
    } else if (['exited', 'created'].includes(app.state)) {
      addAction('start', 'Запустить');
    } else if (app.state === 'restarting') {
      addAction('stop', 'Остановить');
    }
    if (app.state !== 'building') addAction('delete', 'Удалить');
    row.append(selection, actions);
    return row;
  });
  $('apps').replaceChildren(...rows);
}

async function runAction(app, action) {
  if (action === 'delete' && !window.confirm(`Удалить «${app.name}»?`)) return;
  busy.add(app.id);
  renderList();
  notify('notice', '');
  try {
    const response = await api('/' + app.id + (action === 'delete' ? '' : '/' + action),
      {method: action === 'delete' ? 'DELETE' : 'POST'});
    if (response.status === 200) notify('notice', (await response.json()).warning);
    if (app.id === selectedID && action !== 'delete' && view === 'logs') logEnded = true;
  } catch (error) {
    notify('notice', error.message);
  } finally {
    busy.delete(app.id);
    await refresh();
    renderList();
  }
}

async function refresh() {
  if (fetching) return;
  fetching = true;
  try {
    const data = await (await api('')).json();
    const previous = apps;
    apps = data.apps;
    dockerReady = !data.dockerError;
    updateConnection(data.dockerError);
    if (selectedID && dockerReady && !apps.some(app => app.id === selectedID) &&
        previous.some(app => app.id === selectedID)) {
      selectedID = null;
    }
  } catch (error) {
    dockerReady = false;
    updateConnection(error.message);
  } finally {
    fetching = false;
    updateLaunch();
    renderList();
    renderTerminal();
  }
}

function updateConnection(error) {
  const conn = $('connection');
  conn.className = 'connection ' + (error ? 'offline' : 'online');
  conn.replaceChildren(document.createElement('i'), error ? 'Docker недоступен' : 'Docker подключён');
  conn.title = error || '';
  if (error && !apps.length) notify('notice', error);
  if (!error && $('notice').textContent.startsWith('Docker недоступен.')) notify('notice', '');
}

function setView(next) {
  if (stream) stream.abort();
  stream = null;
  logKey = '';
  logEnded = false;
  view = next;
  output.textContent = view === 'console' ? 'Введите команду для запуска внутри контейнера.\n' : '';
  renderTerminal();
}

function renderTerminal() {
  const app = apps.find(item => item.id === selectedID);
  $('target').textContent = app?.name || '';
  $('console-tab').disabled = app?.state !== 'running';
  if (view === 'console' && app?.state !== 'running') {
    setView('logs');
    return;
  }
  $('logs-tab').setAttribute('aria-pressed', view === 'logs');
  $('console-tab').setAttribute('aria-pressed', view === 'console');
  consoleForm.hidden = view !== 'console';
  if (view === 'console') return;
  if (!app || app.state === 'building' || app.state === 'failed') {
    if (stream) stream.abort();
    stream = null;
    logKey = '';
    if (app) {
      const text = app.build || 'Ожидаем вывод сборки…';
      if (output.textContent !== text) {
        const atEnd = output.scrollHeight - output.scrollTop - output.clientHeight < 28;
        output.textContent = text;
        if (atEnd) output.scrollTop = output.scrollHeight;
      }
    } else {
      output.textContent = selectedID ? 'Ожидаем сборку…' : 'Выберите приложение, чтобы увидеть его вывод.';
    }
    return;
  }

  const key = app.id + '/' + app.state;
  if (!dockerReady || (key === logKey && !(logEnded && app.state === 'running'))) return;
  logKey = key;
  logEnded = false;
  output.textContent = '';
  readStream('/' + app.id + '/logs', {}, 'Ждём вывод приложения…').then(() => {
    if (logKey === key && !stream) logEnded = true;
  });
}

function appendOutput(text) {
  const atEnd = output.scrollHeight - output.scrollTop - output.clientHeight < 28;
  output.textContent = (output.textContent + text).slice(-120000);
  if (atEnd) output.scrollTop = output.scrollHeight;
}

async function readStream(url, options, empty) {
  if (stream) stream.abort();
  const controller = new AbortController();
  stream = controller;
  try {
    const response = await api(url, {...options, signal: controller.signal});
    const reader = response.body.pipeThrough(new TextDecoderStream()).getReader();
    let received = false;
    if (empty && !output.textContent) appendOutput(empty);
    for (;;) {
      const {done, value} = await reader.read();
      if (done || controller.signal.aborted) break;
      if (!received && empty) output.textContent = '';
      received = true;
      appendOutput(value);
    }
  } catch (error) {
    if (!controller.signal.aborted) appendOutput('\n' + error.message + '\n');
  } finally {
    if (stream === controller) stream = null;
  }
}

$('logs-tab').addEventListener('click', () => setView('logs'));
$('console-tab').addEventListener('click', () => {
  setView('console');
  $('command').focus();
});
consoleForm.addEventListener('submit', async (e) => {
  e.preventDefault();
  if (!selectedID || $('execute').disabled) return;
  const command = $('command').value.trim();
  if (!command) return;
  $('execute').disabled = true;
  $('command').value = '';
  appendOutput('\n$ ' + command + '\n');
  try {
    await readStream('/' + selectedID + '/exec', {
      method: 'POST',
      headers: {'Content-Type': 'application/json'},
      body: JSON.stringify({command}),
    });
  } finally {
    $('execute').disabled = false;
  }
});
$('refresh').addEventListener('click', refresh);
refresh();
setInterval(refresh, 2000);
