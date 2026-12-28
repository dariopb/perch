import test from 'node:test';
import assert from 'node:assert/strict';
import {readFile} from 'node:fs/promises';
import {chatRunning,partRunning,sessionRunning,sessionNeedsInput,setRunning} from '../static/js/activity.js';
import {renderTimeline} from '../static/js/timeline.js';
import {contextUsageLabel,tokenUsageLabel} from '../static/js/core.js';

class Node {
  constructor(tag) { this.tagName=tag;this.children=[];this.parentNode=null;this.textContent='';this.attrs={};this.open=false; }
  append(...nodes) { for(const n of nodes)this.insertBefore(n,null); }
  insertBefore(n,before) { n.remove();this.children.splice(before?this.children.indexOf(before):this.children.length,0,n);n.parentNode=this; }
  remove() { if(this.parentNode){const siblings=this.parentNode.children;siblings.splice(siblings.indexOf(this),1);this.parentNode=null;} }
  setAttribute(k,v) { this.attrs[k]=v; }
  set innerHTML(_) { throw Error('Untrusted HTML'); }
}
globalThis.document={createElement:tag=>new Node(tag)};
const running = summary => summary.attrs['data-running'];
const spawn = (id,uri) => ({kind:'toolCall',toolCall:{toolCallId:id,status:'completed',content:[{type:'subagent',resource:uri,title:id}]}});
test('usage labels distinguish consumption from context at the reported selected limit',()=>{
  assert.match(contextUsageLabel({usedTokens:275,maxTokens:1000}),/27\.5%/);
  assert.match(contextUsageLabel({usedTokens:275,maxTokens:4000}),/6\.9%/);
  assert.equal(contextUsageLabel({usedTokens:275,maxTokens:1000},true),'27.5%');
  assert.equal(contextUsageLabel({usedTokens:0,maxTokens:1000},true),'0.0%');
  assert.equal(contextUsageLabel(null,true),'');
  for(const usage of [null,{}, {usedTokens:0,maxTokens:0},{usedTokens:-1,maxTokens:1000}])assert.equal(contextUsageLabel(usage),'');
  assert.match(tokenUsageLabel({inputTokens:250,outputTokens:34,scope:'turn'}),/^Turn tokens: 250 in · 34 out$/);
  assert.match(tokenUsageLabel({inputTokens:120,outputTokens:20,scope:'lastRequest'}),/^Last request:/);
  assert.equal(tokenUsageLabel({inputTokens:0,scope:'turn'}),'');
});
function tree() {
  const tool={kind:'toolCall',toolCall:{toolCallId:'leaf',status:'running'}};
  const nested={uri:'ahp-chat:/nested',activeTurn:{id:'nested',responseParts:[tool]}};
  const worker={uri:'ahp-chat:/worker',turns:[{id:'worker',state:'complete',responseParts:[spawn('nested',nested.uri)]}]};
  const root={uri:'ahp-chat:/root',turns:[{id:'root',state:'complete',responseParts:[spawn('worker',worker.uri)]}]};
  return {tool,nested,worker,root,chats:new Map([[worker.uri,worker],[nested.uri,nested]])};
}

test('active grandchildren keep every ancestor and spawning tool running, including completed parents',()=>{
  const t=tree(),pane=new Node('div'),context={subagentChats:t.chats};
  t.root.turns[0].responseParts.push({kind:'markdown',id:'intermediate',content:'Background work continues.'});
  assert(chatRunning(t.root,t.chats));renderTimeline(pane,t.root,context);
  const root=pane.children[0],worker=root.childrenList.children[0],workerTurn=worker.body.children[0],nested=workerTurn.childrenList.children[0];
  assert(root.children.indexOf(root.parts)<root.children.indexOf(root.agent));
  const summaries=[root.summary,root.steps.children[0].summary,worker.summary,workerTurn.summary,workerTurn.steps.children[0].summary,nested.summary,nested.body.children[0].steps.children[0].summary];
  assert(summaries.every(node=>running(node)==='true'));
  root.agent.open=true;root.steps.children[0].details.open=true;worker.open=true;
  t.tool.toolCall.status='completed';t.nested.turns=[{...t.nested.activeTurn,state:'complete'}];delete t.nested.activeTurn;
  assert.equal(chatRunning(t.root,t.chats),false);renderTimeline(pane,t.root,context);
  assert(summaries.every(node=>running(node)==='false'));
  assert.equal(pane.children[0],root);assert(root.agent.open);assert(root.steps.children[0].details.open);assert(worker.open);
  assert(root.children.indexOf(root.parts)>root.children.indexOf(root.childrenList));
});

