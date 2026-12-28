import {API, APIError, Drafts, scopeKey, segment, coalesce, resumableTurn, operationDTO, hostSummary, contextUsageLabel, el, keyed, setText} from './core.js';
import {renderTimeline, subagents, updateRunningTimes} from './timeline.js';
import {createNavigation} from './navigation.js';
import {hostsSummary, renderHostCards} from './hosts.js';
import {createSessionPickers} from './session-pickers.js';
import {sessionRunning, sessionNeedsInput} from './activity.js';
import {renderSessionGroups} from './sessions.js';
import {createAttachments, checkAttachments, wireAttachments} from './attachments.js';
import {createHistory, isPrepend} from './history.js';
import {createFiles} from './files.js';
import {buildSessionCreation} from './session-create.js';
import {renderContextDetails, wireContextDetails} from './context-usage.js';
const $ = id => document.getElementById(id);
const navigation = createNavigation({get:$, doc:document, media:globalThis.matchMedia?.('(max-width: 768px)'),onChange:()=>scheduleRender()});
const api = new API(document.querySelector('meta[name="ahp-base-path"]').content);
const drafts = new Drafts(), chatViews = new Map();
const agentViews = new Map();
const sessionCatalogs = new Map();
let hosts = [], catalog = null, session = null, chat = null;
let hostID = '', sessionID = '', chatID = '', generation = 0, source = null, authenticated = false, refreshing = false;
let fallbackAfter = 0, renderTimer = null, refreshAgain = false, eventsDisconnected = false;
const contextDetails = wireContextDetails({
  button:$('context-usage'),popup:$('context-popover'),
  getState:()=>({usage:session?.contextUsage,stale:!!session?.stale}),
  openDetails:({usage,stale})=>{
    if ($('dialog').open) return;
    dialog('Session Info',()=>{
      const card = el('div',undefined,'context-details');
      renderContextDetails(card,usage,stale); $('dialog-fields').append(card);
    },null);
  },
});
const sessionPickers = createSessionPickers({
  modelButton:$('session-model'), reasoningButton:$('session-reasoning'), permissionsButton:$('session-permissions'), fields:$('dialog-fields'), openDialog:dialog, command,
  setDraftModel:id=>{drafts.get(key()).modelId=id;render();},
  getState:() => ({draftModel:drafts.get(key()).modelId,config:session?.config, modelState:session?.modelState, scope:scopeKey(hostID,sessionID,chatID), generation, path:sessionPath(),
    ready:authenticated && host()?.status === 'connected' && session?.lifecycle === 'ready' && !session.stale}),
});
const attachmentUI = createAttachments({button:$('attach-file'),filesInput:$('attachment-files'),cameraInput:$('attachment-camera'),pasteTarget:$('draft'),list:$('draft-attachments'),status:$('attachment-status'),fields:$('dialog-fields'),
  openDialog:dialog,closeDialog:()=>$('dialog').close(),getScope:()=>key(),getDraft:scope=>drafts.get(scope),onChange:render});
const historyUI = createHistory({button:$('load-older'),menuButton:$('load-older-menu'),controls:$('history-controls'),status:$('history-status'),getState:()=>historyState(),
  request:(path,cursor)=>api.request(`${path}/history`,'POST',{cursor}),apply:applyHistorySnapshot,onChange:render,
  onReveal:()=>{$('timeline').scrollTop=0;},
  onError:error=>{if(error.status===401)showLogin();else scheduleRefresh();}});
const filesUI = createFiles({button:$('session-files'),changesButton:$('session-changes'),fields:$('dialog-fields'),openDialog:dialog,command,
  request:(path,body,binary=false)=>api.request(path,'POST',body,undefined,binary),
  onError:error=>{if(error.status===401)showLogin();},
  getState:()=>({scope:scopeKey(hostID,sessionID,''),generation,path:sessionPath(),session,
    ready:authenticated && host()?.status==='connected' && !!session && !session.stale})});
