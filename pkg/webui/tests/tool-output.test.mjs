import test from 'node:test';
import assert from 'node:assert/strict';
import {inlineBytes, resultBlocks, renderToolOutput} from '../static/js/tool-output.js';
import {renderTimeline} from '../static/js/timeline.js';

class Node {
  constructor(tag) { this.tagName=tag; this.children=[]; this.parentNode=null; this.textContent=''; this.attrs={}; this.open=false; }
  append(...nodes) { for (const n of nodes) this.insertBefore(n,null); }
  insertBefore(n,before) { n.remove(); this.children.splice(before ? this.children.indexOf(before) : this.children.length,0,n); n.parentNode=this; }
  remove() { if(this.parentNode) { const list=this.parentNode.children; list.splice(list.indexOf(this),1); this.parentNode=null; } }
  setAttribute(k,v) { this.attrs[k]=v; }
  set innerHTML(_) { throw Error('Tool output must never be HTML'); }
}
globalThis.document={createElement:tag=>new Node(tag)};
const png='iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAusB9Wl6kjwAAAAASUVORK5CYII=';
const text = node => [node.textContent,...node.children.map(text)].join('\n');
const tags = (node,tag) => [...(node.tagName===tag?[node]:[]),...node.children.flatMap(n=>tags(n,tag))];
const b64 = value => Buffer.from(value).toString('base64');

test('tool text is extracted from content and JSON result envelopes without dumping state', () => {
  const pane=new Node('div');
  renderToolOutput(pane,{toolCallId:'not-output',status:'completed',content:[{type:'text',text:'line one\n<script>literal</script>'},{type:'text',text:JSON.stringify({result:{content:[{type:'text',text:'nested result'}]}})}]});
  assert.match(text(pane),/line one\n<script>literal<\/script>/);
  assert.match(text(pane),/nested result/); assert(!text(pane).includes('not-output')); assert(!text(pane).includes('"content"'));
  assert.equal(tags(pane,'script').length,0);
  renderToolOutput(pane,{structuredContent:{answer:42,rows:['a','b']}});
  assert.match(text(pane),/"answer": 42/); assert.match(text(pane),/"rows"/);
});

test('embedded AHP/MCP raster images render as safe inline images in content order', () => {
  const pane=new Node('div');
  const blocks=[{type:'text',text:'before'},{type:'embeddedResource',contentType:'image/png',data:png},{type:'image',mimeType:'image/png',data:png},{type:'text',text:'after'}];
  renderToolOutput(pane,{content:blocks});
  assert.equal(pane.children[0].children[0].textContent,'before');
  assert.equal(pane.children[3].children[0].textContent,'after');
  const images=tags(pane,'img'); assert.equal(images.length,2);
  assert(images.every(i=>i.src==='data:image/png;base64,'+png && i.referrerPolicy==='no-referrer'));
  renderToolOutput(pane,{content:blocks}); assert.equal(tags(pane,'img')[0],images[0]);
  const wrapped=new Node('div'); renderToolOutput(wrapped,{content:[{type:'text',text:JSON.stringify({content:[blocks[1]]})}]}); assert.equal(tags(wrapped,'img').length,1);
});

test('base64 text and JSON decode to text and audio uses inline native controls', () => {
  const pane=new Node('div');
  renderToolOutput(pane,{content:[{type:'embeddedResource',contentType:'text/plain;charset=utf-8',data:b64('héllo\nworld')},{type:'embeddedResource',contentType:'application/json',data:b64('{"answer":42}')},{type:'embeddedResource',contentType:'audio/wav',data:b64('RIFF0000WAVEfixture')}]});
  assert.match(text(pane),/héllo\nworld/); assert.match(text(pane),/"answer": 42/);
  const audio=tags(pane,'audio')[0]; assert(audio.controls); assert.equal(audio.preload,'none'); assert(audio.src.startsWith('data:audio/wav;base64,'));
});

