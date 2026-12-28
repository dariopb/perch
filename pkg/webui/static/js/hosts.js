import {el, keyed, setText} from './core.js';

// Never render an endpoint verbatim, including in attributes or parse errors.
// Host projections should already be secret-free; this is defense in depth.
export function safeEndpoint(endpoint) {
  try {
    const url = new URL(endpoint);
    if (!['ws:', 'wss:'].includes(url.protocol) || !url.hostname) throw new Error();
    return {hostname:url.hostname, transport:url.protocol === 'wss:' ? 'TLS' : 'Not encrypted'};
  } catch { return {hostname:'Endpoint unavailable', transport:'Transport unknown'}; }
}
export function groupHosts(hosts) {
  return [
    {id:'connected', label:'Connected', hosts:hosts.filter(h => h.status === 'connected')},
    {id:'other', label:'Other', hosts:hosts.filter(h => h.status !== 'connected')},
  ];
}
export function hostsSummary(hosts) {
  return `${hosts.length} saved · ${hosts.filter(h => h.status === 'connected').length} connected`;
}
export function catalogMetadata(host, catalog) {
  if (catalog?.hostId !== host.id || !Array.isArray(catalog.sessions)) return 'Sessions not loaded';
  const count = catalog.sessions.length;
  return `${count} ${count === 1 ? 'session' : 'sessions'}${catalog.stale ? ' · cached, stale' : ''}`;
}
function hostState(status) {
  const labels = {connected:'Connected', connecting:'Connecting', reconnecting:'Reconnecting', disconnected:'Disconnected', failed:'Failed'};
  return labels[status] || 'Status unknown';
}
function createCard() {
  const card = el('article', undefined, 'host-card');
  const top = el('div', undefined, 'host-card-top');
  card.select = el('button', undefined, 'host-select'); card.select.type = 'button';
  const identity = el('span', undefined, 'host-identity');
  card.label = el('span', undefined, 'host-label'); card.endpoint = el('span', undefined, 'host-endpoint');
  identity.append(card.label, card.endpoint); card.select.append(identity);
  card.state = el('span', undefined, 'host-state');
  const dot = el('span', undefined, 'status-dot'); dot.setAttribute('aria-hidden', 'true');
  card.stateText = el('span'); card.state.append(dot, card.stateText);
  top.append(card.select, card.state);
  const meta = el('div', undefined, 'host-meta');
  card.transport = el('span', undefined, 'transport-tag'); card.catalog = el('span', undefined, 'catalog-meta');
  meta.append(card.transport, card.catalog);
  card.session = el('button', '+ Session', 'host-session'); card.session.type = 'button';
  card.append(top, meta, card.session); return card;
}
export function renderHostCards(parent, hosts, catalog, selected, {selectHost, createSession}) {
  // Keep groups/cards keyed so selection, focus and disclosures survive streaming.
  const groups = groupHosts(hosts).filter(group => group.hosts.length);
  if (!groups.length) groups.push({id:'empty', label:'No saved hosts yet', hosts:[]});
  keyed(parent, groups, group => group.id, () => {
    const group = el('section', undefined, 'host-group');
    group.heading = el('h3', undefined, 'host-group-title');
    group.list = el('div', undefined, 'host-group-list'); group.append(group.heading, group.list); return group;
  }, (group, data) => {
    setText(group.heading, data.label);
    keyed(group.list, data.hosts, h => h.id, createCard, (card, h) => {
      const endpoint = safeEndpoint(h.endpoint), label = h.label || h.id;
      card.className = `host-card${h.id === selected ? ' active' : ''}`;
      setText(card.label, label); setText(card.endpoint, endpoint.hostname);
      card.select.setAttribute('aria-pressed', String(h.id === selected));
      card.select.setAttribute('aria-label', `Select host ${label}`);
      card.select.onclick = () => selectHost(h.id);
      card.state.className = `host-state ${h.status === 'connected' ? 'connected' : h.status === 'failed' ? 'error' : 'offline'}`;
      setText(card.stateText, hostState(h.status));
      setText(card.transport, endpoint.transport);
      card.transport.className = `transport-tag${endpoint.transport === 'Not encrypted' ? ' unencrypted' : ''}`;
      setText(card.catalog, catalogMetadata(h, catalog));
      card.session.disabled = h.status !== 'connected';
      card.session.setAttribute('aria-label', `New session on ${label}`);
      card.session.onclick = () => { if (!card.session.disabled) createSession(h.id); };
    });
  });
}