test('active log trees stay below intermediate answers without rebuilding expanded actions or approvals',()=>{
  const pane=new Node('div');
  const tool={kind:'toolCall',toolCall:{toolCallId:'work',toolName:'bash',status:'completed'}};
  const approval={kind:'toolCall',toolCall:{toolCallId:'approve',toolName:'view',status:'pending-confirmation'}};
  const turn={id:'active',message:{text:'Please continue'},responseParts:[
    {kind:'markdown',id:'first',content:'First update'},tool,
    {kind:'markdown',id:'second',content:'Second update'},approval
  ]};
  const chat={activeTurn:turn,usageByTurn:{active:{inputTokens:250,outputTokens:34,scope:'turn'}}};
  renderTimeline(pane,chat,{actionable:true});
  const node=pane.children[0],step=node.steps.children[0],prompt=node.prompts.children[0],first=node.parts.children[0];
  node.agent.open=true;step.details.open=true;
  assert.deepEqual(node.parts.children.map(part=>part.textContent),['First update','Second update']);
  const assertOrder=()=>{
    assert(node.children.indexOf(node.message)<node.children.indexOf(node.parts));
    assert(node.children.indexOf(node.parts)<node.children.indexOf(node.agent));
    assert(node.children.indexOf(node.parts)<node.children.indexOf(node.prompts));
  };
  assertOrder();
  assert.equal(node.usage.hidden,false);assert.equal(node.usage.textContent,'Turn tokens: 250 in · 34 out');
  turn.responseParts.push({kind:'markdown',id:'third',content:'Still working'});
  renderTimeline(pane,chat,{actionable:true});
  assertOrder();
  assert.equal(node.parts.children[0],first);assert.equal(node.parts.children.at(-1).textContent,'Still working');
  assert.equal(node.steps.children[0],step);assert.equal(node.prompts.children[0],prompt);
  assert(node.agent.open);assert(step.details.open);assert.equal(prompt.buttons[0].disabled,false);
  renderTimeline(pane,{...chat,stale:true},{});
  assertOrder();
  renderTimeline(pane,{turns:[{...turn,state:'complete'}]},{});
  assert(node.children.indexOf(node.parts)>node.children.indexOf(node.agent));
  assert.equal(pane.children[0],node);assert(node.agent.open);assert(step.details.open);
});

test('stale descendants/parents stop running indicators and cycles are bounded',()=>{
  const t=tree();t.nested.stale=true;assert.equal(chatRunning(t.root,t.chats),false);
  t.nested.stale=false;t.root.stale=true;assert.equal(chatRunning(t.root,t.chats),false);
  const pane=new Node('div');renderTimeline(pane,t.root,{subagentChats:t.chats});assert.equal(running(pane.children[0].summary),'false');
  assert.equal(running(pane.children[0].childrenList.children[0].summary),'false');
  const a={uri:'ahp-chat:/a',turns:[{id:'a',responseParts:[spawn('b','ahp-chat:/b')]}]},b={uri:'ahp-chat:/b',turns:[{id:'b',responseParts:[spawn('a',a.uri)]}]};
  assert.equal(chatRunning(a,new Map([[a.uri,a],[b.uri,b]])),false);
});

test('only active tool states and the current reasoning leaf run',()=>{
  for(const status of ['running','streaming','pending-confirmation','pending-result-confirmation','auth-required']) {
    assert.equal(partRunning({kind:'toolCall',toolCall:{status}},{active:true}),true);
    assert.equal(partRunning({kind:'toolCall',toolCall:{status}},{active:false}),false);
  }
  for(const status of ['completed','cancelled']) assert.equal(partRunning({kind:'toolCall',toolCall:{status}},{active:true}),false);
  assert.equal(partRunning({kind:'reasoning'},{active:true,lastPart:true}),true);
  assert.equal(partRunning({kind:'reasoning'},{active:true,lastPart:false}),false);
  assert.equal(partRunning({kind:'reasoning'},{active:true,lastPart:true,stale:true}),false);
});

test('session indicators use AHP InProgress flags or fresh selected descendant activity',()=>{
  assert.equal(sessionRunning({status:8}),true);assert.equal(sessionRunning({status:24|32|64}),true);
  assert.equal(sessionRunning({status:1}),false);assert.equal(sessionRunning({status:2}),false);
  const t=tree();assert.equal(sessionRunning({status:1},{stale:false,status:1},t.root,t.chats),true);
  t.nested.stale=true;assert.equal(sessionRunning({status:1},{stale:false,status:1},t.root,t.chats),false);
  const summary=new Node('summary');setRunning(summary,true);assert.equal(summary.attrs['aria-busy'],'true');setRunning(summary,false);assert.equal(running(summary),'false');
});

test('attention uses all InputNeeded bits and ignores idle, running-only and stale state',()=>{
  for(const status of [24,24|32,24|64])assert.equal(sessionNeedsInput({status}),true);
  for(const status of [undefined,0,1,2,8,16,'24'])assert.equal(sessionNeedsInput({status}),false);
  assert.equal(sessionNeedsInput({status:24,stale:true}),false);
});

test('action icons survive completion and preserve native disclosure state',()=>{
  const pane=new Node('div');
  const tools=['bash','view','apply_patch','grep','task','unknown'].map((name,index)=>({kind:'toolCall',toolCall:{toolCallId:String(index),toolName:name,status:'completed',success:true}}));
  const chat={turns:[{id:'complete',state:'complete',responseParts:[...tools,{kind:'reasoning',id:'thinking',content:'Done'}]}]};
  renderTimeline(pane,chat,{});
  const turn=pane.children[0];
  assert.equal(turn.summary.attrs['data-action-icon'],'◈');
  assert.deepEqual(turn.steps.children.map(part=>part.summary.attrs['data-action-icon']),['>_','▤','✎','⌕','◈','⚙','◇']);
  const tool=turn.steps.children[0];tool.details.open=true;
  renderTimeline(pane,chat,{});
  assert.equal(turn.steps.children[0],tool);assert(tool.details.open);
  assert.equal(tool.summary.attrs['data-running'],'false');assert.equal(tool.summary.attrs['data-action-icon'],'>_');
});

test('braille animation replaces active disclosure markers and prefixes session titles only while running',async()=>{
  const css=await readFile(new URL('../static/css/app.css',import.meta.url),'utf8');
  assert.match(css,/summary\[data-running=true\] \{ list-style:none/);
  assert.match(css,/summary\[data-running=true\]::before,\.session-item\[data-running=true\]::before/);
  assert.match(css,/animation:activity-braille 1s step-end infinite/);
  for(const frame of '⠋⠙⠹⠸⠼⠴⠦⠧⠇⠏')assert(css.includes(frame));
  assert.match(css,/@media\(prefers-reduced-motion:reduce\)[^\n]*animation:none!important/);
});
