import test from 'node:test';
import assert from 'node:assert/strict';
import {webcrypto} from 'node:crypto';
import {API, Drafts, scopeKey, partKey, resumableTurn, coalesce} from '../static/js/core.js';
import {renderTimeline, answerValue, updateRunningTimes} from '../static/js/timeline.js';
import {renderSessionGroups} from '../static/js/sessions.js';
globalThis.crypto = webcrypto;
class Node {
  constructor(tag) { this.tagName = tag; this.children = []; this.parentNode = null; this.textContent = ''; this.value = ''; this.attrs = {}; this.open = false; this.hidden = false; this.listeners = {}; }
  get part() { return this.partTokens ||= {value:''}; }
  set part(value) { this.part.value = String(value); }
  append(...nodes) { for (const node of nodes) this.insertBefore(node, null); }
  insertBefore(node, reference) { node.remove(); const i = reference ? this.children.indexOf(reference) : this.children.length; this.children.splice(i, 0, node); node.parentNode = this; }
  remove() { if (this.parentNode) { const list = this.parentNode.children; list.splice(list.indexOf(this), 1); this.parentNode = null; } }
  setAttribute(key, value) { this.attrs[key] = value; }
  getAttribute(key) { return this.attrs[key]; }
  addEventListener(kind, fn) { this.listeners[kind] = fn; }
  querySelectorAll(tags) { const names = tags.split(','); return this.children.flatMap(n => [...(names.includes(n.tagName) || tags === '[data-started-at]' && Object.hasOwn(n.attrs,'data-started-at') ? [n] : []), ...n.querySelectorAll(tags)]); }
  set innerHTML(_) { throw Error('Untrusted HTML insertion forbidden'); }
}
globalThis.document = {createElement: tag => new Node(tag)};
const response = (status, data) => ({ok:status < 400, status, text:async () => data === undefined ? '' : JSON.stringify(data)});
const sleep = ms => new Promise(resolve => setTimeout(resolve,ms));

test('sessions group by backend while retaining selection, disclosure and host isolation', () => {
  const pane = new Node('div'), selected = [];
  const sessions = [
    {handle:'z1',provider:'zot',title:'Zot session'},
    {handle:'c1',provider:'copilot',title:'Copilot session',running:true},
    {handle:'z2',provider:'zot',title:'Another Zot session'},
    {handle:'other',title:'Legacy session'},
  ];
  const context = {hostID:'one',selected:'c1',selectSession:id=>selected.push(id),isRunning:s=>!!s.running};
  renderSessionGroups(pane,sessions,context);
  const [zot,copilot,unknown] = pane.children, first = zot.list.children[0];
  assert.deepEqual(pane.children.map(group=>group.heading.textContent),['zot (2)','copilot (1)','Unknown agent (1)']);
  assert.deepEqual(zot.list.children.map(button=>button.textContent),['Zot session','Another Zot session']);
  assert.equal(copilot.list.children[0].attrs['aria-pressed'],'true');
  assert.equal(copilot.heading.attrs['data-running'],'true');
  copilot.list.children[0].onclick(); assert.deepEqual(selected,['c1']);
  zot.open = false;
  sessions[0].title = 'Renamed';
  renderSessionGroups(pane,sessions,context);
  assert.equal(pane.children[0],zot); assert.equal(zot.open,false);
  assert.equal(zot.list.children[0],first); assert.equal(first.textContent,'Renamed');
  renderSessionGroups(pane,sessions.slice(0,2),{...context,isRunning:()=>false});
  assert.equal(zot.heading.textContent,'zot (1)'); assert.equal(unknown.parentNode,null);
  assert.notEqual(copilot.heading.attrs['data-running'],'true');
  renderSessionGroups(pane,sessions,{...context,hostID:'two'});
  assert.notEqual(pane.children[0],zot); assert.equal(pane.children[0].open,true);
  renderSessionGroups(pane,[],context); assert.equal(pane.children.length,0);
});

test('sessions and their collapsed backend group retain attention until authoritative resolution',()=>{
  const pane=new Node('div'),sessions=[{handle:'waiting',provider:'copilot',title:'Needs approval',status:24},{handle:'selected',provider:'copilot',title:'Current',status:24}];
  const context={hostID:'one',selected:'selected',selectSession:()=>{},isRunning:()=>true,needsInput:session=>session.status===24&&session.handle!=='selected'};
  renderSessionGroups(pane,sessions,context);
  const group=pane.children[0],button=group.list.children[0];
  assert.equal(button.attrs['data-needs-input'],'true');assert.match(button.attrs['aria-label'],/Input required/);
  assert.equal(group.list.children[1].attrs['data-needs-input'],'false');
  group.open=false;renderSessionGroups(pane,sessions,context);
  assert.equal(group.heading.attrs['data-needs-input'],'true');assert.equal(group.open,false);
  sessions[0].status=8;renderSessionGroups(pane,sessions,context);
  assert.equal(button.attrs['data-needs-input'],'false');assert.equal(group.heading.attrs['data-needs-input'],'false');
});

