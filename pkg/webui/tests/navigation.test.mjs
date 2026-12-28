import test from 'node:test';
import assert from 'node:assert/strict';
import {createNavigation} from '../static/js/navigation.js';

// These doubles use native listener semantics, rather than inventing onkeydown
// or onchange properties that the production module need not install.
class EventTarget {
  listeners = new Map();
  addEventListener(type, listener) {
    const listeners = this.listeners.get(type) || [];
    listeners.push(listener);
    this.listeners.set(type, listeners);
  }
  dispatch(type, fields = {}) {
    const event = {type, defaultPrevented: false, ...fields,
      preventDefault() { this.defaultPrevented = true; }};
    for (const listener of this.listeners.get(type) || []) listener(event);
    return event;
  }
}
class Node {
  constructor(id, doc, tagName = 'BUTTON') {
    this.id = id; this.doc = doc; this.tagName = tagName; this.hidden = false; this.inert = false;
    this.disabled = false; this.isConnected = true;
    this.tabIndex = ['DIV', 'DETAILS'].includes(tagName) ? -1 : 0;
    this.dataset = {}; this.attributes = new Map(); this.children = [];
    this.focusCalls = []; this.scrollTop = 0; this.open = false;
  }
  setAttribute(name, value) {
    this.attributes.set(name, String(value));
    if (name === 'data-nav-open') this.dataset.navOpen = String(value);
  }
  getAttribute(name) { return this.attributes.get(name) ?? null; }
  hasAttribute(name) { return this.attributes.has(name); }
  removeAttribute(name) { this.attributes.delete(name); }
  set children(nodes) {
    for (const child of this._children || []) child.parentElement = null;
    this._children = nodes;
    for (const child of nodes) child.parentElement = this;
  }
  get children() { return this._children; }
  contains(node) { return node === this || this.children.some(child => child.contains(node)); }
  querySelectorAll() {
    const descendants = node => node.children.flatMap(child => [child, ...descendants(child)]);
    return descendants(this).filter(node =>
      ['BUTTON', 'INPUT', 'SELECT', 'TEXTAREA', 'A', 'SUMMARY'].includes(node.tagName) || node.hasAttribute('tabindex'));
  }
  // Deliberately nonzero under closed details, like Firefox.
  getClientRects() { return this.hidden ? [] : [{}]; }
  focus(options) {
    const changed = this.doc.activeElement !== this;
    this.doc.activeElement = this; this.focusCalls.push(options);
    if (changed) this.doc.dispatch('focusin', {target: this});
  }
  click() { this.focus(); return this.onclick?.({currentTarget: this, target: this}); }
}
function fixture(mobile) {
  const doc = new EventTarget();
  const ids = ['workspace', 'sidebar', 'sidebar-toggle', 'sidebar-close',
    'sidebar-backdrop', 'timeline', 'session-title', 'dialog', 'draft', 'turns'];
  const nodes = Object.fromEntries(ids.map(id => [id, new Node(id, doc)]));
  const first = nodes['sidebar-close'], last = new Node('session-button', doc);
  nodes.sidebar.children = [first, last];
  nodes.workspace.children = [nodes.sidebar, nodes.timeline, nodes['sidebar-backdrop']];
  nodes.timeline.children = [nodes['session-title'], nodes.turns, nodes.draft];
  const media = new EventTarget();
  media.matches = mobile;
  media.change = matches => { media.matches = matches; return media.dispatch('change', {matches}); };
  doc.activeElement = nodes['sidebar-toggle'];
  const navigation = createNavigation({get: id => nodes[id], doc, media});
  navigation.setAuthenticated(true);
  return {nodes, doc, media, navigation, first, last};
}
function assertState({nodes}, open, mobile) {
  assert.equal(nodes.workspace.dataset.navOpen, String(open));
  assert.equal(nodes['sidebar-toggle'].getAttribute('aria-expanded'), String(open));
  assert.equal(nodes.sidebar.hidden, !open);
  assert.equal(nodes.sidebar.inert, !open);
  assert.equal(nodes.timeline.inert, mobile && open);
  assert.equal(nodes['sidebar-backdrop'].hidden, !(mobile && open));
  assert.equal(nodes['sidebar-toggle'].hidden, false);
}

