import test from 'node:test';
import assert from 'node:assert/strict';
import {readFile} from 'node:fs/promises';

class Node {
  constructor() {
    this.children = []; this.textContent = ''; this.value = ''; this.dataset = {};
    this.disabled = false; this.hidden = false;
  }
  append(...nodes) { for (const node of nodes) this.insertBefore(node, null); }
  insertBefore(node, before) {
    node.remove(); this.children.splice(before ? this.children.indexOf(before) : this.children.length, 0, node);
    node.parentNode = this;
  }
  remove() {
    if (this.parentNode) {
      const siblings = this.parentNode.children; siblings.splice(siblings.indexOf(this), 1); this.parentNode = null;
    }
  }
  setAttribute() {}
  focus() {}
  querySelectorAll() { return []; }
  replaceChildren(...nodes) { this.children = nodes; }
  set innerHTML(_) { throw Error('Unsafe HTML insertion'); }
}
const deferred = () => {
  let resolve, reject;
  const promise = new Promise((yes, no) => { resolve = yes; reject = no; });
  return {promise, resolve, reject};
};
const response = (status, body) => ({ok: status >= 200 && status < 300, status,
  text: async () => body === undefined ? '' : JSON.stringify(body)});
// Drain bounded promise chains, without sleeps, timers or wall-clock polling.
async function settle() { for (let i = 0; i < 40; i++) await Promise.resolve(); }
let instance = 0;
async function browser(run, {auth = response(200, {csrfToken:'csrf'}), initial = response(200, {theme:'dark'})} = {}) {
  const html = await readFile(new URL('../templates/shell.html', import.meta.url), 'utf8');
  const nodes = Object.fromEntries([...html.matchAll(/id="([^"]+)"/g)].map(([,id]) => [id, new Node()]));
  const root = new Node(), requests = [], writes = [];
  const globals = {document: {getElementById: id => nodes[id], querySelector: () => ({content:'/bridge/ahp/'}),
    createElement: () => new Node(), documentElement: root},
    location: {origin:'http://localhost'}, matchMedia: () => ({matches:false, addEventListener() {}}),
    setInterval: () => 0, setTimeout: () => 0,
    EventSource: class { addEventListener() {} close() {} },
    fetch: async (url, init) => {
      const path = new URL(url).pathname.replace('/bridge/ahp/api/v1/', '');
      requests.push({url, path, ...init});
      if (path === 'auth') return auth;
      if (path === 'settings' && init.method === 'GET') return initial;
      if (path === 'settings' && init.method === 'PUT') {
        const write = deferred(); writes.push(write); return write.promise;
      }
      if (path === 'hosts') return response(200, []);
      if (path === 'logout' || path === 'login') return response(200, {});
      throw Error(`Unexpected ${init.method} ${path}`);
    }};
  const previous = new Map(Object.keys({...globals, localStorage:0, sessionStorage:0})
    .map(name => [name, Object.getOwnPropertyDescriptor(globalThis, name)]));
  try {
    for (const [name, value] of Object.entries(globals)) Object.defineProperty(globalThis, name, {configurable:true, writable:true, value});
    for (const name of ['localStorage', 'sessionStorage']) Object.defineProperty(globalThis, name,
      {configurable:true, get() { throw Error('Browser storage is forbidden'); }});
    await import(`../static/js/app.js?theme=${++instance}`);
    await settle();
    await run({nodes, root, requests, writes, change: value => { nodes.theme.value = value; return nodes.theme.onchange(); }});
  } finally {
    for (const [name, descriptor] of previous) {
      if (descriptor) Object.defineProperty(globalThis, name, descriptor); else delete globalThis[name];
    }
  }
}

test('authenticated GET applies all themes to DOM/select; never reads browser storage', async () => {
  for (const theme of ['system', 'light', 'dark']) await browser(async ({nodes, root, requests}) => {
    assert.equal(nodes.theme.value, theme);
    assert.equal(root.dataset.theme, theme === 'system' ? undefined : theme);
    assert.deepEqual(requests.map(r => r.path), ['auth', 'settings', 'hosts']);
    assert.equal(requests[1].credentials, 'same-origin');
    assert.equal(requests[1].cache, 'no-store');
    assert.equal(nodes['status-panel'].open, undefined);
  }, {initial:response(200, {theme})});
  await browser(async ({nodes, requests}) => {
    assert.deepEqual(requests.map(r => r.path), ['auth']);
    assert.equal(nodes.theme.disabled, true);
  }, {auth:response(401, {error:{message:'Sign in'}})});
});

test('PUT is CSRF/base-path safe, serialized and applied only after matching confirmation', async () => {
  await browser(async ({nodes, root, requests, writes, change}) => {
    const saving = change('light');
    assert.equal(nodes.theme.disabled, true);
    assert.equal(root.dataset.theme, 'dark');
    await change('system'); // Even a synthetic event cannot start a second save.
    assert.equal(writes.length, 1);
    const request = requests.at(-1);
    assert.equal(request.url, 'http://localhost/bridge/ahp/api/v1/settings');
    assert.equal(request.method, 'PUT');
    assert.equal(request.headers['X-CSRF-Token'], 'csrf');
    assert.deepEqual(JSON.parse(request.body), {theme:'light'});
    writes[0].resolve(response(200, {theme:'light'})); await saving;
    assert.equal(root.dataset.theme, 'light'); assert.equal(nodes.theme.value, 'light');
    assert.equal(nodes.theme.disabled, false);
    const system = change('system');
    assert.equal(root.dataset.theme, 'light');
    writes[1].resolve(response(200, {theme:'system'})); await system;
    assert.equal(root.dataset.theme, undefined); assert.equal(nodes.theme.value, 'system');
  });
});

test('failed, malformed, empty and mismatched saves preserve appearance and safely restore selector', async () => {
  for (const reply of [response(503, {error:{message:'<img src=x onerror=bad>', requestId:'req-theme'}}),
    response(403, {error:{message:'CSRF rejected', requestId:'req-csrf'}}),
    response(204), response(200, {}), response(200, {theme:'dark'}), response(200, {theme:'invalid'})]) {
    await browser(async ({nodes, root, writes, change}) => {
      const saving = change('light'); writes[0].resolve(reply); await saving;
      assert.equal(root.dataset.theme, 'dark'); assert.equal(nodes.theme.value, 'dark');
      assert.equal(nodes.theme.disabled, false); assert.equal(nodes['status-panel'].open, true);
      assert.ok(nodes.notice.textContent);
      if (reply.status === 503) assert.equal(nodes.notice.textContent, '<img src=x onerror=bad> (request req-theme)');
      if (reply.status === 403) assert.match(nodes.notice.textContent, /req-csrf/);
    });
  }
  await browser(async ({nodes, root, writes, change}) => {
    const saving = change('light'); writes[0].reject(Error('private wire detail')); await saving;
    assert.equal(root.dataset.theme, 'dark'); assert.equal(nodes.theme.value, 'dark');
    assert.doesNotMatch(nodes.notice.textContent, /private wire detail/);
  });
});

test('late initial GET cannot overwrite a pending, successful or failed user selection', async () => {
  for (const order of ['pending', 'success', 'failure']) {
    const get = deferred();
    await browser(async ({nodes, root, writes, change}) => {
      const saving = change('light');
      if (order !== 'pending') {
        writes[0].resolve(order === 'success' ? response(200, {theme:'light'}) : response(500, {error:{message:'Failed'}}));
        await saving;
      }
      get.resolve(response(200, {theme:'dark'})); await settle();
      assert.equal(root.dataset.theme, order === 'success' ? 'light' : undefined);
      if (order === 'pending') { writes[0].resolve(response(200, {theme:'light'})); await saving; }
      assert.equal(nodes.theme.value, order === 'failure' ? 'system' : 'light');
    }, {initial:get.promise});
  }
});

test('old-server 404 defaults to system, but other read failures remain visible', async () => {
  await browser(async ({nodes, root}) => {
    assert.equal(root.dataset.theme, undefined); assert.equal(nodes.theme.value, 'system');
    assert.equal(nodes.theme.disabled, true); assert.equal(nodes['status-panel'].open, undefined);
  }, {initial:response(404, {error:{code:'not_found', message:'Not found'}})});
  await browser(async ({nodes}) => {
    assert.equal(nodes['status-panel'].open, true);
    assert.match(nodes.notice.textContent, /Not an unsupported route/);
  }, {initial:response(404, {error:{code:'settings_missing', message:'Not an unsupported route'}})});
  const unavailable = deferred();
  await browser(async ({nodes}) => {
    unavailable.reject(Error('private read failure')); await settle();
    assert.equal(nodes['status-panel'].open, true);
    assert.equal(nodes.notice.textContent, 'Connection unavailable.');
  }, {initial:unavailable.promise});
  for (const status of [401, 403, 500]) await browser(async ({nodes}) => {
    assert.equal(nodes['status-panel'].open, true);
    assert.match(nodes.notice.textContent, /read-request/);
    if (status === 401) assert.equal(nodes.theme.disabled, true);
  }, {initial:response(status, {error:{message:'Settings unavailable', requestId:'read-request'}})});
  await browser(async ({nodes}) => {
    assert.match(nodes.notice.textContent, /Invalid theme settings response/);
  }, {initial:response(200, {theme:'sepia'})});
});

test('save authentication expiry restores the confirmed theme and disables selection', async () => {
  await browser(async ({nodes, root, writes, change}) => {
    const saving = change('light');
    writes[0].resolve(response(401, {error:{message:'Session expired', requestId:'expired-request'}}));
    await saving;
    assert.equal(root.dataset.theme, 'dark'); assert.equal(nodes.theme.value, 'dark');
    assert.equal(nodes.theme.disabled, true); assert.equal(nodes.login.hidden, false);
    assert.match(nodes['login-notice'].textContent, /expired-request/);
  });
});

test('logout fences an in-flight save and reauthentication reloads the shared value', async () => {
  await browser(async ({nodes, root, writes, requests, change}) => {
    const saving = change('light'); await nodes.logout.onclick();
    writes[0].resolve(response(200, {theme:'light'})); await saving;
    assert.equal(root.dataset.theme, 'dark'); assert.equal(nodes.theme.value, 'dark');
    assert.equal(nodes.theme.disabled, true);
    await nodes['login-form'].onsubmit({preventDefault() {}});
    assert.equal(requests.filter(r => r.path === 'settings' && r.method === 'GET').length, 2);
    assert.equal(nodes.theme.value, 'dark'); assert.equal(nodes.theme.disabled, false);
  });
});
