import test from 'node:test';
import assert from 'node:assert/strict';
import {
  safeEndpoint, groupHosts, hostsSummary, catalogMetadata, renderHostCards,
} from '../static/js/hosts.js';

// Deliberately no dataset (including on the prototype). Text must never be
// interpreted as markup, and keyed rendering must really move/remove nodes.
class FakeNode {
  constructor(tagName) {
    this.tagName = tagName.toUpperCase();
    this.children = [];
    this.parentNode = null;
    this.attributes = new Map();
    this.className = '';
    this.disabled = false;
    this._text = '';
  }
  get innerHTML() { throw new Error('innerHTML is forbidden'); }
  set innerHTML(_) { throw new Error('innerHTML is forbidden'); }
  get textContent() {
    return this._text + this.children.map(child => child.textContent).join('');
  }
  set textContent(value) {
    for (const child of this.children) child.parentNode = null;
    this.children = [];
    this._text = String(value);
  }
  setAttribute(name, value) { this.attributes.set(name, String(value)); }
  getAttribute(name) { return this.attributes.get(name) ?? null; }
  append(...nodes) { for (const node of nodes) this.insertBefore(node, null); }
  insertBefore(node, reference) {
    if (node === reference) return node;
    if (reference !== null && !this.children.includes(reference)) {
      throw new Error('Reference is not a child');
    }
    node.remove();
    const index = reference === null ? this.children.length : this.children.indexOf(reference);
    this.children.splice(index, 0, node);
    node.parentNode = this;
    return node;
  }
  remove() {
    if (!this.parentNode) return;
    const siblings = this.parentNode.children;
    siblings.splice(siblings.indexOf(this), 1);
    this.parentNode = null;
  }
}

function fixture(t) {
  const previous = Object.getOwnPropertyDescriptor(globalThis, 'document');
  Object.defineProperty(globalThis, 'document', {
    configurable: true, value: {createElement: tag => new FakeNode(tag)},
  });
  t.after(() => {
    if (previous) Object.defineProperty(globalThis, 'document', previous);
    else delete globalThis.document;
  });
  const parent = new FakeNode('main');
  assert.equal('dataset' in parent, false);
  return parent;
}

const host = (id, status = 'connected', extra = {}) => ({
  id, status, label: id, endpoint: 'wss://example.test', ...extra,
});
const noopCallbacks = {selectHost() {}, createSession() {}};
const cards = parent => parent.children.flatMap(group => group.list.children);
function renderedValues(node) {
  return [node.textContent, node.className, ...node.attributes.values(),
    ...node.children.flatMap(renderedValues)].join('\n');
}

test('groupHosts groups only exact connected status, preserving order and identities', () => {
  const statuses = ['disconnected', 'connected', 'connecting', 'reconnecting',
    'failed', 'Connected', 'CONNECTED', '', undefined, null, 'unknown', 'connected'];
  const hosts = statuses.map((status, i) => host(`host-${i}`, status));
  // The host factory defaults undefined; explicitly exercise a missing status.
  delete hosts[8].status;
  const original = hosts.slice();
  const groups = groupHosts(hosts);
  assert.deepEqual(groups.map(({id, label}) => ({id, label})), [
    {id: 'connected', label: 'Connected'}, {id: 'other', label: 'Other'},
  ]);
  assert.deepEqual(groups[0].hosts, [hosts[1], hosts[11]]);
  assert.deepEqual(groups[1].hosts, hosts.filter(h => h.status !== 'connected'));
  for (const group of groups) for (const h of group.hosts) assert.ok(hosts.includes(h));
  assert.deepEqual(hosts, original);
  assert.equal(hostsSummary(hosts), '12 saved · 2 connected');
  assert.equal(hostsSummary([]), '0 saved · 0 connected');
  assert.deepEqual(groupHosts([]).map(group => group.hosts), [[], []]);
});

test('catalogMetadata counts only sessions belonging to the matching hostId', () => {
  const h = host('target');
  for (const [sessions, expected] of [
    [[], '0 sessions'], [[{}], '1 session'], [[{}, {}], '2 sessions'],
  ]) {
    assert.equal(catalogMetadata(h, {hostId: h.id, sessions}), expected);
    assert.equal(catalogMetadata(h, {hostId: h.id, sessions, stale: true}),
      `${expected} · cached, stale`);
    assert.equal(catalogMetadata(h, {hostId: 'other', sessions, stale: true}),
      'Sessions not loaded');
  }
  for (const catalog of [undefined, null, {}, {sessions: []},
    {hostId: 'target'}, {hostId: 'target', sessions: null},
    {hostId: 'target', sessions: {length: 42}},
    {hostId: 'target', sessions: 'secret'}, {hostId: 'TARGET', sessions: []}]) {
    assert.equal(catalogMetadata(h, catalog), 'Sessions not loaded');
  }
});

