import test from 'node:test';
import assert from 'node:assert/strict';
import {readFile} from 'node:fs/promises';
import {webcrypto} from 'node:crypto';
class Node {
  constructor(tag) { this.tagName = tag; this.children = []; this.parentNode = null; this.textContent = ''; this.value = ''; this.disabled = false; this.hidden = false; this.scrollTop = 0; this.scrollHeight = 1000; this.clientHeight = 400; this.dataset = {}; this.isConnected = true; }
  append(...nodes) { for (const n of nodes) this.insertBefore(n,null); }
  insertBefore(n,before) { n.remove(); this.children.splice(before ? this.children.indexOf(before) : this.children.length,0,n); n.parentNode = this; }
  remove() { if(this.parentNode) { const c = this.parentNode.children; c.splice(c.indexOf(this),1); this.parentNode=null; } }
  replaceChildren(...nodes) { for (const n of [...this.children]) n.remove(); this.append(...nodes); }
  setAttribute(key,value) { (this.attrs ||= {})[key]=value; } addEventListener() {} focus() {}
  showModal() { this.open=true; } close() { this.open=false; this.onclose?.(); }
  requestSubmit(button) { assert.equal(button.disabled,false); return this.onsubmit({preventDefault(){}}); }
  querySelectorAll(tags) { return this.children.flatMap(n => [...(tags.split(',').includes(n.tagName) ? [n] : []),...n.querySelectorAll(tags)]); }
  set innerHTML(_) { throw Error('unsafe HTML'); }
}
const sleep = ms => new Promise(resolve => setTimeout(resolve,ms));
test('application selection, drafts, reset/stale state, auth, failed send and authoritative queue reordering', async () => {
  const html = await readFile(new URL('../templates/shell.html',import.meta.url),'utf8');
  const nodes = Object.fromEntries([...html.matchAll(/id="([^"]+)"/g)].map(match => [match[1],new Node('div')]));
  nodes.mode.value='send';
  globalThis.matchMedia = () => ({matches:true,addEventListener(){}});
  nodes.timeline.append(nodes['session-title'],nodes.turns,nodes['queue-panel'],nodes['status-panel'],nodes.composer);
  const structure = [...nodes.timeline.children];
  globalThis.document = {getElementById:id => nodes[id],querySelector:() => ({content:'/bridge/ahp/'}),createElement:tag => new Node(tag),documentElement:new Node('html')};
  globalThis.crypto = webcrypto; globalThis.location={origin:'http://localhost'};
  const intervals = [], previousInterval = globalThis.setInterval;
  globalThis.setInterval = fn => { intervals.push(fn); return 0; };
  const requests = []; let failedSend = true, queueReply = {status:202,body:{operation:{id:'order-up',state:'pending'}}}, releaseOrder = null;
  const s = {hostId:'host',handle:'session',title:'Chat session',lifecycle:'ready',status:1,chats:[{handle:'one',title:'One'},{handle:'two',title:'Two'}],defaultChat:'one',revision:1,stale:false};
  const snapshot = c => ({hostId:'host',session:'session',handle:c,revision:1,stale:false,turns:[{id:'turn',message:{text:'hello'},responseParts:[{kind:'markdown',id:'text',content:'response'}]}]});
  globalThis.fetch = async (url,init) => {
    requests.push({url,init}); let status=200,body;
    const path = new URL(url).pathname.replace('/bridge/ahp/api/v1/','');
    if(path==='auth') body={principal:'operator',csrfToken:'csrf'};
    else if(path==='settings') body={theme:'system'};
    else if(path==='hosts') body=[{id:'host',status:'connected'}];
    else if(path==='hosts/host/sessions') body={hostId:'host',sessions:[{handle:'session',title:'Chat session'}]};
    else if(path==='hosts/host/sessions/session') body=s;
    else if(path.endsWith('/messages')) { status=failedSend?503:202; body=failedSend?{error:{message:'Host disconnected'}}:{id:'operation',state:'pending'}; }
    else if(path.endsWith('/queue/order')) { if (releaseOrder) await releaseOrder.promise; ({status,body}=queueReply); }
    else if(path==='logout') body={};
    else if(path.includes('/chats/')) body=snapshot(path.split('/').at(-1));
    else throw Error('unexpected '+path);
    return {ok:status<400,status,text:async()=>JSON.stringify(body)};
  };
  const streams=[];
  globalThis.EventSource=class {
    constructor(url) { this.url=url; this.listeners={}; streams.push(this); }
    addEventListener(name,handler) { this.listeners[name]=handler; }
    close() {this.closed=true;}
  };
  try {
    await import('../static/js/app.js'); await sleep(450);
    assert.equal(streams[0].url,'http://localhost/bridge/ahp/api/v1/events');
    assert.equal(nodes.sessions.children.length,1);
    nodes.sessions.querySelectorAll('button')[0].onclick(); await sleep(450);
    const background={hostId:'host',sessions:[{handle:'session',title:'Chat session',status:1},{handle:'waiting',provider:'copilot',title:'Needs approval',status:24}]};
    const emitCatalog=state=>streams[0].listeners['catalog.updated']({type:'catalog.updated',data:JSON.stringify(state)});
    emitCatalog(background);await sleep(70);
    assert.equal(nodes['session-attention'].hidden,false);assert.equal(nodes['session-attention'].children.length,1);
    const waiting=nodes.sessions.children[1];
    assert.equal(waiting.list.children[0].attrs['data-needs-input'],'true');
    nodes['sidebar-toggle'].onclick();await sleep(70);
    assert.equal(nodes['session-attention'].hidden,true);
    waiting.open=false;waiting.ontoggle();await sleep(70);
    assert.equal(nodes['session-attention'].hidden,false);
    emitCatalog(background);await sleep(70);assert.equal(nodes['session-attention'].children.length,1);
    emitCatalog({...background,stale:true});await sleep(70);
    assert.equal(nodes['session-attention'].hidden,true);assert.equal(waiting.list.children[0].attrs['data-needs-input'],'false');
    emitCatalog({...background,sessions:background.sessions.map(item=>({...item,status:8}))});await sleep(70);
    assert.equal(nodes['session-attention'].hidden,true);
    assert(!requests.some(request=>request.url.includes('/sessions/waiting')));
    nodes['sidebar-close'].onclick();await sleep(70);
    nodes.draft.value='draft one'; nodes.draft.oninput(); nodes.mode.value='queue'; nodes.mode.onchange();
    nodes.chats.value='two'; nodes.chats.onchange(); await sleep(220);
    assert.equal(nodes.draft.value,''); nodes.draft.value='draft two'; nodes.draft.oninput();
    nodes.chats.value='one'; nodes.chats.onchange(); await sleep(220);
    assert.equal(nodes.draft.value,'draft one'); assert.equal(nodes.mode.value,'queue');
    let prevented=false;
    const keydown=extra=>nodes.draft.onkeydown({key:'Enter',preventDefault(){prevented=true;},...extra});
    for (const extra of [{shiftKey:true},{isComposing:true},{keyCode:229},{key:'a'}]) {
      keydown(extra);assert.equal(prevented,false);
    }
    const beforeEnter=requests.length;
    keydown({repeat:true});assert(prevented);assert.equal(requests.length,beforeEnter);
    prevented=false;
    await keydown({});assert(prevented);
    assert.equal(nodes.draft.value,'draft one'); assert.match(nodes.notice.textContent,/Host disconnected/);
    assert.equal(nodes['status-panel'].open,true); assert.equal(nodes.cancel.hidden,true); assert.equal(nodes.resume.hidden,true);
    const pane=nodes.timeline, original=nodes.turns.children[0]; pane.scrollTop=120;
    assert.deepEqual(pane.children,structure);
    assert.equal(nodes['chat-title'].textContent,'One');
    assert.equal(nodes['queue-panel'].hidden,true);
    const beforeMenu = requests.length;
    nodes['sidebar-toggle'].onclick();
    assert.equal(nodes.sidebar.hidden,false); assert.equal(nodes.timeline.inert,true);
    nodes['sidebar-close'].onclick();
    assert.equal(nodes.sidebar.hidden,true); assert.equal(nodes.timeline.inert,false);
    assert.equal(pane.scrollTop,120); assert.equal(nodes.draft.value,'draft one');
    assert.deepEqual(pane.children,structure); assert.equal(requests.length,beforeMenu);
    const newer=snapshot('one'); newer.revision=5; newer.turns[0].responseParts[0].content='new streamed token';
    newer.activeTurn={id:'active-fixture',message:{text:'Active fixture'},responseParts:[]};
    streams[0].listeners['chat.updated']({type:'chat.updated',data:JSON.stringify(newer)}); await sleep(70);
    assert.equal(nodes.turns.children[0],original); assert.deepEqual(pane.children,structure); assert.equal(pane.scrollTop,120); assert.equal(nodes.latest.hidden,false);
    assert.equal(nodes.cancel.hidden,false); assert.equal(nodes.cancel.disabled,false);
    streams[0].listeners['chat.updated']({type:'chat.updated',data:JSON.stringify(snapshot('one'))}); await sleep(70);
    assert.equal(original.parts.children[0].textContent,'new streamed token');
    streams[0].onerror(); assert(nodes.send.disabled); assert.equal(nodes.draft.value,'draft one');
    assert.equal(nodes['status-panel'].attrs['data-disconnected'],'true');
    streams[0].onopen(); await sleep(70);
    assert.equal(nodes['status-panel'].attrs['data-disconnected'],'false');
    streams[0].listeners.reset({type:'reset',data:JSON.stringify([{kind:'chat.updated',data:newer}])}); await sleep(250);
    assert.equal(nodes.draft.value,'draft one');
    failedSend=false; await nodes.composer.onsubmit({preventDefault(){}}); assert.equal(nodes.draft.value,'');
    nodes['status-panel'].open=false;
    streams[0].listeners['operation.updated']({type:'operation.updated',data:JSON.stringify({id:'operation',state:'failed',errorCode:'rejected'})}); await sleep(70); assert.equal(nodes.draft.value,'draft one');
    assert.equal(nodes['status-panel'].open,true);
    // Reordering uses native buttons and never moves rows on HTTP acceptance alone.
    const emit = (kind,data) => streams[0].listeners[kind]({type:kind,data:JSON.stringify(data)});
    const queued = [{id:'a/1'}, {id:'b',kind:'queued'}, {id:'c',kind:null}].map(p => ({...p,message:{text:p.id}}));
    const compatibility = {id:'compat',kind:'steering',message:{text:'compatibility'}};
    const withQueue = {...newer,revision:6,queuedMessages:[queued[0],compatibility,queued[1],queued[2]],steeringMessage:{id:'steer',message:{text:'separate'}}};
    nodes['queue-panel'].open=true;
    emit('chat.updated',withQueue); await sleep(70);
    assert.equal(nodes['queue-panel'].hidden,false);
    assert.equal(nodes['queue-summary'].textContent,'Pending messages (5)');
    assert.equal(nodes['queue-panel'].open,true);
    // Keep existing queue/standalone assertions while also checking the interleaved compatibility row.
    const rows = () => nodes.queue.children.filter(row => row.text.textContent !== 'steering: compatibility'), ids = () => rows().map(row => row.text.textContent.split(': ')[1]);
    const compatibilityRow = nodes.queue.children[1];
    assert.equal(compatibilityRow.text.textContent,'steering: compatibility');
    assert(compatibilityRow.upButton.hidden && compatibilityRow.downButton.hidden);
    assert(compatibilityRow.upButton.disabled && compatibilityRow.downButton.disabled);
    await compatibilityRow.upButton.onclick(); await compatibilityRow.downButton.onclick();
    assert.equal(requests.filter(r => r.url.endsWith('/queue/order')).length,0);
    assert.deepEqual(ids(),['a/1','b','c','separate']);
    assert(rows()[0].upButton.disabled); assert(rows()[2].downButton.disabled);
    assert(rows()[3].upButton.hidden && rows()[3].downButton.hidden);
    assert.equal(rows()[1].upButton.tagName,'button'); assert.equal(rows()[1].upButton.type,'button');
    assert.equal(rows()[1].upButton.textContent,'Move up'); assert.equal(rows()[1].downButton.textContent,'Move down');
    let release; releaseOrder = {promise:new Promise(resolve => { release=resolve; })};
    const moving = rows()[1].upButton.onclick();
    assert(rows().every(row => row.upButton.disabled && row.downButton.disabled && row.removeButton.disabled));
    await rows()[1].downButton.onclick(); // A second command cannot slip through while pending.
    assert.equal(requests.filter(r => r.url.endsWith('/queue/order')).length,1);
    release(); await moving; releaseOrder=null;
    const firstOrder = requests.find(r => r.url.endsWith('/queue/order'));
    assert.equal(firstOrder.init.method,'PUT'); assert.equal(firstOrder.init.headers['X-CSRF-Token'],'csrf');
    assert.deepEqual(JSON.parse(firstOrder.init.body),{order:['b','a/1','c']});
    assert.deepEqual(ids(),['a/1','b','c','separate']);
    assert(rows()[1].upButton.disabled);
    emit('operation.updated',{id:'order-up',state:'unknown'}); await sleep(70);
    assert(rows()[1].upButton.disabled);
    const reordered = {...withQueue,revision:7,queuedMessages:[queued[1],compatibility,queued[0],queued[2]]};
    emit('chat.updated',reordered); await sleep(70);
    assert.deepEqual(ids(),['b','a/1','c','separate']); assert(rows()[1].upButton.disabled);
    emit('operation.updated',{id:'order-up',state:'confirmed'}); await sleep(70);
    assert.equal(rows()[1].upButton.disabled,false);
    queueReply={status:202,body:{id:'order-down',state:'pending'}};
    await rows()[0].downButton.onclick();
    assert.deepEqual(JSON.parse(requests.filter(r => r.url.endsWith('/queue/order')).at(-1).init.body),{order:['a/1','b','c']});
    assert.deepEqual(ids(),['b','a/1','c','separate']);
    emit('operation.updated',{id:'order-down',state:'failed',errorCode:'rejected'}); await sleep(70);
    assert.equal(rows()[0].downButton.disabled,false); assert.deepEqual(ids(),['b','a/1','c','separate']);
    queueReply={status:409,body:{error:{message:'Queue changed'}}};
    await rows()[0].downButton.onclick();
    assert.match(nodes.notice.textContent,/Queue changed/);
    assert.equal(rows()[0].downButton.disabled,false); assert.deepEqual(ids(),['b','a/1','c','separate']);
    emit('chat.updated',{...withQueue,revision:6}); await sleep(70);
    assert.deepEqual(ids(),['b','a/1','c','separate']); // Old snapshots cannot undo authoritative order.
    await rows()[0].upButton.onclick(); await rows()[2].downButton.onclick(); await rows()[3].upButton.onclick();
    assert.equal(requests.filter(r => r.url.endsWith('/queue/order')).length,3);
    // An outcome delivered before the HTTP operation DTO must not leave controls stuck.
    queueReply={status:202,body:{operation:{id:'early-order',state:'pending'}}};
    releaseOrder={promise:new Promise(resolve => { release=resolve; })};
    const earlyMove=rows()[0].downButton.onclick();
    emit('operation.updated',{id:'early-order',state:'confirmed'}); await sleep(70);
    release(); await earlyMove; releaseOrder=null;
    assert.equal(rows()[0].downButton.disabled,false);
    assert.deepEqual(ids(),['b','a/1','c','separate']); // Confirmation itself is not a chat snapshot.
    // Acceptance without an operation DTO waits for authoritative queue state too.
    queueReply={status:202,body:{}};
    await rows()[0].downButton.onclick(); assert(rows()[0].downButton.disabled);
    assert.deepEqual(ids(),['b','a/1','c','separate']);
    emit('chat.updated',{...withQueue,revision:8}); await sleep(70);
    assert.deepEqual(ids(),['a/1','b','c','separate']); assert.equal(rows()[0].downButton.disabled,false);
    assert.equal(nodes.queue.children[1],compatibilityRow);
    assert(compatibilityRow.upButton.hidden && compatibilityRow.downButton.hidden);
    for (const request of requests.filter(r => r.url.endsWith('/queue/order'))) {
      const body = JSON.parse(request.init.body);
      assert.deepEqual(Object.keys(body),['order']);
      assert.equal(body.order.length,3);
      assert(!body.order.includes('compat') && !body.order.includes('steer'));
    }
    const cachedTurn = nodes.turns.children[0]; pane.scrollTop=120;
    nodes.chats.value='two'; nodes.chats.onchange(); await sleep(220);
    nodes.chats.value='one'; nodes.chats.onchange(); await sleep(220);
    assert.equal(nodes.turns.children[0],cachedTurn); assert.equal(pane.scrollTop,120);
    assert.equal(nodes.draft.value,'draft one'); assert.deepEqual(pane.children,structure);
    pane.scrollTop=0; pane.onscroll(); assert.equal(nodes.latest.hidden,false);
    nodes.latest.onclick(); assert.equal(pane.scrollTop,pane.scrollHeight); assert.equal(nodes.latest.hidden,true);
    const latestSnapshot={...withQueue,revision:9};
    emit('chat.updated',latestSnapshot); await sleep(70);
    assert.equal(pane.scrollTop,pane.scrollHeight);
    assert.deepEqual(pane.children,structure);
    await nodes.logout.onclick(); assert(streams[0].closed); assert.equal(nodes.workspace.hidden,true);
    const logout=requests.find(r=>r.url.endsWith('/logout')); assert.equal(logout.init.headers['X-CSRF-Token'],'csrf');
    assert(!requests.some(r=>r.url.includes('draft')||r.url.includes('token=')));
    assert(!requests.some(r=>r.url.endsWith('/cancel')||r.url.endsWith('/resume')));
  } finally { globalThis.setInterval=previousInterval; }
});