test('mobile defaults closed; toggle, close and backdrop synchronize accessible state', () => {
  const f = fixture(true);
  assertState(f, false, true);
  assert.equal(typeof f.nodes['sidebar-toggle'].onclick, 'function');
  assert.equal(typeof f.nodes['sidebar-close'].onclick, 'function');
  assert.equal(typeof f.nodes['sidebar-backdrop'].onclick, 'function');
  f.nodes['sidebar-toggle'].click();
  assertState(f, true, true);
  assert.equal(f.doc.activeElement, f.first);
  f.nodes['sidebar-close'].click();
  assertState(f, false, true);
  assert.equal(f.doc.activeElement, f.nodes['sidebar-toggle']);
  f.nodes['sidebar-toggle'].click();
  f.nodes['sidebar-backdrop'].click();
  assertState(f, false, true);
  assert.equal(f.doc.activeElement, f.nodes['sidebar-toggle']);
  f.nodes['sidebar-toggle'].click();
  f.nodes['sidebar-toggle'].click();
  assertState(f, false, true);
});

test('desktop defaults open and can collapse without making the main inert', () => {
  const f = fixture(false);
  assertState(f, true, false);
  f.nodes['sidebar-toggle'].click();
  assertState(f, false, false);
  f.nodes['sidebar-toggle'].click();
  assertState(f, true, false);
  f.nodes['sidebar-close'].click();
  assertState(f, false, false);
});

test('pending-session notification remains keyboard reachable in the mobile drawer',()=>{
  const f=fixture(true);
  const notification=new Node('session-attention',f.doc,'DIV'),button=new Node('open-waiting',f.doc);
  notification.children=[button];f.nodes['session-attention']=notification;
  f.nodes['sidebar-toggle'].click();button.focus();
  assert.equal(f.doc.activeElement,button);
  assert.equal(f.doc.dispatch('keydown',{key:'Tab'}).defaultPrevented,true);
  assert.equal(f.doc.activeElement,f.first);
  f.first.focus();f.doc.dispatch('keydown',{key:'Tab',shiftKey:true});
  assert.equal(f.doc.activeElement,button);
  notification.hidden=true;f.first.focus();f.doc.dispatch('keydown',{key:'Tab',shiftKey:true});
  assert.equal(f.doc.activeElement,f.last);
});

test('Escape yields to an open native dialog, then closes navigation and restores its opener', () => {
  const f = fixture(true);
  f.nodes['sidebar-toggle'].click();
  f.nodes.dialog.open = true;
  f.doc.dispatch('keydown', {key: 'Escape'});
  assertState(f, true, true);
  f.nodes.dialog.open = false;
  f.doc.dispatch('keydown', {key: 'Escape'});
  assertState(f, false, true);
  assert.equal(f.doc.activeElement, f.nodes['sidebar-toggle']);
  const active = f.doc.activeElement;
  f.doc.dispatch('keydown', {key: 'Escape'});
  assert.equal(f.doc.activeElement, active);
});

test('Tab and Shift+Tab contain focus only while the mobile navigation is open', () => {
  const f = fixture(true);
  f.nodes['sidebar-toggle'].click();
  f.last.focus();
  assert.equal(f.doc.dispatch('keydown', {key: 'Tab', shiftKey: false}).defaultPrevented, true);
  assert.equal(f.doc.activeElement, f.first);
  assert.equal(f.doc.dispatch('keydown', {key: 'Tab', shiftKey: true}).defaultPrevented, true);
  assert.equal(f.doc.activeElement, f.last);
  f.first.focus();
  assert.equal(f.doc.dispatch('keydown', {key: 'Tab', shiftKey: false}).defaultPrevented, false);
  f.nodes.dialog.open = true;
  f.last.focus();
  assert.equal(f.doc.dispatch('keydown', {key: 'Tab'}).defaultPrevented, false);
  assert.equal(f.doc.activeElement, f.last);
  f.nodes.dialog.open = false;
  f.nodes['sidebar-close'].click();
  f.last.focus();
  assert.equal(f.doc.dispatch('keydown', {key: 'Tab'}).defaultPrevented, false);
  f.media.change(false);
  f.last.focus();
  assert.equal(f.doc.dispatch('keydown', {key: 'Tab'}).defaultPrevented, false);
});

