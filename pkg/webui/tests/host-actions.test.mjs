import test from 'node:test';
import assert from 'node:assert/strict';
import {readFile} from 'node:fs/promises';
import {webcrypto} from 'node:crypto';

class Node {
  constructor(tagName) {
    this.tagName = tagName;
    this.children = [];
    this.parentNode = null;
    this.attributes = new Map();
    this.textContent = '';
    this.value = '';
    this.disabled = false;
    this.hidden = false;
    this.open = false;
    this.modalCount = 0;
    this.dataset = {};
    this.isConnected = true;
    this.scrollTop = 0;
    this.scrollHeight = 1000;
    this.clientHeight = 400;
  }
  append(...nodes) { for (const node of nodes) this.insertBefore(node, null); }
  insertBefore(node, before) {
    if (node === before) return;
    node.remove();
    this.children.splice(before ? this.children.indexOf(before) : this.children.length, 0, node);
    node.parentNode = this;
  }
  remove() {
    if (!this.parentNode) return;
    const siblings = this.parentNode.children;
    siblings.splice(siblings.indexOf(this), 1);
    this.parentNode = null;
  }
  replaceChildren(...nodes) {
    for (const node of [...this.children]) node.remove();
    this.append(...nodes);
  }
  setAttribute(name, value) { this.attributes.set(name, String(value)); }
  getAttribute(name) { return this.attributes.get(name) ?? null; }
  addEventListener() {}
  focus() {}
  showModal() { this.open = true; this.modalCount++; }
  close() { this.open = false; this.onclose?.(); }
  querySelectorAll(selector) {
    const tags = selector.split(',').map(tag => tag.trim());
    return this.children.flatMap(node => [
      ...(tags.includes(node.tagName) ? [node] : []), ...node.querySelectorAll(selector),
    ]);
  }
  set innerHTML(_) { throw new Error('unsafe HTML'); }
}

const realSetTimeout = globalThis.setTimeout;
const sleep = ms => new Promise(resolve => realSetTimeout(resolve, ms));
async function eventually(predicate, message) {
  const deadline = Date.now() + 2500;
  while (!predicate() && Date.now() < deadline) await sleep(10);
  assert.ok(predicate(), message);
}

