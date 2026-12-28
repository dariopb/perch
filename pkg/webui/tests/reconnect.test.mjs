import test from 'node:test';
import assert from 'node:assert/strict';
import {readFile} from 'node:fs/promises';
import {webcrypto} from 'node:crypto';
import {operationDTO, hostSummary} from '../static/js/core.js';

test('feedback helpers distinguish operations from hosts and count only matching catalogs', () => {
  for (const state of ['pending','confirmed','failed','unknown']) {
    const op={id:'op',state}; assert.equal(operationDTO(op),op); assert.equal(operationDTO({operation:op}),op);
  }
  for (const result of [null,{}, {id:'host',status:'connecting'}, {id:'host',state:'ready'}, {operation:{state:'pending'}}])
    assert.equal(operationDTO(result),null);
  const host={id:'host',status:'connected'};
  assert.equal(hostSummary(host,{hostId:'other',stale:false,sessions:[{}]}),'connected — catalog unavailable');
  assert.equal(hostSummary(host,{hostId:'host',stale:false,sessions:[]}),'connected — session_count: 0 — catalog fresh');
  assert.equal(hostSummary(host,{hostId:'host',stale:true,sessions:[{}]}),'connected — session_count: 1 — catalog stale');
  assert.match(hostSummary(null,null),/state unavailable/);
});