test('safeEndpoint exposes only the URL hostname and transport for ws/wss', () => {
  for (const [scheme, transport] of [['ws', 'Not encrypted'], ['wss', 'TLS']]) {
    assert.deepEqual(safeEndpoint(
      `${scheme}://private-user:private-password@EXAMPLE.test:9876/private-path?private-query=yes#private-fragment`,
    ), {hostname: 'example.test', transport});
    assert.deepEqual(safeEndpoint(
      `${scheme}://private-user:private-password@[2001:db8::1]:9876/private-path?private-query=yes#private-fragment`,
    ), {hostname: '[2001:db8::1]', transport});
  }
});

test('safeEndpoint returns a constant fallback for malformed or unsupported endpoints', () => {
  for (const endpoint of [undefined, null, '', 'not a URL', '/relative/path',
    'ws://', 'wss://[broken', 'ws://example.test:invalid',
    'https://user:password@example.test/private?token=secret#fragment',
    'http://example.test', 'ftp://example.test', 'file:///private',
    'javascript:alert("secret")', 'data:text/plain,secret']) {
    assert.deepEqual(safeEndpoint(endpoint), {
      hostname: 'Endpoint unavailable', transport: 'Transport unknown',
    });
  }
});

test('renderer uses safe text and attributes without dataset or innerHTML', t => {
  const parent = fixture(t);
  const label = '<img src=x onerror="steal()"> & <script>secret()</script>';
  renderHostCards(parent, [host('explicit-id', 'connected', {
    label, endpoint: 'ws://private-user:private-password@example.test:9876/private-path?private-query=yes#private-fragment',
  })], null, 'explicit-id', noopCallbacks);
  const [card] = cards(parent);
  assert.equal(card.label.textContent, label);
  assert.equal(card.label.children.length, 0);
  assert.equal(card.select.getAttribute('aria-label'), `Select host ${label}`);
  assert.equal(card.session.getAttribute('aria-label'), `New session on ${label}`);
  assert.equal(card.endpoint.textContent, 'example.test');
  assert.equal(card.transport.textContent, 'Not encrypted');
  assert.match(card.transport.className, /\bunencrypted\b/);
  assert.equal(card.catalog.textContent, 'Sessions not loaded');
  const output = renderedValues(parent);
  for (const secret of ['private-user', 'private-password', '9876', 'private-path', 'private-query', 'private-fragment']) {
    assert.equal(output.includes(secret), false, `endpoint component leaked: ${secret}`);
  }
  function check(node) {
    assert.equal('dataset' in node, false);
    for (const child of node.children) check(child);
  }
  check(parent);
});

test('renderer groups status text, disables Session offline, and passes explicit host IDs', t => {
  const parent = fixture(t);
  const selections = [], sessions = [];
  const callbacks = {
    selectHost: id => selections.push(id), createSession: id => sessions.push(id),
  };
  const statuses = ['disconnected', 'connected', 'connecting', 'reconnecting', 'failed', 'unrecognized'];
  const hosts = statuses.map((status, i) => host(`id-${i}`, status, {label: `Label ${i}`}));
  renderHostCards(parent, hosts, {hostId: 'id-1', sessions: [], stale: true}, 'id-0', callbacks);
  assert.deepEqual(parent.children.map(group => group.heading.textContent), ['Connected', 'Other']);
  assert.deepEqual(parent.children[0].list.children.map(card => card.label.textContent), ['Label 1']);
  assert.deepEqual(parent.children[1].list.children.map(card => card.label.textContent),
    ['Label 0', 'Label 2', 'Label 3', 'Label 4', 'Label 5']);
  const labels = ['Disconnected', 'Connected', 'Connecting', 'Reconnecting', 'Failed', 'Status unknown'];
  for (const [i, h] of hosts.entries()) {
    const card = cards(parent).find(candidate => candidate.label.textContent === h.label);
    assert.equal(card.stateText.textContent, labels[i]);
    assert.equal(card.state.className, `host-state ${i === 1 ? 'connected' : i === 4 ? 'error' : 'offline'}`);
    assert.equal(card.session.textContent, '+ Session');
    assert.equal(card.session.disabled, i !== 1);
    assert.equal(card.select.getAttribute('aria-pressed'), String(i === 0));
    assert.equal(card.className, `host-card${i === 0 ? ' active' : ''}`);
    assert.equal(card.catalog.textContent, i === 1 ? '0 sessions · cached, stale' : 'Sessions not loaded');
    card.select.onclick();
    card.session.onclick(); // Exercise the guard even when invoked programmatically.
  }
  assert.deepEqual(selections, hosts.map(h => h.id));
  assert.deepEqual(sessions, ['id-1']);
});