test('host selection is local; card and global session dialogs retain their explicit host target', async () => {
  const html = await readFile(new URL('../templates/shell.html', import.meta.url), 'utf8');
  const nodes = Object.fromEntries([...html.matchAll(/id="([^"]+)"/g)]
    .map(([, id]) => [id, new Node('div')]));
  nodes.mode.value = 'send';
  nodes.timeline.append(nodes['session-title'], nodes.turns, nodes['queue-panel'], nodes['status-panel'], nodes.composer);
  const hosts = ['a', 'b', 'c'].map(id => ({
    id, label: `Host ${id}`, status: id === 'c' ? 'disconnected' : 'connected',
    endpoint: `wss://${id}.example.test`,
  }));
  const catalogs = Object.fromEntries(hosts.map(({id}) => [id, {
    hostId: id, stale: false, sessions: [{handle: `${id}-session`, title: `${id} catalog session`}],
  }]));
  const requests = [], streams = [], timers = new Set();
  const names = ['document', 'location', 'crypto', 'matchMedia', 'fetch', 'EventSource', 'setInterval', 'setTimeout'];
  const previous = new Map(names.map(name => [name, Object.getOwnPropertyDescriptor(globalThis, name)]));
  const install = (name, value) => Object.defineProperty(globalThis, name, {configurable: true, writable: true, value});
  const mutations = () => requests.filter(request => request.method !== 'GET');
  const cards = () => nodes['host-cards'].children.flatMap(group => group.list.children);
  const card = id => cards().find(node => node.label.textContent === `Host ${id}`);
  const assertSelected = id => {
    assert.equal(nodes.hosts.value, id);
    for (const host of hosts) {
      assert.equal(card(host.id).select.getAttribute('aria-pressed'), String(host.id === id));
      assert.equal(card(host.id).className, `host-card${host.id === id ? ' active' : ''}`);
    }
  };
  const catalogLoaded = id => nodes.sessions.querySelectorAll('button')[0]?.textContent === `${id} catalog session`;
  const changeHost = id => { nodes.hosts.value = id; nodes.hosts.onchange(); };
  const assertCatalogReset = () => {
    assert.equal(nodes.sessions.children.length, 0);
    for (const node of cards()) assert.equal(node.catalog.textContent, 'Sessions not loaded');
  };

  try {
    install('document', {
      getElementById: id => nodes[id],
      querySelector: () => ({content: '/bridge/ahp/'}),
      createElement: tag => new Node(tag), documentElement: new Node('html'),
    });
    install('location', {origin: 'http://localhost'});
    install('crypto', webcrypto);
    install('matchMedia', () => ({matches: true, addEventListener() {}}));
    // The app owns two reconciliation intervals. Never let them keep this test alive.
    install('setInterval', () => 0);
    install('setTimeout', (fn, delay, ...args) => {
      const timer = realSetTimeout(() => { timers.delete(timer); fn(...args); }, delay);
      timers.add(timer);
      return timer;
    });
    install('fetch', async (url, init) => {
      const path = new URL(url).pathname.replace('/bridge/ahp/api/v1/', '');
      const request = {path, method: init.method, body: init.body && JSON.parse(init.body), headers: init.headers};
      requests.push(request);
      let body;
      if (request.method === 'GET' && path === 'auth') body = {principal: 'operator', csrfToken: 'csrf'};
      else if (request.method === 'GET' && path === 'settings') body = {theme: 'system'};
      else if (request.method === 'GET' && path === 'hosts') body = hosts;
      else if (request.method === 'GET' && /^hosts\/[abc]\/sessions$/.test(path)) body = catalogs[path.split('/')[1]];
      else if (request.method === 'GET' && path === 'hosts/b/agents') body={hostId:'b',generation:1,agents:[{provider:'provider-b',name:'Provider B',multipleWorkingDirectories:true}]};
      else if (request.method === 'POST' && path === 'hosts/b/session-config/resolve') body = {resolved: 'provider-b', config: request.body.config};
      else if (request.method === 'POST' && path === 'hosts/b/sessions') body = {};
      else throw new Error(`Unexpected request: ${request.method} ${path}`);
      return {ok: true, status: 200, text: async () => JSON.stringify(body)};
    });
    install('EventSource', class {
      constructor(url) { this.url = url; this.listeners = {}; streams.push(this); }
      addEventListener(name, handler) { this.listeners[name] = handler; }
      close() { this.closed = true; }
    });

    await import('../static/js/app.js?host-actions');
    await eventually(() => catalogLoaded('a'), 'initial matching catalog loaded');
    assert.equal(streams.length, 1);
    assert.equal(streams[0].url, 'http://localhost/bridge/ahp/api/v1/events');
    assert.equal(typeof streams[0].listeners['catalog.updated'], 'function');
    assertSelected('a');
    assert.equal(card('a').catalog.textContent, '1 session');
    assert.equal(card('b').catalog.textContent, 'Sessions not loaded');

    // Card selection clears the old catalog synchronously; subsequent reads are fine.
    for (const id of ['b', 'c', 'a']) {
      const start = requests.length;
      card(id).select.onclick();
      assertSelected(id);
      assertCatalogReset();
      assert.equal(nodes.dialog.open, false);
      assert.equal(mutations().length, 0);
      await eventually(() => catalogLoaded(id), `matching catalog for ${id}`);
      assert.equal(card(id).catalog.textContent, '1 session');
      assert.ok(requests.slice(start).every(request => request.method === 'GET'));
      assert.equal(nodes['new-session'].disabled, id === 'c');
    }

    // Both entry points must use the existing modal, not create anything on open.
    for (const entry of ['card', 'global']) {
      if (entry === 'global') {
        card('b').select.onclick();
        await eventually(() => catalogLoaded('b'), 'global action selects b first');
      } else {
        assertSelected('a');
      }
      const before = mutations().length, opened = nodes.dialog.modalCount;
      if (entry === 'card') card('b').session.onclick();
      else nodes['new-session'].onclick();
      assertSelected('b');
      assert.equal(nodes.dialog.open, true);
      assert.equal(nodes.dialog.modalCount, opened + 1);
      assert.equal(nodes['dialog-title'].textContent, 'Create a dedicated new session');
      assert.equal(nodes['dialog-submit'].hidden, false);
      assert.equal(mutations().length, before, 'opening a dialog must not mutate');

      const fields = nodes['dialog-fields'].children;
      const input = label => {
        const field = fields.find(node => node.tagName === 'label' && node.textContent === label);
        assert.ok(field, `existing modal field: ${label}`);
        return field.children[0];
      };
      const title = `${entry} session on b`;
      const config = {model: 'actual-model-b', temperature: 0.25, nested: {enabled: true}};
      input('Title').value = title;
      await eventually(()=>!input('Agent').disabled,'host-specific agents discovered');
      input('Agent').value = 'provider-b';
      input('Remote working directories, one absolute path or URI per line').value = '\n  /remote/b/project  \n\n file:///remote/b/extra \n';
      input('Configuration values (JSON object)').value = JSON.stringify(config);
      const resolve = fields.find(node => node.tagName === 'button');
      assert.equal(resolve.textContent, 'Resolve provider configuration');

      // Deliberately change selection through the real select handler while open.
      changeHost('a');
      assertSelected('a');
      assertCatalogReset();
      assert.equal(nodes.dialog.open, true);
      await eventually(() => catalogLoaded('a'), 'selection refresh cannot retarget modal');
      assert.equal(mutations().length, before);
      await resolve.onclick();
      assert.equal(nodes.dialog.open, true);
      assert.deepEqual(mutations().slice(before).map(({path, method, body}) => ({path, method, body})), [{
        path: 'hosts/b/session-config/resolve', method: 'POST',
        body: {config, provider: 'provider-b', workingDirectory: '/remote/b/project'},
      }]);
      const result = fields.find(node => node.tagName === 'pre');
      assert.deepEqual(JSON.parse(result.textContent), {resolved: 'provider-b', config});
      assert.equal(requests.filter(request => request.method === 'POST' && /\/sessions$/.test(request.path)).length,
        entry === 'card' ? 0 : 1, 'resolve is not session creation');

      await nodes['dialog-form'].onsubmit({preventDefault() {}});
      assert.equal(nodes.dialog.open, false);
      assert.equal(nodes['dialog-error'].textContent, '');
      assertSelected('a');
      assert.deepEqual(mutations().slice(before).map(({path, method, body}) => ({path, method, body})), [
        {path: 'hosts/b/session-config/resolve', method: 'POST', body: {config, provider: 'provider-b', workingDirectory: '/remote/b/project'}},
        {path: 'hosts/b/sessions', method: 'POST', body: {
          title, workingDirectories: ['/remote/b/project', 'file:///remote/b/extra'], config, provider: 'provider-b',
        }},
      ]);
    }

    const before = mutations().length, opened = nodes.dialog.modalCount;
    assert.equal(card('c').session.disabled, true);
    card('c').session.onclick(); // Exercise the guard even on a programmatic click.
    assertSelected('a');
    assert.equal(nodes.dialog.open, false);
    assert.equal(nodes.dialog.modalCount, opened);
    card('c').select.onclick();
    assertSelected('c');
    assertCatalogReset();
    assert.equal(nodes['new-session'].disabled, true);
    nodes['new-session'].onclick();
    card('c').session.onclick();
    await eventually(() => catalogLoaded('c'), 'disconnected host can still be locally selected');
    await sleep(220); // Include deferred reconciliation in the no-mutation assertion.
    assert.equal(nodes.dialog.open, false);
    assert.equal(nodes.dialog.modalCount, opened);
    assert.equal(mutations().length, before);
    assert.equal(mutations().length, 4);
    for (const request of mutations()) {
      assert.equal(request.method, 'POST');
      assert.ok(['hosts/b/session-config/resolve', 'hosts/b/sessions'].includes(request.path));
      assert.equal(request.headers['X-CSRF-Token'], 'csrf');
    }
  } finally {
    for (const stream of streams) stream.close();
    for (const timer of timers) clearTimeout(timer);
    for (const [name, descriptor] of previous) {
      if (descriptor) Object.defineProperty(globalThis, name, descriptor);
      else delete globalThis[name];
    }
  }
});