test('closed details only admit their first direct summary despite nonzero client rects', () => {
  const f = fixture(true);
  const details = new Node('advanced', f.doc, 'DETAILS');
  const summary = new Node('advanced-summary', f.doc, 'SUMMARY');
  const summaryButton = new Node('summary-button', f.doc);
  const secondSummary = new Node('second-summary', f.doc, 'SUMMARY');
  const wrapper = new Node('wrapper', f.doc, 'DIV');
  const hiddenButton = new Node('hidden-button', f.doc);
  const nested = new Node('nested', f.doc, 'DETAILS');
  const nestedSummary = new Node('nested-summary', f.doc, 'SUMMARY');
  nested.open = true;
  nested.children = [nestedSummary];
  wrapper.children = [hiddenButton, nested];
  summary.children = [summaryButton];
  details.children = [summary, secondSummary, wrapper];
  f.nodes.sidebar.children = [f.first, f.last, details];
  assert.equal(hiddenButton.getClientRects().length, 1);
  assert.equal(nestedSummary.getClientRects().length, 1);
  assert.equal(f.doc.defaultView, undefined); // Minimal DOMs need no getComputedStyle.
  f.nodes['sidebar-toggle'].click();
  f.first.focus();
  assert.equal(f.doc.dispatch('keydown', {key: 'Tab', shiftKey: true}).defaultPrevented, true);
  assert.equal(f.doc.activeElement, summary);
  assert.equal(f.doc.dispatch('keydown', {key: 'Tab'}).defaultPrevented, true);
  assert.equal(f.doc.activeElement, f.first);
  for (const excluded of [summaryButton, secondSummary, hiddenButton, nestedSummary]) {
    excluded.focus();
    assert.equal(f.doc.dispatch('keydown', {key: 'Tab'}).defaultPrevented, true);
    assert.equal(f.doc.activeElement, f.first);
  }
  details.open = true;
  f.first.focus();
  f.doc.dispatch('keydown', {key: 'Tab', shiftKey: true});
  assert.equal(f.doc.activeElement, nestedSummary);
  details.open = false;
  // Even an open inner details/summary remains hidden by an outer closed one.
  f.first.focus();
  f.doc.dispatch('keydown', {key: 'Tab', shiftKey: true});
  assert.equal(f.doc.activeElement, summary);
});

test('hidden/inert ancestors and computed visibility/display are not Tab endpoints', () => {
  for (const reason of ['hidden', 'inert', 'display', 'visibility', 'collapse', 'rects', 'disabled', 'tabIndex']) {
    const f = fixture(true);
    const wrapper = new Node('wrapper', f.doc, 'DIV');
    const button = new Node('unavailable', f.doc);
    wrapper.children = [button];
    f.nodes.sidebar.children = [f.first, f.last, wrapper];
    if (reason === 'hidden' || reason === 'inert') wrapper[reason] = true;
    if (reason === 'disabled') button.disabled = true;
    if (reason === 'tabIndex') button.tabIndex = -1;
    if (reason === 'rects') button.getClientRects = () => [];
    f.doc.defaultView = {getComputedStyle(node) {
      assert.equal(this, f.doc.defaultView);
      return {display: reason === 'display' && node === wrapper ? 'none' : 'block',
        visibility: node === button && ['visibility', 'collapse'].includes(reason) ?
          (reason === 'collapse' ? 'collapse' : 'hidden') : 'visible'};
    }};
    f.nodes['sidebar-toggle'].click();
    f.first.focus();
    f.doc.dispatch('keydown', {key: 'Tab', shiftKey: true});
    assert.equal(f.doc.activeElement, f.last, reason);
    f.doc.dispatch('keydown', {key: 'Tab'});
    assert.equal(f.doc.activeElement, f.first, reason);
  }
});

test('focusin recovers escaped focus only for an open mobile drawer and yields to dialogs', () => {
  const f = fixture(true);
  const outside = new Node('outside', f.doc);
  f.nodes['sidebar-toggle'].click();
  outside.focus();
  assert.equal(f.doc.activeElement, f.first);
  assert.deepEqual(f.first.focusCalls.at(-1), {preventScroll: true});
  f.last.focus();
  assert.equal(f.doc.activeElement, f.last);
  f.nodes.dialog.open = true;
  outside.focus();
  assert.equal(f.doc.activeElement, outside);
  assert.equal(f.doc.dispatch('keydown', {key: 'Tab'}).defaultPrevented, false);
  f.nodes.dialog.open = false;
  f.doc.dispatch('focusin', {target: outside});
  assert.equal(f.doc.activeElement, f.first);
  f.nodes['sidebar-close'].click();
  assert.equal(f.doc.activeElement, f.nodes['sidebar-toggle']);
  outside.focus();
  assert.equal(f.doc.activeElement, outside);
  f.media.change(false);
  outside.focus();
  f.doc.dispatch('focusin', {target: outside});
  assert.equal(f.doc.activeElement, outside);
  f.media.change(true);
  f.nodes['sidebar-toggle'].click();
  f.navigation.setAuthenticated(false);
  outside.focus();
  assert.equal(f.doc.activeElement, outside);
});

test('focusin fallback handles empty drawers and cannot recursively redirect failed focus', () => {
  const f = fixture(true);
  const outside = new Node('outside', f.doc);
  f.nodes.sidebar.children = [];
  f.nodes['sidebar-toggle'].click();
  assert.equal(f.doc.activeElement, f.nodes.sidebar);
  outside.focus();
  assert.equal(f.doc.activeElement, f.nodes.sidebar);
  assert.equal(f.doc.dispatch('keydown', {key: 'Tab'}).defaultPrevented, true);
  let attempts = 0;
  f.nodes.sidebar.focus = () => {
    assert.ok(++attempts < 2, 'must not recurse when focusing fails');
    f.doc.dispatch('focusin', {target: outside});
  };
  outside.focus();
  assert.equal(attempts, 1);
});