test('remote URLs, HTML/SVG, forged image bytes, invalid and oversized data cannot become active content', () => {
  const pane=new Node('div');
  renderToolOutput(pane,{content:[
    {type:'image',mimeType:'image/png',url:'https://evil.invalid/image'},
    {type:'image',mimeType:'image/svg+xml',data:b64('<svg onload="bad()"/>')},
    {type:'embeddedResource',contentType:'text/html',data:b64('<script>alert(1)</script>')},
    {type:'image',mimeType:'image/png',data:b64('<html>not an image</html>')},
    {type:'image',mimeType:'image/png',data:'%%%%'},
  ]});
  assert.equal(tags(pane,'img').length,0); assert.equal(tags(pane,'iframe').length,0); assert.equal(tags(pane,'script').length,0);
  assert.match(text(pane),/<script>alert\(1\)<\/script>/);
  assert(!text(pane).includes('https://evil.invalid'));
  assert.equal(inlineBytes('a'.repeat(6*1024*1024)),null); assert.equal(inlineBytes('data:image/png;base64,'+png),null);
  assert.equal(inlineBytes('YQ='),null);
});

test('referenced results load explicitly and retain loaded nodes across streaming updates', async () => {
  const pane=new Node('div'), calls=[];
  const tool={content:[{type:'resource',uri:'host-content:/private',contentType:'image/png'}]};
  const context={loadContent:async index=>{calls.push(index); return {type:'embeddedResource',contentType:'image/png',data:png};}};
  renderToolOutput(pane,tool,context); assert.equal(calls.length,0);
  await tags(pane,'button')[0].onclick(); assert.deepEqual(calls,[0]);
  const image=tags(pane,'img')[0]; assert(image);
  renderToolOutput(pane,tool,context); assert.equal(tags(pane,'img')[0],image); assert.equal(calls.length,1);
  tool.content[0].nonce='changed'; renderToolOutput(pane,tool,context); assert.equal(tags(pane,'img').length,0); assert.equal(tags(pane,'button').length,1);
});

test('reference loading errors permit retry and stale responses cannot replace a changed result', async () => {
  const pane=new Node('div'), tool={content:[{type:'resource',uri:'host-content:/a'}]};
  renderToolOutput(pane,tool,{loadContent:async()=>{throw Error('SECRET');}});
  const button=tags(pane,'button')[0]; await button.onclick(); assert.equal(button.disabled,false); assert(!text(pane).includes('SECRET'));
  let release; renderToolOutput(pane,tool,{loadContent:()=>new Promise(resolve=>{release=resolve;})});
  const pending=button.onclick(); tool.content=[{type:'text',text:'replacement'}]; renderToolOutput(pane,tool);
  release({type:'text',text:'obsolete'}); await pending; assert.match(text(pane),/replacement/); assert(!text(pane).includes('obsolete'));
});

test('terminal/file edits render meaningful summaries and recursive envelopes are bounded', () => {
  const pane=new Node('div'); renderToolOutput(pane,{content:[{type:'terminal',title:'Tests',result:{preview:'ok ./pkg/test',exitCode:0}},{type:'fileEdit',after:{uri:'file:///work/a.go'},diff:{added:4,removed:2}}]});
  assert.match(text(pane),/ok \.\/pkg\/test/); assert.match(text(pane),/Exit code: 0/); assert.match(text(pane),/\+4 \/ −2/);
  assert(resultBlocks(Array.from({length:1000},()=>({type:'text',text:'x'}))).length<=257);
});

test('timeline keeps arguments/raw result separate and tool/agent expansion survives text updates', () => {
  const pane=new Node('div'), tool={toolCallId:'tool',toolName:'read',status:'completed',toolInput:'{"path":"a.txt"}',content:[{type:'text',text:'File contents'}]};
  const chat={turns:[{id:'turn',responseParts:[{kind:'toolCall',toolCall:tool}]}]}; renderTimeline(pane,chat,{});
  const turn=pane.children[0], row=turn.steps.children[0];
  assert.equal(row.details.open,false); row.details.open=true; turn.agent.open=true;
  assert.match(text(row.input),/"path": "a.txt"/); assert.match(text(row.output),/File contents/); assert(!text(row.output).includes('toolCallId'));
  assert.match(row.raw.textContent,/"toolCallId": "tool"/);
  tool.content[0].text+=' updated'; renderTimeline(pane,chat,{});
  assert.equal(turn.steps.children[0],row); assert(row.details.open); assert(turn.agent.open); assert.match(text(row.output),/updated/);
  for (const [success,expected] of [[false,'false'],[true,'true'],[undefined,'']]) {
    tool.success=success; renderTimeline(pane,chat,{});
    assert.equal(row.summary.attrs['data-tool-success'],expected);
    assert(row.details.open); assert(turn.agent.open);
  }
});

