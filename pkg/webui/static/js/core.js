// Browser-local state and same-origin HTTP client. Never persist/broadcast drafts.
export const scopeKey = (host, session, chat) => JSON.stringify([host, session, chat]);
export const segment = value => encodeURIComponent(value);
const tokenCount = n => Number.isSafeInteger(n) && n >= 0;
export function contextUsageLabel(usage, compact = false) {
  if (!usage || !tokenCount(usage.usedTokens) || !tokenCount(usage.maxTokens) || usage.maxTokens === 0) return '';
  const percent = `${(usage.usedTokens * 100 / usage.maxTokens).toFixed(1)}%`;
  return compact ? percent : `Context: ${usage.usedTokens.toLocaleString()} / ${usage.maxTokens.toLocaleString()} tokens (${percent})`;
}
export function tokenUsageLabel(usage) {
  if (!usage || !tokenCount(usage.inputTokens) || !tokenCount(usage.outputTokens) || !['turn','lastRequest'].includes(usage.scope)) return '';
  return `${usage.scope === 'turn' ? 'Turn tokens' : 'Last request'}: ${usage.inputTokens.toLocaleString()} in · ${usage.outputTokens.toLocaleString()} out`;
}
// Only the documented async states identify an operation, not a host DTO's ID.
export function operationDTO(result) {
  const op = result?.operation || result;
  return typeof op?.id === 'string' && ['pending','confirmed','failed','unknown'].includes(op.state) ? op : null;
}
export function hostSummary(host, catalog) {
  if (!host) return 'Host state unavailable; refresh to reconcile.';
  const matching = catalog?.hostId === host.id && Array.isArray(catalog.sessions);
  return `${host.status}${host.errorCode ? ' — ' + host.errorCode : ''} — ` +
    (matching ? `session_count: ${catalog.sessions.length} — catalog ${catalog.stale ? 'stale' : 'fresh'}` : 'catalog unavailable');
}
// randomUUID is secure-context-only; getRandomValues also works on LAN HTTP.
// These IDs are idempotency keys, never credentials or authorization tokens.
export function randomID(provider = globalThis.crypto) {
  if (typeof provider?.randomUUID === 'function') return provider.randomUUID();
  if (typeof provider?.getRandomValues !== 'function') throw new Error('Secure random generation is unavailable. Use a supported browser or HTTPS.');
  const bytes = provider.getRandomValues(new Uint8Array(16));
  bytes[6] = (bytes[6] & 0x0f) | 0x40;
  bytes[8] = (bytes[8] & 0x3f) | 0x80;
  const hex = Array.from(bytes, byte => byte.toString(16).padStart(2, '0')).join('');
  return `${hex.slice(0,8)}-${hex.slice(8,12)}-${hex.slice(12,16)}-${hex.slice(16,20)}-${hex.slice(20)}`;
}
export class Drafts {
  constructor() { this.items = new Map(); this.submissions = new Map(); }
  get(key) { if (!this.items.has(key)) this.items.set(key, {text: '', attachments: [], mode: 'send', busy: false, operation: null}); return this.items.get(key); }
  accepted(key, submitted, operation, attachments = []) {
    const draft = this.get(key);
    if (draft.text === submitted) draft.text = '';
    const sent = new Set(attachments.map(file => file.id));
    draft.attachments = draft.attachments.filter(file => !sent.has(file.id));
    draft.operation = operation;
    if (operation?.id) {
      this.submissions.set(operation.id, {key, submitted, attachments});
      if (operation.state === 'failed' || operation.state === 'confirmed') this.outcome(operation);
    }
  }
  outcome(operation) {
    const entry = this.submissions.get(operation.id);
    if (!entry || !['failed','confirmed'].includes(operation.state)) return null;
    this.submissions.delete(operation.id);
    if (operation.state === 'failed') {
      const draft = this.get(entry.key);
      const existing = new Set(draft.attachments.map(file => file.id));
      draft.attachments.push(...entry.attachments.filter(file => !existing.has(file.id)));
      if (!draft.text) draft.text = entry.submitted;
      else if (entry.submitted) draft.failedText = [...(draft.failedText || []), entry.submitted];
      return entry.key;
    }
    return null;
  }
}
export class APIError extends Error {
  constructor(message, status = 0, code = '', requestId = '', reason = '') { super(message); this.status = status; this.code = code; this.requestId = requestId; this.reason = reason; }
}
export class API {
  constructor(base, fetcher = globalThis.fetch.bind(globalThis)) {
    this.base = new URL(base, globalThis.location?.origin || 'http://localhost');
    this.fetcher = fetcher; this.csrf = '';
  }
  url(path) {
    if (path.startsWith('/') || path.includes('..') || /^[a-z]+:/i.test(path)) throw new Error('Invalid relative API path');
    return new URL('api/v1/' + path, this.base).href;
  }
  async request(path, method = 'GET', body, key, binary = false) {
    const headers = {Accept: 'application/json'};
    if (body !== undefined) headers['Content-Type'] = 'application/json';
    if (method !== 'GET') {
      if (this.csrf) headers['X-CSRF-Token'] = this.csrf;
      if (method === 'POST' && path !== 'login' && path !== 'logout') headers['Idempotency-Key'] = key || randomID();
    }
    let response;
    try { response = await this.fetcher(this.url(path), {method, headers, credentials: 'same-origin', cache: 'no-store', body: body === undefined ? undefined : JSON.stringify(body)}); }
    catch { throw new APIError(method === 'GET' ? 'Connection unavailable.' : 'Delivery is unknown. Draft retained; reconcile state before intentionally retrying.'); }
    if (binary && response.ok) return response.blob();
    let data = null;
    const text = await response.text();
    if (text) { try { data = JSON.parse(text); } catch { throw new APIError('Invalid server response; reconcile state before retrying.', response.status); } }
    if (!response.ok) {
      const requestId = typeof data?.error?.requestId === 'string' ? data.error.requestId : '';
      const message = data?.error?.message || `Request failed (${response.status})`;
      throw new APIError(`${message}${requestId ? ` (request ${requestId})` : ''}`, response.status, data?.error?.code, requestId, data?.error?.reason);
    }
    return data;
  }
}
// One pending refresh plus one trailing refresh; never one HTTP request per token.
export function coalesce(fn, delay = 100) {
  let timer = null, running = false, again = false;
  const invoke = async () => {
    timer = null; running = true;
    try { await fn(); } finally { running = false; if (again) { again = false; trigger(); } }
  };
  function trigger() { if (running) { again = true; return; } if (timer === null) timer = setTimeout(invoke, delay); }
  return trigger;
}
export function resumableTurn(chat) {
  const turn = chat?.turns?.at(-1), part = turn?.responseParts?.at(-1);
  return !chat?.activeTurn && turn?.state === 'error' && part?.kind === 'error' && part.resumable === true ? turn.id : null;
}
export function partKey(part, index) {
  return JSON.stringify([part.kind, part.id || part.toolCall?.toolCallId || part.request?.id || `position:${index}`]);
}
export function plain(value) { return typeof value === 'string' ? value : value?.markdown ?? JSON.stringify(value ?? '', null, 2); }
export function el(tag, text, className) {
  const node = document.createElement(tag);
  if (text !== undefined) node.textContent = String(text);
  if (className) node.className = className;
  return node;
}
export function setText(node, text) { text = String(text ?? ''); if (node.textContent !== text) node.textContent = text; }
// Reuse and move keyed children only when order changes. No per-token DOM replacement.
export function keyed(parent, items, keyOf, create, update) {
  const nodes = parent._keys || new Map(), next = new Map();
  items.forEach((item, index) => {
    const key = keyOf(item, index); let node = nodes.get(key);
    if (!node) node = create(item, index);
    update(node, item, index); next.set(key, node);
    const current = parent.children[index]; if (current !== node) parent.insertBefore(node, current || null);
  });
  for (const [key, node] of nodes) if (!next.has(key)) node.remove();
  parent._keys = next;
}