test('rerenders and selection changes preserve keyed groups, cards, and buttons', t => {
  const parent = fixture(t);
  const a = host('a'), b = host('b'), c = host('c', 'disconnected');
  renderHostCards(parent, [a, b, c], null, 'a', noopCallbacks);
  const groups = [...parent.children];
  const [cardA, cardB, cardC] = cards(parent);
  const selectA = cardA.select, sessionA = cardA.session, labelA = cardA.label;
  renderHostCards(parent, [a, b, c], null, 'a', noopCallbacks);
  assert.strictEqual(parent.children[0], groups[0]);
  assert.strictEqual(parent.children[1], groups[1]);
  assert.strictEqual(cards(parent)[0], cardA);
  assert.strictEqual(cards(parent)[1], cardB);
  assert.strictEqual(cards(parent)[2], cardC);

  const selections = [], sessions = [];
  renderHostCards(parent, [b, {...a, label: 'Renamed', endpoint: 'wss://new.test'}, c],
    {hostId: 'a', sessions: [{}]}, 'b', {
      selectHost: id => selections.push(id), createSession: id => sessions.push(id),
    });
  assert.strictEqual(parent.children[0], groups[0]);
  assert.strictEqual(parent.children[1], groups[1]);
  assert.strictEqual(cards(parent)[0], cardB);
  assert.strictEqual(cards(parent)[1], cardA);
  assert.strictEqual(cards(parent)[2], cardC);
  assert.strictEqual(cardA.select, selectA);
  assert.strictEqual(cardA.session, sessionA);
  assert.strictEqual(cardA.label, labelA);
  assert.equal(cardA.label.textContent, 'Renamed');
  assert.equal(cardA.endpoint.textContent, 'new.test');
  assert.equal(cardA.transport.textContent, 'TLS');
  assert.equal(cardA.transport.className, 'transport-tag');
  assert.equal(cardA.catalog.textContent, '1 session');
  assert.equal(cardA.select.getAttribute('aria-pressed'), 'false');
  assert.equal(cardB.select.getAttribute('aria-pressed'), 'true');
  assert.equal(cardA.className, 'host-card');
  assert.equal(cardB.className, 'host-card active');
  cardA.select.onclick();
  cardA.session.onclick();
  assert.deepEqual(selections, ['a']);
  assert.deepEqual(sessions, ['a']);
});

test('renderer falls back to the explicit ID for an empty label and hides invalid endpoints', t => {
  const parent = fixture(t);
  renderHostCards(parent, [host('fallback-id', 'disconnected', {
    label: '', endpoint: 'https://secret:password@example.test/private',
  })], null, null, noopCallbacks);
  assert.deepEqual(parent.children.map(group => group.heading.textContent), ['Other']);
  const [card] = cards(parent);
  assert.equal(card.label.textContent, 'fallback-id');
  assert.equal(card.select.getAttribute('aria-label'), 'Select host fallback-id');
  assert.equal(card.endpoint.textContent, 'Endpoint unavailable');
  assert.equal(card.transport.textContent, 'Transport unknown');
  assert.equal(card.session.disabled, true);
  assert.equal(card.select.getAttribute('aria-pressed'), 'false');
});

test('empty state is stable and replaces obsolete groups/cards in both directions', t => {
  const parent = fixture(t);
  renderHostCards(parent, [], null, null, noopCallbacks);
  assert.equal(parent.children.length, 1);
  const empty = parent.children[0];
  assert.equal(empty.heading.textContent, 'No saved hosts yet');
  assert.equal(empty.list.children.length, 0);
  renderHostCards(parent, [], null, null, noopCallbacks);
  assert.strictEqual(parent.children[0], empty);
  renderHostCards(parent, [host('a')], null, 'a', noopCallbacks);
  assert.equal(empty.parentNode, null);
  assert.equal(parent.children.length, 1);
  const connected = parent.children[0];
  assert.equal(connected.heading.textContent, 'Connected');
  assert.equal(cards(parent).length, 1);
  renderHostCards(parent, [], null, null, noopCallbacks);
  assert.equal(connected.parentNode, null);
  assert.equal(parent.children.length, 1);
  assert.equal(parent.children[0].heading.textContent, 'No saved hosts yet');
  assert.equal(cards(parent).length, 0);
});