test('scoped drafts stay private, isolated, unchanged on failure, and do not erase newer edits', async () => {
  const drafts = new Drafts(), a = scopeKey('a','same','chat'), b = scopeKey('b','same','chat'), c = scopeKey('a','same','other');
  drafts.get(a).text = 'private'; drafts.get(a).mode = 'steer'; drafts.get(b).text = 'other host';
  const api = new API('/bridge/', async () => response(503,{error:{message:'Disconnected'}}));
  await assert.rejects(api.request('hosts/a/sessions/s/chats/c/messages','POST',{text:drafts.get(a).text,mode:'send'}), /Disconnected/);
  assert.equal(drafts.get(a).text,'private'); assert.equal(drafts.get(b).text,'other host'); assert.equal(drafts.get(c).text,''); assert.equal(drafts.get(a).mode,'steer');
  drafts.get(a).text = 'new edit'; drafts.accepted(a,'private',{id:'op'}); assert.equal(drafts.get(a).text,'new edit');
  drafts.accepted(a,'new edit',{id:'op2'}); assert.equal(drafts.get(a).text,'');
});
test('base-path-safe HTTP auth, CSRF, idempotency and error envelope', async () => {
  const requests = []; const api = new API('/bridge/ahp/', async (url, init) => { requests.push({url,init}); return response(200,{principal:'user',csrfToken:'csrf'}); });
  assert.equal(api.url('events'),'http://localhost/bridge/ahp/api/v1/events');
  const auth = await api.request('auth'); api.csrf = auth.csrfToken;
  await api.request('login','POST',{token:'secret'}); await api.request('logout','POST',{});
  await api.request('hosts/a/sessions','POST',{title:'x'},'stable-id');
  assert.equal(requests[2].init.headers['X-CSRF-Token'],'csrf'); assert.equal(requests[3].init.headers['Idempotency-Key'],'stable-id');
  assert.equal(requests[1].init.headers['Idempotency-Key'],undefined); assert.equal(requests[0].init.credentials,'same-origin');
  assert(!requests.some(r => r.url.includes('secret'))); assert.throws(() => api.url('/events'));
  const broken = new API('/',async () => { throw Error('wire detail'); }); await assert.rejects(broken.request('hosts/a/messages','POST',{}), /Delivery is unknown/);
});
test('resuming requires exact authoritative final resumable error', () => {
  const chat = {turns:[{id:'last',state:'error',responseParts:[{kind:'error',resumable:true}]}]};
  assert.equal(resumableTurn(chat),'last'); chat.activeTurn = {id:'active'}; assert.equal(resumableTurn(chat),null); delete chat.activeTurn;
  chat.turns[0].responseParts.push({kind:'markdown',content:'later'}); assert.equal(resumableTurn(chat),null);
});
test('ordered keyed streaming preserves tools, expansion and literal malicious text', async () => {
  const pane = new Node('div'), calls = [];
  const chat = {activeTurn:{id:'t',message:{text:'<script>bad</script>'},responseParts:[{kind:'markdown',id:'a',content:'before <img src=x onerror=bad>'},{kind:'toolCall',toolCall:{toolCallId:'tool/x',displayName:'Run',status:'pending-confirmation'}},{kind:'markdown',id:'b',content:'after'},{kind:'reasoning',id:'r',content:'thinking'}]}};
  const context = {actionable:true,command:async (...args) => calls.push(args)};
  renderTimeline(pane,chat,context);
  const turn = pane.children[0], parts = turn.parts, text = parts.children[0], tool = turn.prompts.children[0], reasoning = turn.steps.children[0];
  assert.equal(parts.children[1].textContent,'after'); assert.equal(tool.details.open,false); assert.equal(turn.agent.open,false);
  assert.equal(tool.approvals.parentNode,tool); assert.equal(tool.approvals.hidden,false);
  assert.equal(text.textContent,'before <img src=x onerror=bad>'); assert.equal(turn.message.textContent,'<script>bad</script>');
  tool.details.open = true; reasoning.details.open = true; chat.activeTurn.responseParts[0].content += ' token';
  renderTimeline(pane,chat,context); assert.equal(turn.prompts.children[0],tool); assert.equal(parts.children[0],text); assert(tool.details.open); assert(reasoning.details.open);
  await tool.buttons[0].onclick(); assert.deepEqual(calls[0],['tools/tool%2Fx/confirmation','POST',{approved:true,turnId:'t'}]);
  chat.activeTurn.responseParts[1].toolCall.status = 'pending-result-confirmation'; renderTimeline(pane,chat,context); assert.equal(tool.approvals.hidden,false);
  renderTimeline(pane,chat,{...context,actionable:false}); assert(tool.buttons.every(b => b.disabled));
});
test('elicitation keeps private controls while streaming and submits SDK answer shapes', async () => {
  const pane = new Node('div'), calls = [];
  const input = {kind:'inputRequest',request:{id:'request',questions:[{id:'text',kind:'text',message:'Enter',required:true},{id:'number',kind:'number',message:'Count',required:true}]}};
  const chat = {activeTurn:{id:'t',message:{text:'hi'},responseParts:[input]}};
  const context = {actionable:true,command:async (...args) => calls.push(args)};
  renderTimeline(pane,chat,context); const node = pane.children[0].prompts.children[0], controls = node.inputForm.querySelectorAll('input'); controls[0].value = 'private'; controls[1].value = '3.5';
  chat.activeTurn.responseParts.push({kind:'markdown',id:'next',content:'token'}); renderTimeline(pane,chat,context);
  assert.equal(pane.children[0].prompts.children[0],node); assert.equal(controls[0].value,'private');
  await node.inputForm.listeners.submit({preventDefault(){}});
  assert.equal(calls[0][0],'inputs/request/answers'); assert.deepEqual({...calls[0][2].answers},{text:{state:'submitted',value:{kind:'text',value:'private'}},number:{state:'submitted',value:{kind:'number',value:3.5}}});
  input.response = 'accept'; renderTimeline(pane,chat,context); assert(node.inputSubmit.disabled);
  assert.deepEqual(answerValue({kind:'multi-select'},{selectedOptions:[{value:'id'}]}),{kind:'selected-many',value:['id']});
  assert.throws(() => answerValue({kind:'integer'},{value:'1'}),/unavailable/);
  assert.throws(() => answerValue({kind:'number'},{value:'Infinity'}),/finite/);
});
test('unsupported URL input is visibly unavailable, never an implicit server fetch', () => {
  const pane = new Node('div'); renderTimeline(pane,{activeTurn:{id:'t',responseParts:[{kind:'inputRequest',request:{id:'url',url:'https://evil.example/'}}]}},{actionable:true});
  const node = pane.children[0].prompts.children[0]; assert.equal(node.inputForm,undefined); assert.match(node.children[1].textContent,/unavailable/);
});
test('agent and recursive subagent actions collapse independently and clocks stop on completion', () => {
  const pane = new Node('div'), startedAt = new Date(Date.now() - 65000).toISOString();
  const tool = {kind:'toolCall',toolCall:{toolCallId:'bash',toolName:'bash',displayName:'Bash',status:'running',toolInput:'{"command":"go test ./..."}'}};
  const worker = {type:'subagent',resource:'ahp-chat:/worker',title:'Reviewer'};
  const nested = {type:'subagent',resource:'ahp-chat:/nested',title:'Explorer'};
  const spawn = child => ({kind:'toolCall',toolCall:{toolCallId:child.resource,status:'running',content:[child]}});
  const chat = {uri:'ahp-chat:/main',activeTurn:{id:'main',startedAt,responseParts:[tool,spawn(worker)]}};
  const workerChat = {uri:worker.resource,activeTurn:{id:'worker',startedAt,responseParts:[tool,spawn(nested)]}};
  const nestedChat = {uri:nested.resource,activeTurn:{id:'nested',startedAt,responseParts:[tool]}};
  const context = {subagentChats:new Map([[worker.resource,workerChat],[nested.resource,nestedChat]])};
  renderTimeline(pane,chat,context);
  const turn = pane.children[0], child = turn.childrenList.children[0], steps = child.body.children[0];
  assert.equal(turn.agent.open,false); assert.equal(child.open,false);
  assert.match(turn.summary.textContent,/Agent — running · 1m 5s/);
  assert.match(child.summary.textContent,/Reviewer — running/);
  assert.equal(steps.steps.children[0].summary.textContent,'Run: go test ./... — running');
  assert.equal(steps.childrenList.children[0].open,false);
  turn.agent.open = true; child.open = true; steps.steps.children[0].details.open = true;
  renderTimeline(pane,chat,context);
  assert.equal(turn.childrenList.children[0],child); assert(child.open); assert(turn.agent.open); assert(steps.steps.children[0].details.open);
  updateRunningTimes(pane,Date.parse(startedAt) + 70000);
  assert.match(turn.summary.textContent,/1m 10s$/); assert.match(child.summary.textContent,/1m 10s$/);
  chat.turns = [{...chat.activeTurn,state:'complete',duration:71000}]; delete chat.activeTurn;
  renderTimeline(pane,chat,context); updateRunningTimes(pane,Date.parse(startedAt) + 90000);
  assert.match(turn.summary.textContent,/complete · 1m 11s$/);
  chat.stale = true; renderTimeline(pane,chat,context);
  assert.match(child.summary.textContent,/stale/);
});
test('part identity is scoped and does not change with streaming contents', () => {
  assert.equal(partKey({kind:'markdown',id:'p',content:'one'},0),partKey({kind:'markdown',id:'p',content:'two'},0));
  assert.notEqual(partKey({kind:'toolCall',toolCall:{toolCallId:'id'}},0),partKey({kind:'reasoning',id:'id'},0));
});
test('event storms coalesce, including updates arriving during a fetch', async () => {
  let calls = 0; const trigger = coalesce(async () => { calls++; await sleep(15); },5);
  for (let i=0;i<100;i++) trigger(); await sleep(10); trigger(); trigger(); await sleep(65); assert.equal(calls,2);
});