test('always-allow forwards the advertised option once and waits for authoritative state',async()=>{
  const pane=new Node('div'),calls=[];
  const tool={toolCallId:'tool',status:'pending-confirmation',options:[
    {id:'once',label:'Allow once',kind:'approve'},
    {id:'session-command',label:'Always allow',kind:'approve'},
    {id:'deny',label:'Deny',kind:'deny'},
  ]};
  const turn={id:'turn',responseParts:[{kind:'toolCall',toolCall:tool}]},chat={activeTurn:turn};
  let release,state='pending';
  const context={actionable:true,operationState:()=>state,command:async(...args)=>{
    calls.push(args);return new Promise(resolve=>{release=resolve;});
  }};
  renderTimeline(pane,chat,context);
  const node=pane.children[0].prompts.children[0],button=node.buttons[1];
  const submitted=button.onclick();await button.onclick();
  assert.equal(calls.length,1);assert(node.buttons.every(b=>b.disabled));
  assert.deepEqual(calls[0],['tools/tool/confirmation','POST',{approved:true,turnId:'turn',selectedOptionId:'session-command'}]);
  release({id:'approval',state:'pending'});await submitted;
  assert(node.buttons.every(b=>b.disabled));
  turn.responseParts.push({kind:'markdown',id:'update',content:'Unrelated text'});
  renderTimeline(pane,chat,context);await button.onclick();
  assert.equal(calls.length,1);assert.match(node.feedback.textContent,/waiting for current tool state/);
  state='failed';renderTimeline(pane,chat,context);
  assert(node.buttons.every(b=>!b.disabled));assert.match(node.feedback.textContent,/Approval failed/);
  const retried=node.buttons[0].onclick();assert.equal(calls.length,2);
  state='pending';release({id:'approval-2',state:'pending'});await retried;
  assert(node.buttons.every(b=>b.disabled));
  tool.options=[{id:'session-url',label:'Always allow URL',kind:'approve'}];
  renderTimeline(pane,chat,context);
  assert.equal(node.confirmationPending,null);assert.equal(node.buttons[0].disabled,false);
});

test('a definite approval rejection permits an intentional retry',async()=>{
  const pane=new Node('div'),chat={activeTurn:{id:'turn',responseParts:[{kind:'toolCall',toolCall:{toolCallId:'tool',status:'pending-confirmation'}}]}};
  let calls=0;
  renderTimeline(pane,chat,{actionable:true,command:async()=>{calls++;throw Object.assign(Error('Not permitted'),{status:403});}});
  const node=pane.children[0].prompts.children[0];
  await node.buttons[0].onclick();
  assert(node.buttons.every(b=>!b.disabled));assert.equal(node.feedback.textContent,'Not permitted');
  await node.buttons[0].onclick();assert.equal(calls,2);
});

test('conflicted or ambiguous approvals stay disabled without automatic retries',async()=>{
  for(const status of [409,undefined]) {
    const pane=new Node('div'),tool={toolCallId:'tool',status:'pending-confirmation'},chat={activeTurn:{id:'turn',responseParts:[{kind:'toolCall',toolCall:tool}]}};
    let calls=0;
    const context={actionable:true,command:async()=>{calls++;throw Object.assign(Error('Reconcile state'),{status});}};
    renderTimeline(pane,chat,context);
    const node=pane.children[0].prompts.children[0];
    await node.buttons[0].onclick();
    renderTimeline(pane,chat,context);await node.buttons[0].onclick();
    assert.equal(calls,1);assert(node.buttons.every(b=>b.disabled));
    if(status===409)assert.match(node.feedback.textContent,/already handled/);
  }
});