class Node {
  constructor(tag) { this.tagName=tag; this.children=[]; this.parentNode=null; this.textContent=''; this.value=''; this.attrs={}; this.disabled=false; this.hidden=false; this.scrollTop=0; this.scrollHeight=1000; this.clientHeight=400; this.dataset={}; this.isConnected=true; }
  append(...nodes) { for (const n of nodes) this.insertBefore(n,null); }
  insertBefore(n,before) { n.remove(); this.children.splice(before ? this.children.indexOf(before) : this.children.length,0,n); n.parentNode=this; }
  remove() { if (this.parentNode) { const c=this.parentNode.children; c.splice(c.indexOf(this),1); this.parentNode=null; } }
  replaceChildren(...nodes) { for (const n of [...this.children]) n.remove(); this.append(...nodes); }
  setAttribute(k,v) { this.attrs[k]=v; }
  addEventListener() {} focus() {}
  showModal() { this.open=true; } close() { this.open=false; this.onclose?.(); }
  querySelectorAll(tags) { return this.children.flatMap(n => [...(tags.split(',').includes(n.tagName) ? [n] : []), ...n.querySelectorAll(tags)]); }
  set innerHTML(_) { throw Error('unsafe HTML'); }
}
const deferred = () => { let resolve; const promise=new Promise(r => { resolve=r; }); return {promise,resolve}; };
// Virtual clock plus explicit HTTP barriers: no sleeps, network or 20-second poll.
const settle = async () => { for (let i=0;i<40;i++) await Promise.resolve(); };
test('explicit reconnect recovers selected subscriptions and fences delayed HTTP without losing local UI', async () => {
  const html=await readFile(new URL('../templates/shell.html',import.meta.url),'utf8');
  const nodes=Object.fromEntries([...html.matchAll(/id="([^"]+)"/g)].map(m => [m[1],new Node('div')]));
  nodes.mode.value='send';
  const originals={document:globalThis.document,crypto:globalThis.crypto,location:globalThis.location,fetch:globalThis.fetch,EventSource:globalThis.EventSource,setTimeout:globalThis.setTimeout,clearTimeout:globalThis.clearTimeout,setInterval:globalThis.setInterval,now:Date.now};
  let now=0, nextTimer=0; const timers=new Map(), intervals=[];
  globalThis.setTimeout=(fn,ms=0) => { const id=++nextTimer; timers.set(id,{fn,at:now+ms}); return id; };
  globalThis.clearTimeout=id => timers.delete(id);
  globalThis.setInterval=fn => { intervals.push(fn); return 0; };
  Date.now=() => now;
  const advance=async ms => {
    await settle(); const end=now+ms;
    for (;;) {
      const due=[...timers].filter(([,t]) => t.at<=end).sort((a,b) => a[1].at-b[1].at)[0];
      if (!due) break;
      now=due[1].at; timers.delete(due[0]); due[1].fn(); await settle();
    }
    now=end; await settle();
  };
  globalThis.document={getElementById:id => nodes[id],querySelector:() => ({content:'/bridge/ahp/'}),createElement:tag => new Node(tag),documentElement:new Node('html')};
  globalThis.crypto=webcrypto; globalThis.location={origin:'http://localhost'};
  let upstreamHost={id:'host',status:'connected',generation:1};
  let catalog={hostId:'host',stale:false,sessions:[{handle:'session',title:'Selected'}]};
  let session={hostId:'host',handle:'session',title:'High revision session',revision:50,lifecycle:'ready',status:1,stale:false,chats:[{handle:'chat',title:'Chat'}],defaultChat:'chat',contextUsage:{usedTokens:275,maxTokens:1000}};
  let chat={hostId:'host',session:'session',handle:'chat',revision:50,stale:false,activeTurn:{id:'turn',message:{text:'hello'},responseParts:[{kind:'markdown',id:'text',content:'high revision text'},{kind:'toolCall',toolCall:{toolCallId:'tool',displayName:'Tool',status:'pending-confirmation'}}]}};
  const paths={hosts:'hosts',catalog:'hosts/host/sessions',session:'hosts/host/sessions/session',chat:'hosts/host/sessions/session/chats/chat'};
  const requests=[], holds=new Map(), replies=new Map(); let connectReply=deferred();
  const hold=(path,body) => { const barrier=deferred(); holds.set(path,{barrier,body}); return barrier; };
  globalThis.fetch=async (url,init) => {
    const path=new URL(url).pathname.replace('/bridge/ahp/api/v1/',''); requests.push({path,method:init.method});
    let status=200,body;
    const reply=replies.get(`${init.method} ${path}`);
    if (reply) { if (reply.barrier) await reply.barrier.promise; status=reply.status; body=reply.body; }
    else if (holds.has(path)) { const h=holds.get(path); holds.delete(path); await h.barrier.promise; body=h.body; }
    else if (path==='auth') body={csrfToken:'csrf'};
    else if (path==='settings') body={theme:'system'};
    else if (path===paths.hosts) body=upstreamHost ? [upstreamHost] : [];
    else if (path===paths.catalog) body=catalog;
    else if (path===paths.session) body=session;
    else if (path===paths.chat) body=chat;
    else if (path==='hosts/host/disconnect') { upstreamHost={...upstreamHost,status:'disconnected',generation:2}; catalog={...catalog,stale:true}; body={}; }
    else if (path==='hosts/host/connect') { await connectReply.promise; status=503; body={error:{message:'Initial reconnect failed'}}; }
    else throw Error('unexpected '+path);
    return {ok:status<400,status,text:async () => status===204 ? '' : JSON.stringify(body)};
  };
  let stream;
  globalThis.EventSource=class { constructor() { stream=this; this.listeners={}; } addEventListener(k,fn) { this.listeners[k]=fn; } close() {} };
  const emit=(kind,data) => stream.listeners[kind]({type:kind,data:JSON.stringify(data)});
  const count=path => requests.filter(r => r.path===path).length;
  const selected=() => {
    assert.equal(nodes.hosts.value,'host'); assert.equal(nodes.chats.value,'chat');
    assert.equal(nodes.sessions.querySelectorAll('button').find(n => n.handle==='session')?.attrs['aria-pressed'],'true');
    assert.equal(nodes.draft.value,'private draft'); assert.equal(nodes.mode.value,'queue');
    assert.equal(nodes.turns.children[0],turn); assert.equal(turn.prompts.children[0],tool); assert(tool.details.open);
    assert.equal(nodes.timeline.scrollTop,120);
  };
  let turn,tool;
  try {
    await import('../static/js/app.js'); await advance(1000);
    nodes.sessions.querySelectorAll('button')[0].onclick(); await advance(1000);
    assert.equal(nodes['context-usage'].textContent,'27.5%');assert.equal(nodes['context-usage'].hidden,false);
    assert.match(nodes['context-usage'].attrs['aria-label'],/Context: 275 \/ 1,000 tokens \(27\.5%\)/);
    nodes['context-usage'].onclick();
    assert.equal(nodes.dialog.open,true);
    assert.equal(nodes['dialog-title'].textContent,'Session Info');
    let card=nodes['dialog-fields'].children[0];
    assert.equal(card.children[2].children[0].textContent,'275 / 1,000 tokens');
    assert.equal(card.children[3].value,275);assert.equal(card.children[3].max,1000);
    assert.equal(nodes['dialog-submit'].hidden,true);
    nodes['dialog-close'].onclick();assert.equal(nodes.dialog.open,false);
    emit('session.updated',{...session,provider:'zot',contextUsage:{usedTokens:100,maxTokens:1000,measurement:'lastModelRequest'}});
    await advance(60);
    assert.equal(nodes['context-usage'].textContent,'10.0%');assert.equal(nodes['context-usage'].hidden,false);
    assert.match(nodes['context-usage'].attrs['aria-label'],/last model request/);
    nodes['context-usage'].onclick();
    card=nodes['dialog-fields'].children[0];
    assert.equal(card.children[2].children[0].textContent,'100 / 1,000 tokens');
    assert.match(card.children[4].textContent,/last model request/);
    nodes['dialog-close'].onclick();
    emit('session.updated',{...session,provider:'zot',contextUsage:{usedTokens:100,maxTokens:1000,measurement:'lastModelRequest'},stale:true});
    await advance(60);assert.equal(nodes['context-usage'].attrs['data-stale'],'true');
    emit('session.updated',session);emit('chat.updated',chat);await advance(60);
    nodes.draft.value='private draft'; nodes.draft.oninput(); nodes.mode.value='queue'; nodes.mode.onchange();
    turn=nodes.turns.children[0]; tool=turn.prompts.children[0]; tool.details.open=true; nodes.timeline.scrollTop=120;
    assert.equal(nodes.send.disabled,false); assert.equal(nodes.cancel.disabled,false);
    await nodes.disconnect.onclick(); emit('host.updated',upstreamHost); await advance(1000);
    selected(); assert(nodes.send.disabled); assert(nodes.cancel.disabled);
    // Cached disconnected catalog may be empty: it must not erase the scope.
    emit('catalog.updated',{hostId:'host',stale:true,sessions:[]}); await advance(60);
    assert.equal(nodes.chats.value,'chat'); assert.equal(nodes.draft.value,'private draft');
    const connecting=nodes.connect.onclick(); await settle();
    assert(nodes.connect.disabled); assert.equal(nodes.connect.attrs['aria-busy'],'true');
    assert.equal(nodes.disconnect.disabled,false); // The opposite action remains available.
    await nodes.connect.onclick(); assert.equal(count('hosts/host/connect'),1);
    const beforeFailure=count(paths.catalog); connectReply.resolve(); await connecting; await advance(1000);
    assert(count(paths.catalog)>beforeFailure,'command failure must reconcile');
    assert.match(nodes.notice.textContent,/Initial reconnect failed/); assert.equal(nodes.connect.disabled,false);
    // The connected event arrives without another successful connect command.
    const oldHosts=hold(paths.hosts,[{id:'host',status:'disconnected',generation:2}]);
    nodes.refresh.onclick(); await advance(150);
    const beforeSession=count(paths.session), beforeChat=count(paths.chat);
    upstreamHost={id:'host',status:'connected',generation:3}; catalog={hostId:'host',stale:false,sessions:[{handle:'session',title:'Recovered catalog'}]};
    emit('host.updated',upstreamHost); emit('catalog.updated',catalog);
    oldHosts.resolve(); await advance(1000);
    assert(count(paths.session)>beforeSession && count(paths.chat)>beforeChat,'connected SSE must resubscribe both selected resources');
    selected(); assert.match(nodes['host-status'].textContent,/^connected/); assert.equal(nodes.send.disabled,false);
    assert.match(nodes.notice.textContent,/Initial reconnect failed/,'rendered recovery must not erase command errors');
    // Metadata-only host SSE also fences an older list (no generation change).
    const oldMetadata=hold(paths.hosts,[{...upstreamHost,label:'OLD host label'}]);
    nodes.refresh.onclick(); await advance(150);
    upstreamHost={...upstreamHost,label:'Latest SSE host'}; emit('host.updated',upstreamHost);
    oldMetadata.resolve(); await advance(1000); selected(); assert.equal(nodes.hosts.children[0].textContent,'Latest SSE host');
    // An obsolete empty catalog started before a newer SSE catalog cannot clear selection.
    const oldCatalog=hold(paths.catalog,{hostId:'host',stale:false,sessions:[]});
    nodes.refresh.onclick(); await advance(150);
    emit('catalog.updated',{...catalog,sessions:[{handle:'session',title:'Latest SSE catalog'}]});
    oldCatalog.resolve(); await advance(1000); selected(); assert.equal(nodes.sessions.querySelectorAll('button')[0].textContent,'Latest SSE catalog');
    // Even a stale high-revision cache cannot accept lower HTTP resource revisions.
    stream.onerror(); session={...session,revision:1,title:'OLD session'}; chat={...chat,revision:1,activeTurn:{...chat.activeTurn,responseParts:[{kind:'markdown',id:'text',content:'OLD text'}]}};
    nodes.refresh.onclick(); await advance(1000);
    selected(); assert.equal(nodes['session-title'].textContent,'High revision session'); assert.equal(turn.parts.children[0].textContent,'high revision text'); assert(nodes.send.disabled);
    session={...session,revision:60,title:'Recovered session',stale:false};
    chat={hostId:'host',session:'session',handle:'chat',revision:60,stale:false,activeTurn:{id:'turn',message:{text:'hello'},responseParts:[{kind:'markdown',id:'text',content:'Recovered text'},{kind:'toolCall',toolCall:{toolCallId:'tool',displayName:'Tool',status:'pending-confirmation'}}]}};
    // Equal-revision HTTP still loses to a newer SSE observation (freshness/title
    // and chat catalogs are not independently revisioned).
    const oldSession=hold(paths.session,{...session,revision:60,title:'Delayed session',chats:[],defaultChat:''});
    nodes.refresh.onclick(); await advance(150); emit('session.updated',session); oldSession.resolve(); await advance(1000);
    selected(); assert.equal(nodes['session-title'].textContent,'Recovered session');
    const oldChat=hold(paths.chat,{...chat,revision:60,activeTurn:{...chat.activeTurn,responseParts:[]}});
    nodes.refresh.onclick(); await advance(150); emit('chat.updated',chat); oldChat.resolve(); await advance(1000);
    selected(); assert.equal(turn.parts.children[0].textContent,'Recovered text'); assert.equal(nodes.send.disabled,false); assert.equal(nodes.cancel.disabled,false);
    // A fresh catalog transition alone proactively refreshes the selected subscriptions.
    stream.onerror(); emit('catalog.updated',{...catalog,stale:true}); await advance(60);
    const beforeCatalogSession=count(paths.session), beforeCatalogChat=count(paths.chat);
    emit('catalog.updated',catalog); await advance(1000);
    assert(count(paths.session)>beforeCatalogSession && count(paths.chat)>beforeCatalogChat);
    selected(); assert.equal(nodes.send.disabled,false);
    // A generation change also fences resource responses (even artificially higher revisions).
    const previousConnection=hold(paths.chat,{...chat,revision:999,activeTurn:{...chat.activeTurn,responseParts:[]}});
    nodes.refresh.onclick(); await advance(150);
    upstreamHost={...upstreamHost,status:'disconnected',generation:4}; emit('host.updated',upstreamHost);
    upstreamHost={...upstreamHost,status:'connected',generation:5}; emit('host.updated',upstreamHost);
    emit('session.updated',session); emit('chat.updated',chat); previousConnection.resolve(); await advance(1000);
    selected(); assert.equal(turn.parts.children[0].textContent,'Recovered text'); assert.equal(nodes.send.disabled,false);
    // Duplicate host/catalog replacements and lower/unselected text events never refetch per token.
    const beforeStorm=requests.length;
    for (let i=0;i<100;i++) {
      emit('host.updated',upstreamHost); emit('catalog.updated',catalog);
      emit('chat.updated',{...chat,revision:61+i});
      emit('chat.updated',{...chat,revision:1}); emit('chat.updated',{...chat,handle:'unselected'});
    }
    await advance(3000); assert.equal(requests.length,beforeStorm); selected();
    // Reset alone explicitly permits a new lower baseline; ordinary HTTP stale does not.
    session={...session,revision:1,title:'Reset baseline'}; chat={...chat,revision:1};
    emit('reset',[{kind:'session.updated',data:session},{kind:'chat.updated',data:chat}]); await advance(1000);
    selected(); assert.equal(nodes['session-title'].textContent,'Reset baseline'); assert.equal(nodes.send.disabled,false);
    assert(!requests.some(r => /\/(cancel|dispose|messages)$/.test(r.path)));
    assert.equal(intervals.length,3); // Operation polling, recovery polling and local elapsed clocks.

    // Synchronous lifecycle success is feedback from observed state, not a
    // fabricated operation or an inference that 204 means still connected.
    const reply=(path,status,body=null,barrier=null) => replies.set(`POST ${path}`,{status,body,barrier});
    reply('hosts/host/connect',204);
    await nodes.connect.onclick(); await advance(1000); selected();
    assert.match(nodes.notice.textContent,/^connected — session_count: 1 — catalog fresh$/);
    assert.doesNotMatch(nodes.notice.textContent,/awaiting|pending|accepted/i);
    upstreamHost={...upstreamHost,status:'reconnecting',generation:6}; emit('host.updated',upstreamHost); await advance(60);
    assert.match(nodes.notice.textContent,/^reconnecting.*catalog stale$/);
    upstreamHost={...upstreamHost,status:'failed',errorCode:'dial_failed',generation:7}; emit('host.updated',upstreamHost); await advance(60);
    assert.match(nodes.notice.textContent,/^failed — dial_failed/);
    upstreamHost={...upstreamHost,status:'disconnected',errorCode:undefined,generation:8}; emit('host.updated',upstreamHost);
    await nodes.connect.onclick(); await advance(1000);
    assert.match(nodes.notice.textContent,/^disconnected/,'204 cannot override a dropped connection');
    assert.equal(nodes.draft.value,'private draft'); assert.equal(nodes.mode.value,'queue');

    // Only an actual DTO is pending; terminal and unresolved outcomes survive
    // unrelated host/catalog renders, including late HTTP acceptance after SSE.
    reply('hosts/host/connect',202,{operation:{id:'async',state:'pending'}});
    await nodes.connect.onclick(); assert.equal(nodes.notice.textContent,'Operation async: pending');
    emit('operation.updated',{id:'async',state:'unknown'}); await advance(1000);
    assert.match(nodes.notice.textContent,/unknown — outcome unresolved/);
    emit('host.updated',upstreamHost); emit('catalog.updated',catalog); await advance(60);
    assert.match(nodes.notice.textContent,/unknown — outcome unresolved/);
    emit('operation.updated',{id:'async',state:'failed',errorCode:'upstream_rejected'}); await advance(60);
    assert.match(nodes.notice.textContent,/failed \(upstream_rejected\)/);
    const lateAcceptance=deferred(); reply('hosts/host/connect',202,{id:'confirmed',state:'pending'},lateAcceptance);
    const accepting=nodes.connect.onclick(); await settle();
    emit('operation.updated',{id:'confirmed',state:'confirmed'}); lateAcceptance.resolve(); await accepting; await advance(1000);
    assert.equal(nodes.notice.textContent,'Operation confirmed: confirmed');

    // A newer opposite action owns the banner; delayed successes, failures and
    // even subsequent operation outcomes from the old action cannot replace it.
    reply('hosts/host/disconnect',204);
    for (const old of [{status:204,body:null},{status:503,body:{error:{message:'obsolete failure'}}},{status:202,body:{id:'obsolete',state:'pending'}}]) {
      const barrier=deferred(); replies.set('POST hosts/host/connect',{...old,barrier});
      const connecting=nodes.connect.onclick(); await settle(); await nodes.disconnect.onclick(); await advance(1000);
      const latest=nodes.notice.textContent; assert.match(latest,/^disconnected/);
      barrier.resolve(); await connecting; await advance(1000); assert.equal(nodes.notice.textContent,latest);
    }
    emit('operation.updated',{id:'obsolete',state:'failed'}); await advance(60);
    assert.match(nodes.notice.textContent,/^disconnected/);
    reply('hosts/host/connect',403,{error:{message:'CSRF validation failed'}});
    await nodes.connect.onclick(); await advance(1000);
    emit('host.updated',upstreamHost); emit('catalog.updated',catalog); nodes.draft.oninput(); await advance(60);
    assert.equal(nodes.notice.textContent,'CSRF validation failed');
    stream.onerror(); nodes.draft.oninput(); emit('host.updated',upstreamHost); await advance(1000);
    assert.match(nodes.notice.textContent,/Live updates disconnected; state is stale/);
    stream.onopen(); await advance(1000);
    assert.equal(nodes.notice.textContent,'','reconnect clears its obsolete disconnection notice');
    stream.onerror();
    await nodes.connect.onclick(); await advance(1000);
    assert.equal(nodes.notice.textContent,'CSRF validation failed');
    stream.onopen(); await advance(1000);
    assert.equal(nodes.notice.textContent,'CSRF validation failed','reconnect must preserve a newer command error');

    // No-op non-host writes are completed, not indefinitely awaiting state.
    upstreamHost={...upstreamHost,status:'connected',generation:9}; emit('host.updated',upstreamHost);
    catalog={...catalog,stale:false}; emit('catalog.updated',catalog); await advance(1000);
    reply('hosts/host/sessions/session/chats/chat/turns/turn/cancel',204);
    nodes.cancel.onclick(); await advance(1000); assert.equal(nodes.notice.textContent,'Request completed.');
    assert.equal(nodes.draft.value,'private draft');

    // Removal is synchronous. Registration returns a Host, not an Operation;
    // connecting -> SSE connected -> fresh catalog shows the actual count.
    replies.set('DELETE hosts/host',{status:204,body:null});
    nodes['delete-host'].onclick(); nodes['dialog-fields'].querySelectorAll('input')[0].checked=true;
    upstreamHost=null; await nodes['dialog-form'].onsubmit({preventDefault(){}}); await advance(1000);
    assert.equal(nodes.notice.textContent,'Host removed. Request completed.'); assert.equal(nodes.hosts.value,'');
    nodes['add-host'].onclick();
    const fields=nodes['dialog-fields'].querySelectorAll('input'); fields[0].value='host'; fields[2].value='ws://example.invalid';
    upstreamHost={id:'host',status:'connecting',generation:10};
    catalog={hostId:'host',stale:true,sessions:[]};
    replies.set('POST hosts',{status:201,body:upstreamHost});
    await nodes['dialog-form'].onsubmit({preventDefault(){}});
    assert.match(nodes.notice.textContent,/^connecting/); await advance(1000);
    upstreamHost={...upstreamHost,status:'connected',generation:11}; emit('host.updated',upstreamHost);
    catalog={hostId:'host',stale:false,sessions:[{handle:'session',title:'Selected'},{handle:'second',title:'Second'}]};
    emit('catalog.updated',catalog); await advance(1000);
    assert.equal(nodes.notice.textContent,'connected — session_count: 2 — catalog fresh');
    assert.equal(nodes['host-status'].textContent,nodes.notice.textContent);
    // A delayed update Host DTO must lose to a newer host SSE observation.
    nodes['edit-host'].onclick(); const delayedUpdate=deferred();
    replies.set('PUT hosts/host',{status:200,body:{...upstreamHost,status:'connecting'},barrier:delayedUpdate});
    const updating=nodes['dialog-form'].onsubmit({preventDefault(){}}); await settle();
    upstreamHost={...upstreamHost,label:'Newer SSE label'}; emit('host.updated',upstreamHost);
    delayedUpdate.resolve(); await updating; await advance(1000);
    assert.equal(nodes.hosts.children[0].textContent,'Newer SSE label');
    assert.equal(nodes.notice.textContent,'connected — session_count: 2 — catalog fresh');
    nodes.sessions.querySelectorAll('button')[0].onclick(); await advance(1000);
    assert.equal(nodes.draft.value,'private draft'); assert.equal(nodes.mode.value,'queue');

    // Changing the selected host fences an in-flight reply, even if the user
    // returns to the same host before it arrives.
    const oldSelection=deferred(); reply('hosts/host/connect',204,null,oldSelection);
    const oldAction=nodes.connect.onclick(); await settle();
    emit('host.updated',{id:'other',status:'disconnected',generation:1}); await advance(60);
    nodes.hosts.value='other'; nodes.hosts.onchange(); nodes.hosts.value='host'; nodes.hosts.onchange();
    const selectedNotice=nodes.notice.textContent; oldSelection.resolve(); await oldAction; await advance(1000);
    assert.equal(nodes.notice.textContent,selectedNotice);
    // A host disappearing from the authoritative list while 204 is delayed
    // cannot leave a fabricated connected/awaiting banner behind.
    reply('hosts/host/connect',204); await nodes.connect.onclick(); await advance(1000);
    assert.match(nodes.notice.textContent,/^connected/);
    const dropped=deferred(); reply('hosts/host/connect',204,null,dropped);
    const dropping=nodes.connect.onclick(); await settle(); upstreamHost=null;
    nodes.refresh.onclick(); await advance(1000); assert.equal(nodes.hosts.value,'');
    const droppedNotice=nodes.notice.textContent; dropped.resolve(); await dropping; await advance(1000);
    assert.equal(nodes.notice.textContent,droppedNotice);
    assert.doesNotMatch(nodes.notice.textContent,/^connected|awaiting|pending/);
  } finally {
    Date.now=originals.now;
    for (const [name,value] of Object.entries(originals)) if (name!=='now') globalThis[name]=value;
  }
});

for (const scenario of ['automatic', 'disconnected', 'explicit-same', 'different-first', 'different', 'away-back', 'newer-action', 'settings-error']) {
  test(`registration response after SSE first-host selection: ${scenario}`, async () => {
    const html = await readFile(new URL('../templates/shell.html', import.meta.url), 'utf8');
    const nodes = Object.fromEntries([...html.matchAll(/id="([^"]+)"/g)].map(m => [m[1], new Node('div')]));
    nodes.mode.value = 'send';
    const names = ['document', 'crypto', 'location', 'fetch', 'EventSource', 'setTimeout', 'clearTimeout', 'setInterval'];
    const originals = new Map(names.map(name => [name, Object.getOwnPropertyDescriptor(globalThis, name)]));
    const install = (name, value) => Object.defineProperty(globalThis, name, {configurable:true, writable:true, value});
    const timers = new Map(); let now = 0, nextTimer = 0, stream;
    install('setTimeout', (fn, ms = 0) => { const id = ++nextTimer; timers.set(id, {fn, at:now + ms}); return id; });
    install('clearTimeout', id => timers.delete(id));
    install('setInterval', () => 0);
    const advance = async ms => {
      await settle(); const end = now + ms;
      for (;;) {
        const due = [...timers].filter(([, t]) => t.at <= end).sort((a, b) => a[1].at - b[1].at)[0];
        if (!due) break;
        now = due[1].at; timers.delete(due[0]); due[1].fn(); await settle();
      }
      now = end; await settle();
    };
    install('document', {getElementById:id => nodes[id], querySelector:() => ({content:'/bridge/ahp/'}), createElement:tag => new Node(tag), documentElement:new Node('html')});
    install('crypto', webcrypto); install('location', {origin:'http://localhost'});
    const registration = deferred(), settings = deferred();
    let hosts = [], writes = 0;
    const response = (status, body) => ({ok:status < 400, status, text:async () => status === 204 ? '' : JSON.stringify(body)});
    install('fetch', async (url, init) => {
      const path = new URL(url).pathname.replace('/bridge/ahp/api/v1/', '');
      if (path === 'auth') return response(200, {principal:'operator', csrfToken:'csrf'});
      if (path === 'settings') {
        await settings.promise;
        return scenario === 'settings-error' ? response(503, {error:{message:'Settings unavailable'}}) : response(200, {theme:'system'});
      }
      if (path === 'hosts' && init.method === 'POST') {
        writes++;
        assert.equal(JSON.parse(init.body).id, 'host');
        await registration.promise;
        // Older than the SSE projection: must never replace connected/disconnected.
        return response(201, {id:'host', status:'connecting', generation:1});
      }
      if (path === 'hosts' && init.method === 'GET') return response(200, hosts);
      if (/^hosts\/[^/]+\/sessions$/.test(path)) return response(200, {hostId:path.split('/')[1], stale:false, sessions:[{handle:'one'}, {handle:'two'}]});
      if (path === 'hosts/host/disconnect') return response(204);
      throw Error(`Unexpected request: ${init.method} ${path}`);
    });
    install('EventSource', class {
      constructor() { stream = this; this.listeners = {}; }
      addEventListener(kind, fn) { this.listeners[kind] = fn; }
      close() {}
    });
    const emit = state => stream.listeners['host.updated']({type:'host.updated', data:JSON.stringify(state)});
    const select = id => { nodes.hosts.value = id; nodes.hosts.onchange(); };
    try {
      await import(`../static/js/app.js?registration-race=${scenario}`); await advance(1000);
      assert.equal(nodes.hosts.value, '');
      assert.equal(nodes.notice.textContent, 'Signed in — operator');
      nodes['add-host'].onclick();
      const fields = nodes['dialog-fields'].querySelectorAll('input');
      fields[0].value = 'host'; fields[2].value = 'ws://example.invalid';
      const submitting = nodes['dialog-form'].onsubmit({preventDefault() {}}); await settle();
      assert.equal(writes, 1);
      const registered = {id:'host', status:scenario === 'disconnected' ? 'disconnected' : 'connected', generation:2};
      const other = {id:'other', status:'disconnected', generation:1};
      hosts = scenario === 'different-first' ? [other, registered] : [registered, other];
      for (const h of hosts) emit(h);
      await advance(60);
      if (scenario === 'explicit-same') select('host');
      // SSE projection followed by a scheduled refresh must select while POST is held.
      stream.onopen(); await advance(1000);
      assert.equal(nodes.hosts.value, scenario === 'different-first' ? 'other' : 'host');
      assert.equal(nodes.sessions.querySelectorAll('button').length, 2);
      if (scenario === 'different' || scenario === 'away-back') {
        select('other');
        if (scenario === 'away-back') select('host');
        await advance(1000);
      }
      if (scenario === 'newer-action') await nodes.disconnect.onclick();
      settings.resolve(); await settle();
      const previousNotice = nodes.notice.textContent;
      registration.resolve(); await submitting; await advance(1000);
      if (scenario === 'automatic' || scenario === 'disconnected') {
        assert.equal(nodes.notice.textContent, `${registered.status} — session_count: 2 — catalog fresh`);
        assert.equal(nodes.notice.textContent, nodes['host-status'].textContent);
        assert.doesNotMatch(nodes.notice.textContent, /Signed in|Request completed|connecting|pending/);
        // Feedback remains live, rather than snapshotting the response or catalog.
        stream.listeners['catalog.updated']({type:'catalog.updated', data:JSON.stringify({hostId:'host', stale:true, sessions:[{}]})});
        await advance(60);
        assert.equal(nodes.notice.textContent, `${registered.status} — session_count: 1 — catalog stale`);
      } else {
        assert.equal(nodes.notice.textContent, previousNotice, 'late registration must not acquire feedback ownership');
        if (scenario === 'settings-error') assert.equal(previousNotice, 'Settings unavailable');
      }
      assert.equal(nodes['dialog-error'].textContent, '');
    } finally {
      for (const [name, descriptor] of originals) {
        if (descriptor) Object.defineProperty(globalThis, name, descriptor);
        else delete globalThis[name];
      }
    }
  });
}