test('closing restores a connected opener or the menu without upstream calls', t => {
  let requests = 0;
  t.mock.method(globalThis, 'fetch', () => { requests++; throw new Error('unexpected HTTP command'); });
  const f = fixture(true);
  const opener = new Node('custom-opener', f.doc);
  for (const connected of [true, false]) {
    opener.isConnected = connected;
    opener.focus();
    f.nodes['sidebar-toggle'].onclick();
    f.nodes.draft.focus(); // The focusin fallback must not replace the opener.
    assert.equal(f.doc.activeElement, f.first);
    f.doc.dispatch('keydown', {key: 'Escape'});
    assert.equal(f.doc.activeElement, connected ? opener : f.nodes['sidebar-toggle']);
    assert.deepEqual(f.doc.activeElement.focusCalls.at(-1), {preventScroll: true});
  }
  assert.equal(requests, 0);
});

test('selection closes mobile only and focuses the title without scrolling', () => {
  for (const mobile of [true, false]) {
    const f = fixture(mobile);
    if (mobile) f.nodes['sidebar-toggle'].click();
    f.navigation.selected();
    assertState(f, !mobile, mobile);
    assert.equal(f.doc.activeElement, f.nodes['session-title']);
    assert.deepEqual(f.nodes['session-title'].focusCalls.at(-1), {preventScroll: true});
    f.navigation.selected();
    assertState(f, !mobile, mobile);
  }
});

test('authentication loss hides navigation and removes the mobile main focus barrier', () => {
  for (const mobile of [true, false]) {
    const f = fixture(mobile);
    if (mobile) f.nodes['sidebar-toggle'].click();
    f.navigation.setAuthenticated(false);
    assert.equal(f.nodes.sidebar.hidden, true);
    assert.equal(f.nodes.sidebar.inert, true);
    assert.equal(f.nodes['sidebar-toggle'].hidden, true);
    assert.equal(f.nodes['sidebar-toggle'].getAttribute('aria-expanded'), 'false');
    assert.equal(f.nodes['sidebar-backdrop'].hidden, true);
    assert.equal(f.nodes.timeline.inert, false);
    assert.equal(f.nodes.workspace.dataset.navOpen, 'false');
    f.media.change(!mobile);
    assert.equal(f.nodes.sidebar.hidden, true);
    assert.equal(f.nodes['sidebar-toggle'].hidden, true);
    assert.equal(f.nodes['sidebar-backdrop'].hidden, true);
    assert.equal(f.nodes.timeline.inert, false);
    f.navigation.setAuthenticated(true);
    assertState(f, mobile, !mobile);
  }
});

test('navigation and breakpoint changes are local: no fetch, draft, scroll or expansion changes', t => {
  let requests = 0;
  t.mock.method(globalThis, 'fetch', () => { requests++; throw new Error('navigation must not issue HTTP commands'); });
  const f = fixture(false);
  const expansion = new Node('expanded-output', f.doc);
  expansion.open = true;
  f.nodes.turns.children = [expansion];
  f.nodes.draft.value = 'private unsent draft';
  f.nodes.turns.scrollTop = 127;
  f.nodes.timeline.scrollTop = 239;
  const originalTurns = f.nodes.turns.children;
  const unchanged = () => {
    assert.equal(requests, 0);
    assert.equal(f.nodes.draft.value, 'private unsent draft');
    assert.equal(f.nodes.turns.scrollTop, 127);
    assert.equal(f.nodes.timeline.scrollTop, 239);
    assert.equal(f.nodes.turns.children, originalTurns);
    assert.equal(f.nodes.turns.children[0], expansion);
    assert.equal(expansion.open, true);
  };
  f.nodes['sidebar-toggle'].click();
  assertState(f, false, false); unchanged();
  f.media.change(true);
  assertState(f, false, true); unchanged();
  f.nodes['sidebar-toggle'].click();
  assertState(f, true, true); unchanged();
  f.media.change(false);
  assertState(f, true, false); unchanged();
  f.nodes['sidebar-toggle'].click(); unchanged();
  f.media.change(true);
  assertState(f, false, true); unchanged();
  for (const close of [() => f.nodes['sidebar-close'].click(),
    () => f.nodes['sidebar-backdrop'].click(),
    () => f.doc.dispatch('keydown', {key: 'Escape'})]) {
    f.nodes['sidebar-toggle'].click(); unchanged();
    close();
    assertState(f, false, true); unchanged();
  }
  f.navigation.selected(); unchanged();
  f.navigation.setAuthenticated(false); unchanged();
});