let theme = 'system', themeSequence = 0, themeSaving = false;
const validTheme = value => ['system', 'light', 'dark'].includes(value);
function applyTheme(value) {
  theme = value; $('theme').value = value;
  if (value === 'system') delete document.documentElement.dataset.theme;
  else document.documentElement.dataset.theme = value;
}
async function loadTheme() {
  const sequence = ++themeSequence;
  try {
    const settings = await api.request('settings');
    if (sequence !== themeSequence) return;
    if (!validTheme(settings?.theme)) throw new APIError('Invalid theme settings response.');
    applyTheme(settings.theme);
  } catch (error) {
    if (sequence !== themeSequence) return;
    // Older servers have no settings route. Do not mask auth/network/server errors.
    if (error.status === 404 && (!error.code || error.code === 'not_found')) {
      applyTheme('system'); $('theme').disabled = true;
    } else failure(error);
  }
}
async function saveTheme() {
  const select = $('theme');
  if (!authenticated || themeSaving) { select.value = theme; return; }
  const requested = select.value, sequence = ++themeSequence;
  themeSaving = true; select.disabled = true;
  try {
    if (!validTheme(requested)) throw new APIError('Invalid theme selection.');
    const settings = await api.request('settings', 'PUT', {theme:requested});
    if (sequence !== themeSequence) return;
    if (settings?.theme !== requested) throw new APIError('Theme save was not confirmed by the server.');
    applyTheme(settings.theme);
  } catch (error) {
    if (sequence === themeSequence) { select.value = theme; failure(error); }
    else if (error.status === 401) showLogin();
  } finally {
    if (sequence === themeSequence) { themeSaving = false; select.disabled = !authenticated; }
  }
}
// Observation clocks fence HTTP reads that started before newer SSE projections.
let hostsObservation = 0, catalogObservation = 0, sessionObservation = 0, chatObservation = 0;
const operations = new Map(), queueOrders = new Map(), connectionAttempts = new Set();
const key = () => scopeKey(hostID, sessionID, chatID);
const hostPath = () => `hosts/${segment(hostID)}`;
const sessionPath = () => `${hostPath()}/sessions/${segment(sessionID)}`;
const chatPath = () => `${sessionPath()}/chats/${segment(chatID)}`;
function historyState(handle=chatID,snapshot=chat) {
  return {scope:scopeKey(hostID,sessionID,handle),host:hostID,session:sessionID,chat:handle,uri:snapshot?.uri,
    path:`${sessionPath()}/chats/${segment(handle)}`,cursor:snapshot?.turnsNextCursor,generation,
    ready:authenticated && host()?.status==='connected' && !!snapshot && !snapshot.stale};
}
function applyHistorySnapshot(snapshot,state) {
  if(state.generation!==generation)return;
  if(!snapshot || snapshot.hostId!==state.host || snapshot.session!==state.session || snapshot.handle!==state.chat || state.uri && snapshot.uri!==state.uri || snapshot.turns!=null && !Array.isArray(snapshot.turns) || snapshot.stale)throw new Error('Older history response was not a fresh snapshot of the requested chat.');
  if(state.chat===chatID){
    if(!chat || snapshot.revision>=chat.revision){if(isPrepend(chat,snapshot))historyUI.preserve();chatObservation++;chat=snapshot;}
  }else{
    const tree=agentView(),previous=tree.chats.get(snapshot.uri);
    if(previous && snapshot.revision>=previous.revision){if(isPrepend(previous,snapshot))historyUI.preserve();tree.chats.set(snapshot.uri,snapshot);tree.errors.delete(snapshot.uri);}
  }
}
function agentView() {
  const scope = scopeKey(hostID, sessionID, '');
  if (!agentViews.has(scope)) agentViews.set(scope, {chats:new Map(), pending:new Set(), errors:new Map()});
  return agentViews.get(scope);
}
function loadSubagents(root) {
  if (!authenticated || host()?.status !== 'connected' || root.stale) return;
  const tree = agentView(), g = generation, path = sessionPath(), seen = new Set([root.uri]);
  const pending = [root];
  for (let i = 0; i < pending.length; i++) {
    for (const child of subagents(pending[i])) {
      const uri = child.resource;
      if (seen.has(uri)) continue;
      seen.add(uri);
      const cached = tree.chats.get(uri);
      if (cached) pending.push(cached);
      if (tree.pending.has(uri) || tree.errors.has(uri) || cached && !cached.stale) continue;
      const handle = btoa(Array.from(new TextEncoder().encode(uri), byte => String.fromCharCode(byte)).join('')).replaceAll('+','-').replaceAll('/','_').replace(/=+$/,'');
      tree.pending.add(uri);
      api.request(`${path}/chats/${segment(handle)}`).then(snapshot => {
        if (g !== generation) return;
        const latest = tree.chats.get(uri);
        if (!latest || snapshot.revision >= latest.revision) { if(isPrepend(latest,snapshot))historyUI.preserve(); tree.chats.set(uri, snapshot); }
      }).catch(error => {
        if (g === generation) tree.errors.set(uri, error.message);
      }).finally(() => {
        tree.pending.delete(uri);
        if (authenticated && tree === agentView()) scheduleRender();
      });
    }
  }
}
const host = () => hosts.find(h => h.id === hostID);
const actionable = () => authenticated && host()?.status === 'connected' && session?.lifecycle === 'ready' && !session?.stale && !!chat && !chat.stale;
let actionSequence = 0, hostSelection = 0, automaticHostSelection = -1, noticeRevision = 0, hostFeedback = null;
const operationOwners = new Map();
function notice(message) {
  hostFeedback = null; noticeRevision++; setText($('notice'), message);
  setText($('login-notice'), message);
}
function renderHostFeedback() {
  if (hostFeedback) setText($('notice'), hostSummary(hosts.find(h => h.id === hostFeedback.id), catalog));
}
function failure(error) {
  notice(error.message);
  $('status-panel').open = true;
  if (error.status === 401 || !authenticated) showLogin();
}
function showLogin() {
  authenticated = false; source?.close(); source = null;
  themeSequence++; themeSaving = false; $('theme').disabled = true; $('theme').value = theme;
  $('login').hidden = false; $('workspace').hidden = true; $('logout').hidden = true;
  if ($('dialog').open) $('dialog').close();
  navigation.setAuthenticated(false); $('login-token').focus?.({preventScroll:true});
  // Do not clear drafts or send upstream cancellation on logout/session expiry.
}
async function authenticate() {
  const auth = await api.request('auth'); api.csrf = auth.csrfToken || ''; authenticated = true;
  $('login').hidden = true; $('workspace').hidden = false; $('logout').hidden = false;
  navigation.setAuthenticated(true);
  notice(`Signed in${auth.principal ? ' — ' + (typeof auth.principal === 'string' ? auth.principal : 'authorized operator') : ''}`);
  themeSaving = false; $('theme').disabled = false;
  openEvents(); await Promise.all([loadTheme(), refresh()]);
}
function options(select, items, chosen) {
  keyed(select, items, i => i.value, () => el('option'), (node, item) => { node.value = item.value; setText(node, item.label); });
  select.value = chosen;
}
function saveView() {
  if (!chatID) return;
  const d = drafts.get(key()); d.text = $('draft').value; d.mode = $('mode').value;
  chatViews.set(key(), {nodes: Array.from($('turns').children), keys:$('turns')._keys, scroll:$('timeline').scrollTop});
}
function switchScope(h, s = '', c = '', reason = '') {
  if (h !== hostID) {
    hostSelection++;
    automaticHostSelection = reason === 'first-host' ? hostSelection : -1;
    if (hostFeedback && hostFeedback.id !== h) notice('Request completed. Host state unavailable; refresh to reconcile.');
  }
  saveView(); hostID = h; sessionID = s; chatID = c; generation++;
  session = null; chat = null;
  const view = chatViews.get(key());
  $('turns').replaceChildren(...(view?.nodes || [])); $('turns')._keys = view?.keys || new Map();
  $('timeline').scrollTop = view?.scroll || 0;
  const draft = drafts.get(key()); $('draft').value = draft.text; $('mode').value = draft.mode;
  render(); scheduleRefresh();
}
function selectHost(id) {
  if (id === hostID) return;
  catalog = null;
  switchScope(id);
}
function selectSession(host, handle) {
  if (host !== hostID) catalog = sessionCatalogs.get(host) || null;
  switchScope(host,handle); navigation.selected();
}
function restoreChat(c) {
  saveView(); chatID = c; generation++; chat = null;
  const view = chatViews.get(key()); $('turns').replaceChildren(...(view?.nodes || [])); $('turns')._keys = view?.keys || new Map(); $('timeline').scrollTop = view?.scroll || 0;
  const d = drafts.get(key()); $('draft').value = d.text; $('mode').value = d.mode;
}
function markStale(allCatalogs = false) {
  if (catalog) { catalog = {...catalog, stale:true}; sessionCatalogs.set(catalog.hostId,catalog); }
  if (allCatalogs) for (const [id,value] of sessionCatalogs) sessionCatalogs.set(id,{...value,stale:true});
  if (session) session = {...session, stale:true};
  if (chat) chat = {...chat, stale:true};
  for (const tree of agentViews.values()) {
    tree.errors.clear();
    for (const [uri, value] of tree.chats) tree.chats.set(uri, {...value, stale:true});
  }
}
function observeHost(previous, next) {
  if (next && previous && (previous.generation !== next.generation || next.status !== 'connected')) {
    const cached = sessionCatalogs.get(next.id);
    if (cached) sessionCatalogs.set(next.id,{...cached,stale:true});
  }
  if (next?.id !== hostID || (previous?.status === next.status && previous?.generation === next.generation)) return;
  // Keep the complete scope and DOM, but invalidate reads from the old connection.
  generation++; markStale();
  if (next.status === 'connected') scheduleRefresh();
}
function acceptCatalog(state) {
  sessionCatalogs.set(state.hostId,state);
  if (state.hostId !== hostID) return;
  const previous = catalog; catalog = state;
  if (sessionID && !state.stale && host()?.status === 'connected' && !state.sessions.some(s => s.handle === sessionID)) switchScope(hostID);
  // Only meaningful catalog recovery transitions subscribe again, not duplicate
  // read-generated catalog events or session/chat streaming tokens.
  else if (sessionID && host()?.status === 'connected' && !state.stale &&
    (previous?.stale || !previous?.sessions?.some(s => s.handle === sessionID))) scheduleRefresh();
}
async function refresh() {
  if (!authenticated) return;
  if (refreshing) { refreshAgain = true; return; }
  refreshing = true; const g = generation, initialSession = sessionObservation, initialChat = chatObservation;
  try {
    const hv = hostsObservation, list = await api.request('hosts'); if (g !== generation) return;
    if (hv === hostsObservation) {
      const previous = host(); hosts = Array.isArray(list) ? list : list?.hosts || [];
      observeHost(previous, host());
      if (g !== generation) { render(); return; }
      if (hostID && !host()) { switchScope(''); return; }
    }
    if (!hostID && hosts.length) { switchScope(hosts[0].id, '', '', 'first-host'); return; }
    if (!hostID) { render(); return; }
    const cv = catalogObservation, cat = await api.request(`${hostPath()}/sessions`); if (g !== generation) return;
    if (cv === catalogObservation) acceptCatalog(cat);
    if (g !== generation) return;
    // A stale/missing catalog is not proof that the selected session was removed.
    // Selected GETs are required to resubscribe even when the catalog is cached.
    if (sessionID && host()?.status === 'connected') {
      const sv = sessionObservation, snap = await api.request(sessionPath()); if (g !== generation) return;
      if (sv === sessionObservation && (!session || snap.revision >= session.revision)) session = snap;
      if (session && !session.stale && !session.chats?.some(c => c.handle === chatID)) {
        const next = session.defaultChat || session.chats?.[0]?.handle || '';
        if (next !== chatID) { restoreChat(next); render(); scheduleRefresh(); return; }
      }
      if (chatID) {
        const v = chatObservation, snap = await api.request(chatPath()); if (g !== generation) return;
        if (v === chatObservation && (!chat || snap.revision >= chat.revision)) chat = snap;
      }
    }
    render();
  } catch (err) {
    if (g === generation) {
      if (chat && initialChat === chatObservation) chat = {...chat, stale:true};
      if (session && initialSession === sessionObservation) session = {...session, stale:true};
      render(); failure(err);
    }
  } finally {
    refreshing = false; fallbackAfter = Date.now() + 1000;
    if (refreshAgain) { refreshAgain = false; scheduleRefresh(); }
  }
}
const scheduleRefresh = coalesce(refresh, 150);
function scheduleRender() { if (renderTimer === null) renderTimer = setTimeout(() => { renderTimer = null; render(); }, 50); }
function applyEvent(kind, payload, reset = false) {
  if (Array.isArray(payload)) { for (const entry of payload) applyEvent(entry.kind, entry.data, reset); return; }
  if (payload?.kind && payload.data !== undefined) { applyEvent(payload.kind, payload.data, reset); return; }
  const state = payload?.state && typeof payload.state === 'object' ? payload.state : payload;
  if (!state || typeof state !== 'object') return;
  if (kind === 'host.updated' && state.id) {
    hostsObservation++;
    const index = hosts.findIndex(h => h.id === state.id), previous = hosts[index];
    if (index < 0) hosts.push(state); else hosts[index] = state;
    observeHost(previous, state); scheduleRender();
  } else if (kind === 'catalog.updated') {
    if (state.hostId && Array.isArray(state.sessions)) {
      if (state.hostId === hostID) catalogObservation++;
      acceptCatalog(state); scheduleRender();
    }
  } else if (kind === 'session.updated') {
    if (state.hostId === hostID && state.handle === sessionID && (reset || !session || state.revision >= session.revision)) {
      sessionObservation++; session = state; scheduleRender();
    }
  } else if (kind === 'chat.updated') {
    if (state.hostId === hostID && state.session === sessionID && state.handle === chatID && (reset || !chat || state.revision >= chat.revision)) {
      if(isPrepend(chat,state))historyUI.preserve();
      chatObservation++; chat = state; scheduleRender();
    } else if (state.hostId === hostID && state.session === sessionID) {
      const tree = agentView(), previous = tree.chats.get(state.uri);
      if ((previous || tree.pending.has(state.uri)) && (reset || !previous || state.revision >= previous.revision)) {
        if(isPrepend(previous,state))historyUI.preserve();
        tree.chats.set(state.uri, state); tree.errors.delete(state.uri); scheduleRender();
      }
    }
  } else if (kind === 'operation.updated' && state.id) showOperation(state);
  else if (!refreshing && Date.now() > fallbackAfter) scheduleRefresh();
}
function openEvents() {
  source?.close(); source = new EventSource(api.url('events'), {withCredentials:true});
  let disconnectedNoticeRevision = -1;
  const receive = event => {
    try { applyEvent(event.type, JSON.parse(event.data)); }
    catch { if (!refreshing && Date.now() > fallbackAfter) scheduleRefresh(); }
  };
  for (const kind of ['host.updated','host.removed','catalog.updated','session.updated','session.removed','chat.updated','operation.updated']) source.addEventListener(kind, receive);
  source.addEventListener('reset', event => {
    // Reset can be an authorized array of cached events, not a chat snapshot.
    generation++; markStale(true);
    try { applyEvent('reset', JSON.parse(event.data), true); } catch { /* Refetch below. */ }
    scheduleRefresh(); scheduleRender();
  });
  source.onmessage = receive;
  source.onerror = () => {
    eventsDisconnected = true; generation++; markStale(true); render();
    notice('Live updates disconnected; state is stale. Reconnecting without cancelling upstream turns.');
    disconnectedNoticeRevision = noticeRevision;
  };
  source.onopen = () => {
    eventsDisconnected = false;
    if (disconnectedNoticeRevision === noticeRevision) notice('');
    disconnectedNoticeRevision = -1;
    scheduleRender(); scheduleRefresh();
  };
}
function showOperation(op, announce = false) {
  const previous = operations.get(op.id);
  // A late HTTP acceptance/poll must not overwrite an already terminal SSE outcome.
  if (['confirmed','failed'].includes(previous?.state) && ['pending','unknown'].includes(op.state)) op = previous;
  operations.set(op.id, op);
  if (op.state === 'failed' && previous?.state !== op.state) scheduleRender();
  for (const [scope, order] of queueOrders) {
    if (order.operationID === op.id && ['confirmed','failed'].includes(op.state)) {
      queueOrders.delete(scope); scheduleRender();
    }
  }
  if (operations.size > 256) for (const [id, entry] of operations) { if (['confirmed','failed'].includes(entry.state)) { operations.delete(id); operationOwners.delete(id); break; } }
  if (drafts.outcome(op) === key()) { $('draft').value = drafts.get(key()).text; scheduleRender(); }
  const owner = operationOwners.get(op.id);
  if ((!owner || owner()) && (announce || previous?.state !== op.state || previous?.errorCode !== op.errorCode)) {
    notice(`Operation ${op.id}: ${op.state}${op.errorCode ? ' (' + op.errorCode + ')' : ''}${op.state === 'unknown' ? ' — outcome unresolved; reconcile before retrying.' : ''}`);
    if (['failed','unknown'].includes(op.state)) $('status-panel').open = true;
  }
}
async function command(path, method = 'POST', body = {}) {
  const sequence = ++actionSequence, selection = hostSelection, initialHostID = hostID, scope = key(), revision = noticeRevision;
  const hostAction = path === 'hosts' || /^hosts\/[^/]+(?:\/(?:connect|disconnect))?$/.test(path);
  // Registration may race refresh's first-host selection after an SSE update.
  // Allow only that single automatic transition to the requested host, never an
  // intentional selection (even to the same host) or a switch away and back.
  const current = () => sequence === actionSequence &&
    (selection === hostSelection || (path === 'hosts' && method === 'POST' && !initialHostID &&
      hostSelection === selection + 1 && automaticHostSelection === hostSelection && hostID === body.id)) &&
    (hostAction || scope === key());
  const observation = hostsObservation;
  try {
    const result = await api.request(path, method, body), op = operationDTO(result);
    if (op) {
      operationOwners.set(op.id, current); showOperation(op, current());
    } else if (current() && revision === noticeRevision) {
      if (hostAction && method === 'DELETE') notice('Host removed. Request completed.');
      else if (hostAction) {
        const id = path === 'hosts' ? result?.id || body.id : decodeURIComponent(path.split('/')[1]);
        // A registration/update DTO is authoritative only if no newer host SSE
        // observation arrived while the write was in flight. 204 is never state.
        if (result?.id === id && typeof result.status === 'string' && observation === hostsObservation) {
          const previous = hosts.find(h => h.id === id), index = hosts.findIndex(h => h.id === id);
          hostsObservation++;
          if (index < 0) hosts.push(result); else hosts[index] = result;
          observeHost(previous, result);
        }
        hostFeedback = {id}; renderHostFeedback(); render();
      } else notice('Request completed.');
    }
    return result;
  } catch (err) { if (current()) failure(err); else if (err.status === 401) showLogin(); throw err; }
  finally { scheduleRefresh(); }
}
function reorderableQueued() {
  return (chat?.queuedMessages || []).filter(p => (p.kind == null || p.kind === 'queued') && p.id !== chat?.steeringMessage?.id);
}
async function moveQueued(id, direction) {
  const scope = key(), path = chatPath(), ids = reorderableQueued().map(p => p.id);
  const index = ids.indexOf(id), target = index + direction;
  if (!actionable() || queueOrders.has(scope) || index < 0 || target < 0 || target >= ids.length) return;
  [ids[index], ids[target]] = [ids[target], ids[index]];
  const order = {ids, operationID:null, awaiting:false};
  queueOrders.set(scope, order); render();
  try {
    const result = await command(`${path}/queue/order`, 'PUT', {order:ids});
    const op = operationDTO(result);
    order.operationID = op?.id || null; order.awaiting = true;
    // An SSE outcome may have arrived before the HTTP response supplied its ID.
    const outcome = operations.get(order.operationID) || op;
    if (['confirmed','failed'].includes(outcome?.state)) queueOrders.delete(scope);
  } catch (err) {
    // Definite rejection permits another attempt; ambiguous delivery needs reconciliation.
    if (err.status >= 400 && err.status < 500 && err.status !== 408) queueOrders.delete(scope);
    else { order.awaiting = true; scheduleRefresh(); }
  } finally { render(); }
}
function render() {
  filesUI.render();
  const pane = $('timeline'), turns = $('turns');
  const historyAnchor = historyUI.beforeRender(pane,turns,chat);
  const nearBottom = pane.scrollHeight - pane.scrollTop - pane.clientHeight < 100;
  options($('hosts'), hosts.map(h => ({value:h.id, label:h.label || h.id})), hostID);
  setText($('hosts-summary'), hostsSummary(hosts));
  renderHostCards($('host-cards'), hosts, catalog, hostID, {selectHost, createSession});
  setText($('host-status'), host() ? hostSummary(host(), catalog) : 'No host selected');
  $('status-panel').setAttribute('data-disconnected',String(eventsDisconnected || !!host() && host().status !== 'connected'));
  renderHostFeedback();
  for (const id of ['edit-host','connect','disconnect','delete-host']) $(id).disabled = !host();
  for (const action of ['connect','disconnect']) {
    const busy = connectionAttempts.has(scopeKey(hostID, action, ''));
    $(action).disabled = !host() || busy; $(action).setAttribute('aria-busy', String(busy));
  }
  $('new-session').disabled = host()?.status !== 'connected';
  renderSessionGroups($('sessions'), catalog?.hostId === hostID ? catalog.sessions || [] : [], {
    hostID, selected:sessionID,
    selectSession:handle => selectSession(hostID,handle),
    onDisclosureChange:scheduleRender,
    needsInput:s => !eventsDisconnected && host()?.status === 'connected' && !catalog.stale && s.handle !== sessionID && sessionNeedsInput(s),
    isRunning:s => {
      const selected = s.handle === sessionID;
      return host()?.status === 'connected' && !catalog.stale && sessionRunning(s,selected ? session : null,selected ? chat : null,selected ? agentView().chats : null);
    },
  });
  const attention = [];
  if (authenticated && !eventsDisconnected) for (const h of hosts) {
    const cached = sessionCatalogs.get(h.id);
    if (h.status !== 'connected' || !cached || cached.stale) continue;
    for (const item of cached.sessions) {
      if (!sessionNeedsInput(item) || h.id === hostID && item.handle === sessionID) continue;
      const visible = h.id === hostID && !$('sidebar').hidden && Array.from($('sessions').children)
        .some(group => group.open && Array.from(group.list.children).some(button => button.handle === item.handle));
      if (!visible) attention.push({host:h.id,session:item.handle,title:item.title || item.uri});
    }
  }
  keyed($('session-attention'),attention,item=>scopeKey(item.host,item.session,''),()=> {
    const button = el('button'); button.type = 'button'; return button;
  },(button,item)=>{
    setText(button,`${item.title} needs input — Open session`);
    button.onclick=()=>selectSession(item.host,item.session);
  });
  $('session-attention').hidden = attention.length === 0;
  setText($('session-title'), session?.title || (sessionID ? 'Loading session…' : 'Select a session'));
  const selectedChat = session?.chats?.find(c => c.handle === chatID);
  const chatTitle = chat?.title || selectedChat?.title || '';
  setText($('chat-title'), `${chatTitle}${session?.provider ? ' · Agent: '+session.provider : ''}`); $('chat-title').hidden = !chatTitle && !session?.provider;
  const contextUsage = session?.contextUsage;
  const contextStale = !!session?.stale;
  const contextLabel = contextUsageLabel(contextUsage);
  setText($('context-usage'), contextUsageLabel(contextUsage, true) || '—');
  $('context-usage').setAttribute('aria-label', `${contextLabel || 'Context unavailable'}${contextUsage?.measurement === 'lastModelRequest' ? ' · last model request' : ''}${contextStale ? ' · stale' : ''}`);
  $('context-usage').setAttribute('data-stale', String(contextStale));
  $('context-usage').hidden = !contextLabel && session?.provider !== 'copilot';
  contextDetails.update();
  setText($('session-status'), session ? `${session.provider ? session.provider+' — ' : ''}${session.lifecycle} — status ${session.status}${session.stale ? ' — stale' : ''}` : '');
  options($('chats'), (session?.chats || []).map(c => ({value:c.handle, label:c.title || c.uri})), chatID);
  const ready = authenticated && host()?.status === 'connected' && session?.lifecycle === 'ready' && !session.stale;
  $('patch-session').disabled = !ready; $('dispose-session').disabled = !ready;
  sessionPickers.render();
  historyUI.render();
  const allowed = actionable(), draft = drafts.get(key());
  $('draft').disabled = !chatID; $('mode').disabled = !chatID;
  $('recover-draft').hidden = !draft.failedText?.length;
  attachmentUI.render(authenticated && !!chatID);
  for(const option of $('mode').options || [])if(option.value==='steer')option.disabled=session?.provider==='copilot';
  $('send').disabled = session?.provider==='copilot' && draft.mode==='steer' || !allowed || draft.busy || attachmentUI.busy() || (!draft.text.trim() && !draft.attachments.length) || ($('mode').value === 'send' && !!chat?.activeTurn) || ($('mode').value === 'steer' && !chat?.activeTurn);
  const resumable = resumableTurn(chat);
  $('cancel').hidden = !chat?.activeTurn; $('cancel').disabled = !allowed || !chat?.activeTurn;
  $('resume').hidden = !resumable; $('resume').disabled = !allowed || !resumable;
  $('completions').disabled = !allowed;
  const path = chatPath();
  if (chat) {
    loadSubagents(chat);
    const tree = agentView();
    renderTimeline(turns, chat, {actionable:allowed, subagentChats:tree.chats, subagentErrors:tree.errors,
      operationState:id=>operations.get(id)?.state,
      openAttachment,
      loadHistory:(snapshot,container)=>historyUI.load(historyState(snapshot.handle,snapshot),container),
      historyBusy:handle=>historyUI.busy(scopeKey(hostID,sessionID,handle)),
      historyError:handle=>historyUI.error(scopeKey(hostID,sessionID,handle)),
      attachmentURL:(turn,index,handle) => api.url(`${sessionPath()}/chats/${segment(handle || chatID)}/turns/${segment(turn)}/attachments/${index}/file`),
      loadAttachment:(turn,index,handle) => api.request(`${sessionPath()}/chats/${segment(handle || chatID)}/turns/${segment(turn)}/attachments/${index}`),
      loadToolContent:(turn,tool,index,handle) => api.request(`${sessionPath()}/chats/${segment(handle || chatID)}/turns/${segment(turn)}/tools/${segment(tool)}/content/${index}`),
      command:(suffix, method, body) => command(`${path}/${suffix}`, method, body)});
  }
  else for (const button of turns.querySelectorAll('button,input,select')) button.disabled = true;
  const queued = chat?.queuedMessages || [], reorderable = reorderableQueued(), order = queueOrders.get(key());
  // Without an operation DTO, only a fresh authoritative matching queue resolves acceptance.
  if (order?.awaiting && !order.operationID && !chat?.stale && reorderable.length === order.ids.length && reorderable.every((p,i) => p.id === order.ids[i])) queueOrders.delete(key());
  const ordering = queueOrders.has(key());
  const pending = [...queued]; if (chat?.steeringMessage && !pending.some(p => p.id === chat.steeringMessage.id)) pending.push(chat.steeringMessage);
  $('queue-panel').hidden = !pending.length;
  setText($('queue-summary'), `Pending messages (${pending.length})`);
  keyed($('queue'), pending, p => p.id, () => {
    const row = el('div', undefined, 'actions'); row.text = el('span');
    row.upButton = el('button','Move up'); row.downButton = el('button','Move down'); row.removeButton = el('button','Remove upstream');
    for (const button of [row.upButton,row.downButton,row.removeButton]) button.type = 'button';
    row.append(row.text,row.upButton,row.downButton,row.removeButton); return row;
  }, (row,p) => {
    const files = (p.message?.attachments || []).map(file => file.label || 'Attached file').join(', ');
    setText(row.text, `${p.kind || (p.id === chat?.steeringMessage?.id ? 'steering' : 'queued')}: ${p.message?.text || ''}${files ? ' — '+files : ''}`);
    const index = reorderable.findIndex(q => q.id === p.id), removable = queued.some(q => q.id === p.id);
    row.upButton.hidden = row.downButton.hidden = index < 0;
    row.upButton.disabled = !allowed || ordering || index <= 0;
    row.downButton.disabled = !allowed || ordering || index < 0 || index >= reorderable.length - 1;
    row.upButton.onclick = () => moveQueued(p.id, -1);
    row.downButton.onclick = () => moveQueued(p.id, 1);
    row.removeButton.disabled = !allowed || ordering || !removable;
    setText(row.removeButton, removable ? 'Remove upstream' : 'Steering removal unavailable');
    row.removeButton.onclick = () => { if (!row.removeButton.disabled) return command(`${path}/queue/${segment(p.id)}`, 'DELETE').catch(() => {}); };
  });
  // Follow after all in-flow content (including the pending queue) is updated.
  const anchored = historyUI.afterRender(historyAnchor);
  if (!anchored && nearBottom) pane.scrollTop = pane.scrollHeight;
  $('latest').hidden = pane.scrollHeight-pane.scrollTop-pane.clientHeight<100;
}
$('hosts').onchange = () => selectHost($('hosts').value);
$('chats').onchange = () => { restoreChat($('chats').value); render(); scheduleRefresh(); navigation.selected(); };
$('draft').oninput = () => { drafts.get(key()).text = $('draft').value; render(); };
$('draft').onkeydown = event => {
  if (event.key !== 'Enter' || event.shiftKey || event.isComposing || event.keyCode === 229) return;
  event.preventDefault();
  if (!event.repeat && !$('send').disabled) return $('composer').requestSubmit($('send'));
};
$('mode').onchange = () => { drafts.get(key()).mode = $('mode').value; render(); };
$('composer').onsubmit = async event => {
  event.preventDefault(); if ($('send').disabled) return;
  const selectedKey = key(), d = drafts.get(selectedKey), text = d.text, path = chatPath(), attachments = [...d.attachments];
  try { checkAttachments(attachments); if(d.modelId && (!session?.modelState?.canSelectPerTurn || !session.modelState.models?.some(m=>m.id===d.modelId)))throw new Error('The selected turn model is no longer advertised. Reopen the model picker.'); } catch(error) { failure(error); return; }
  d.busy = true; render();
  try {
    const result = await command(`${path}/messages`, 'POST', {text, mode:d.mode,...(d.modelId ? {model:{id:d.modelId}} : {}),...(attachments.length ? {attachments:wireAttachments(attachments)} : {})}), op = result?.operation || result;
    drafts.accepted(selectedKey, text, op, attachments);
    if (op?.id && operations.has(op.id)) drafts.outcome(operations.get(op.id));
    if (key() === selectedKey) $('draft').value = d.text;
  }
  catch { /* Preserve draft on failed or ambiguous delivery. Never retry automatically. */ }
  finally { d.busy = false; render(); }
};
$('recover-draft').onclick = () => {
  const d = drafts.get(key()); if (!d.failedText?.length) return;
  d.text = [d.text, ...d.failedText].filter(Boolean).join('\n\n'); d.failedText = []; $('draft').value = d.text; render();
};
$('cancel').onclick = () => { if (chat?.activeTurn && actionable()) command(`${chatPath()}/turns/${segment(chat.activeTurn.id)}/cancel`).catch(() => {}); };
$('resume').onclick = () => { const id = resumableTurn(chat); if (id && actionable()) command(`${chatPath()}/turns/${segment(id)}/resume`).catch(() => {}); };
$('latest').onclick = () => { $('timeline').scrollTop = $('timeline').scrollHeight; $('latest').hidden = true; };
$('timeline').onscroll = () => { $('latest').hidden = $('timeline').scrollHeight - $('timeline').scrollTop - $('timeline').clientHeight < 100; };
$('refresh').onclick = scheduleRefresh;
$('login-form').onsubmit = async event => { event.preventDefault(); const token = $('login-token').value; $('login-token').value = ''; try { await api.request('login','POST',{token}); await authenticate(); } catch(err) { failure(err); } };
$('logout').onclick = async () => { try { await api.request('logout','POST',{}); api.csrf = ''; showLogin(); notice('Signed out. Upstream turns continue; private drafts remain in this tab.'); } catch(err) { failure(err); } };
$('theme').disabled = true;
$('theme').onchange = saveTheme;

// Native modal dialogs provide keyboard focus containment; restore opener on close.
let dialogAction = null, opener = null;
function field(label, value = '', type = 'text') {
  const node = el('label', label), input = el(type === 'textarea' ? 'textarea' : 'input');
  if (type !== 'textarea') input.type = type;
  if (type === 'checkbox') input.checked = !!value; else input.value = value;
  node.append(input); $('dialog-fields').append(node); return input;
}
function dialog(title, build, action, labels = {}) {
  setText($('dialog-close'),labels.cancel || 'Close'); setText($('dialog-submit'),labels.apply || 'Submit');
  $('dialog-submit').disabled = labels.applyDisabled === true;
  opener = document.activeElement; $('dialog-fields').replaceChildren(); setText($('dialog-title'),title); setText($('dialog-error'),''); $('dialog-submit').hidden = !action;
  const values = build(); dialogAction = action ? () => action(values) : null; $('dialog').showModal();
}
function openAttachment(preview,label,fileURL) {
  if ($('dialog').open) return;
  dialog(label,()=>{
    let view;
    if (preview.kind==='image') {
      view=el('img',undefined,'attachment-preview-image');view.src=preview.dataURL;view.alt=label;view.referrerPolicy='no-referrer';
    } else if (preview.kind==='audio') {
      view=el('audio',undefined,'attachment-preview-audio');view.src=preview.dataURL;view.controls=true;view.preload='none';view.setAttribute('aria-label',label);
    } else view=el('pre',preview.text || '', 'attachment-preview-text');
    $('dialog-fields').append(view);
    if(fileURL){const download=el('a','Download file');download.href=fileURL+'?download=1';download.download=label;download.rel='noopener noreferrer';$('dialog-fields').append(download);}
  },null);
}
$('dialog-close').onclick = () => $('dialog').close();
$('dialog').onclose = () => { $('dialog-fields').replaceChildren(); dialogAction = null; if (authenticated && opener?.isConnected && !opener.closest?.('[hidden], [inert]')) opener.focus(); };
$('dialog-form').onsubmit = async event => {
  event.preventDefault(); if (!dialogAction || $('dialog-submit').disabled) return;
  $('dialog-submit').disabled = true;
  try { if (await dialogAction() !== false) $('dialog').close(); } catch(err) { setText($('dialog-error'),err.message); }
  finally { $('dialog-submit').disabled = false; }
};
function jsonObject(input) { const value = JSON.parse(input.value || '{}'); if (!value || Array.isArray(value) || typeof value !== 'object') throw new Error('Configuration must be a JSON object'); return value; }
function hostDialog(edit) {
  const original = edit ? host() : null; if (edit && !original) return;
  const path = original ? `hosts/${segment(original.id)}` : 'hosts';
  dialog(edit ? 'Edit host — credentials never returned' : 'Register host', () => {
    const id = field('Host ID', original?.id || ''), label = field('Label', original?.label || ''), endpoint = field('WebSocket endpoint (ws:// or wss://)', original?.endpoint || ''), token = field('Replacement upstream token (blank preserves saved token)', '', 'password'), clear = field('Explicitly clear saved credential', false, 'checkbox'), enabled = field('Enabled', original?.enabled ?? true, 'checkbox'); id.disabled = edit; id.required = true; endpoint.required = true;
    return {id,label,endpoint,token,clear,enabled};
  }, async v => {
    const body = {id:v.id.value,label:v.label.value,endpoint:v.endpoint.value,enabled:v.enabled.checked};
    if (v.token.value && v.clear.checked) throw new Error('Choose replacement or clear, not both');
    if (v.token.value) body.token = v.token.value; if (v.clear.checked) body.clearCredential = true;
    await command(path, edit ? 'PUT' : 'POST', body); v.token.value = '';
  });
}
$('add-host').onclick = () => hostDialog(false); $('edit-host').onclick = () => hostDialog(true);
async function connectionCommand(action) {
  const attempt = scopeKey(hostID, action, ''), path = `${hostPath()}/${action}`;
  if (!host() || connectionAttempts.has(attempt)) return;
  connectionAttempts.add(attempt); render();
  try { await command(path); } catch { /* Reconcile even after rejection/ambiguous delivery. */ }
  finally { connectionAttempts.delete(attempt); render(); }
}
$('connect').onclick = () => connectionCommand('connect');
$('disconnect').onclick = () => connectionCommand('disconnect');
function confirmDialog(title, description, path, method) {
  dialog(title, () => { $('dialog-fields').append(el('p',description)); return field('I confirm this action',false,'checkbox'); }, async checkbox => { if (!checkbox.checked) throw new Error('Confirmation is required'); await command(path,method); });
}
$('delete-host').onclick = () => confirmDialog('Remove local host', 'Disconnect and remove this registration only. Remote sessions and turns are not disposed or cancelled.', hostPath(),'DELETE');
$('dispose-session').onclick = () => confirmDialog('Dispose remote session', 'This is a destructive upstream operation on the selected session, distinct from local disconnect.', sessionPath(),'DELETE');
function createSession(id) {
  if (!authenticated || hosts.find(h => h.id === id)?.status !== 'connected') return;
  selectHost(id);
  // Capture the clicked card's target for resolve AND submit. Later selection
  // changes or SSE refreshes must not retarget an already-open modal.
  const path = `hosts/${segment(id)}`;
  dialog('Create a dedicated new session', () => buildSessionCreation({fields:$('dialog-fields'),field,jsonObject,path,hostID:id,
    getHost:()=>hosts.find(h=>h.id===id),request:(...args)=>api.request(...args),command,
    onError:error=>{if(error.status===401)showLogin();}}), v=>v.submit());
}
$('new-session').onclick = () => createSession(hostID);
$('patch-session').onclick = () => {
  const snapshot = session, path = sessionPath();
  dialog('Patch remote session', () => {
    $('dialog-fields').append(el('p','Only explicitly selected changes are submitted. Unsupported or immutable values are rejected by the service.'),el('pre',JSON.stringify(snapshot.config?.schema || 'Configuration schema unavailable',null,2)));
    return {rename:field('Change title',false,'checkbox'),title:field('Title',snapshot.title),archive:field('Change archived state',false,'checkbox'),archived:field('Archived',(snapshot.status & 64) !== 0,'checkbox'),configure:field('Change configuration',false,'checkbox'),config:field('Changed configuration values only (JSON object)','{}','textarea')};
  }, async v => { const body = {}; if (v.rename.checked) body.title = v.title.value; if (v.archive.checked) body.archived = v.archived.checked; if (v.configure.checked) body.config = jsonObject(v.config); if (!Object.keys(body).length) throw new Error('Select a change'); await command(path,'PATCH',body); });
};
$('completions').onclick = () => {
  const text = $('draft').value, offset = $('draft').selectionStart, path = chatPath();
  dialog('Explicit remote completion request', () => { $('dialog-fields').append(el('p','This transmits the partial draft to the upstream host. Results are displayed only; no draft is replaced automatically.')); return field('I consent to transmitting this draft',false,'checkbox'); }, async consent => {
    if (!consent.checked) throw new Error('Consent is required');
    const result = await api.request(`${path}/completions`,'POST',{text,offset});
    $('dialog-fields').append(el('pre',JSON.stringify(result,null,2)));
    $('dialog-submit').hidden = true;
    return false;
  });
};
setInterval(async () => {
  if (!authenticated) return;
  for (const [id,op] of operations) if (op.state === 'pending' || op.state === 'unknown') {
    try { showOperation(await api.request(`operations/${segment(id)}`)); } catch(err) { failure(err); }
  }
}, 3000);
// Bounded reconciliation also covers unknown SSE event names and absent notifications.
setInterval(scheduleRefresh, 20000);
setInterval(() => updateRunningTimes($('turns')), 1000);
authenticate().catch(failure);
