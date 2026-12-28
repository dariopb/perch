import test from 'node:test';
import assert from 'node:assert/strict';
import {webcrypto} from 'node:crypto';
import {readFile} from 'node:fs/promises';
import {Drafts} from '../static/js/core.js';
import {photoDimensions,smallPhoto,prepareAttachment,checkAttachments,wireAttachments,createAttachments} from '../static/js/attachments.js';

globalThis.crypto=webcrypto;
class Node {
  constructor(tag) { this.tagName=tag;this.children=[];this.parentNode=null;this.textContent='';this.attrs={};this.files=[]; }
  append(...nodes){for(const node of nodes)this.insertBefore(node,null);}
  insertBefore(node,before){node.remove();this.children.splice(before?this.children.indexOf(before):this.children.length,0,node);node.parentNode=this;}
  remove(){if(this.parentNode){const list=this.parentNode.children;list.splice(list.indexOf(this),1);this.parentNode=null;}}
  setAttribute(k,v){this.attrs[k]=v;}
  click(){this.clicked=true;}
  set innerHTML(_){throw Error('Unsafe HTML');}
}
globalThis.document={createElement:tag=>new Node(tag)};
globalThis.FileReader=class{readAsDataURL(blob){blob.arrayBuffer().then(bytes=>{this.result=`data:${blob.type};base64,${Buffer.from(bytes).toString('base64')}`;this.onload();});}};
const file=(text,name,type)=>Object.assign(new Blob([text],{type}),{name});
const attachment=(id,size=3)=>({id,label:id+'.txt',contentType:'text/plain',data:'YWJj',size});

test('camera photos are resized, compressed below 256 KiB and decoded resources closed',async()=>{
  assert.deepEqual(photoDimensions(4000,3000),{width:1280,height:960});
  assert.deepEqual(photoDimensions(600,800),{width:600,height:800});
  const attempts=[];let closed=false;
  const blob=await smallPhoto({type:'image/jpeg',size:5e6},{decode:async()=>({width:4000,height:3000,close(){closed=true;}}),createCanvas:()=>{
    const canvas={width:0,height:0,getContext:()=>({fillRect(){},drawImage(){}}),toBlob(callback,type,quality){attempts.push([this.width,this.height,type,quality]);callback(new Blob([new Uint8Array(Math.ceil(this.width*this.height*quality*.8))],{type}));}};return canvas;
  }});
  assert(blob.size<=256*1024);assert.equal(blob.type,'image/jpeg');assert(closed);
  assert(attempts.every(([w,h])=>w<=1280&&h<=1280));assert(attempts.length>1);
  await assert.rejects(smallPhoto({size:26*1024*1024}),/25 MiB/);
  assert.throws(()=>photoDimensions(100000,100000),/dimensions/);
});

test('documents encode locally with bounded sizes and wire data excludes browser-only IDs',async()=>{
  const prepared=await prepareAttachment(file('private document','note.txt','text/plain'));
  assert.equal(Buffer.from(prepared.data,'base64').toString(),'private document');
  assert.equal(prepared.size,16);assert.equal(prepared.contentType,'text/plain');
  assert.deepEqual(Object.keys(wireAttachments([prepared])[0]),['label','contentType','data']);
  await assert.rejects(prepareAttachment(file('x'.repeat(512*1024+1),'large.pdf','application/pdf')),/512 KiB/);
  await assert.rejects(prepareAttachment(file('run','bad.exe','application/x-executable')),/Choose a photo/);
  await assert.rejects(prepareAttachment(file('<svg/>','bad.svg','image/svg+xml')),/SVG/);
  await assert.rejects(prepareAttachment(file('x','bad.__proto__','')),/Choose a photo/);
  assert.equal((await prepareAttachment(file('text','note.txt',''))).contentType,'text/plain');
  await assert.rejects(prepareAttachment(file('','empty.txt','text/plain')),/empty/);
  assert.throws(()=>checkAttachments(Array.from({length:5},(_,i)=>attachment(String(i)))),/at most 4/);
  assert.throws(()=>checkAttachments([attachment('a',512*1024),attachment('b')] ),/512 KiB/);
});

test('scoped async attachments, previews and removal stay local and do not cross chats',async()=>{
  const drafts=new Drafts(),nodes=Object.fromEntries(['button','filesInput','cameraInput','list','status','fields'].map(name=>[name,new Node(name)]));
  let scope='a',release,modal;const prepared=attachment('private');
  const ui=createAttachments({...nodes,getScope:()=>scope,getDraft:key=>drafts.get(key),onChange:()=>ui.render(true),prepare:()=>new Promise(resolve=>{release=resolve;}),openDialog:(title,build,action)=>{modal={title,action};build();},closeDialog:()=>{}});
  ui.render(true);nodes.button.onclick();assert.equal(modal.action,null);
  assert.equal(nodes.fields.children[0].textContent,'Choose photo / document');assert.equal(nodes.fields.children[1].textContent,'Take photo');
  nodes.fields.children[0].onclick();assert(nodes.filesInput.clicked);
  nodes.filesInput.files=[{}];const pending=nodes.filesInput.onchange();assert(ui.busy());
  scope='b';ui.render(true);assert.equal(nodes.list.hidden,true);assert.equal(ui.busy(),false);
  release(prepared);await pending;
  assert.deepEqual(drafts.get('a').attachments,[prepared]);assert.deepEqual(drafts.get('b').attachments,[]);
  scope='a';ui.render(true);assert.equal(nodes.list.children.length,1);
  nodes.list.children[0].removeButton.onclick();assert.deepEqual(drafts.get('a').attachments,[]);
});

test('acceptance clears only submitted files and failure restores them without erasing newer edits',()=>{
  const drafts=new Drafts(),a=attachment('a'),b=attachment('b');
  drafts.get('chat').text='sent';drafts.get('chat').attachments=[a,b];
  drafts.accepted('chat','sent',{id:'op',state:'pending'},[a]);
  assert.deepEqual(drafts.get('chat').attachments,[b]);
  drafts.get('chat').text='new text';drafts.outcome({id:'op',state:'failed'});
  assert.equal(drafts.get('chat').text,'new text');assert.deepEqual(drafts.get('chat').attachments,[b,a]);
  drafts.accepted('chat','new text',{id:'confirmed',state:'confirmed'},[a,b]);assert.deepEqual(drafts.get('chat').attachments,[]);
  assert.deepEqual(drafts.get('other chat').attachments,[]);
});

test('pasted images reuse scoped attachment preparation without intercepting text or sending files',async()=>{
  const drafts=new Drafts(),nodes=Object.fromEntries(['button','filesInput','cameraInput','pasteTarget','list','status','fields'].map(name=>[name,new Node(name)]));
  let scope='a',release;
  const prepared=attachment('pasted');
  const ui=createAttachments({...nodes,getScope:()=>scope,getDraft:key=>drafts.get(key),onChange:()=>ui.render(true),
    prepare:()=>new Promise(resolve=>{release=resolve;})});
  ui.render(true);
  let prevented=false;
  const paste=items=>nodes.pasteTarget.onpaste({clipboardData:{items},preventDefault(){prevented=true;}});
  paste([{kind:'string',type:'text/plain'}]);assert.equal(prevented,false);
  const pending=paste([{kind:'file',type:'image/png',getAsFile:()=>file('image','pasted.png','image/png')}]);
  assert(prevented);assert(ui.busy());
  scope='b';ui.render(true);release(prepared);await pending;
  assert.deepEqual(drafts.get('a').attachments,[prepared]);assert.deepEqual(drafts.get('b').attachments,[]);
  scope='a';drafts.get(scope).attachments=Array.from({length:4},(_,i)=>attachment(String(i)));
  await paste([{kind:'file',type:'image/png',getAsFile:()=>({})}]);
  assert.match(nodes.status.textContent,/at most 4/);
  assert.equal(drafts.get(scope).attachments.length,4);
  ui.render(false);prevented=false;
  paste([{kind:'file',type:'image/png',getAsFile:()=>({})}]);assert.equal(prevented,false);
});

test('plus is adjacent to Submit, uses turn-combo background, and camera uses native capture',async()=>{
  const html=await readFile(new URL('../templates/shell.html',import.meta.url),'utf8'),css=await readFile(new URL('../static/css/app.css',import.meta.url),'utf8');
  assert.match(html,/id="send"[^>]*>Submit<\/button><button id="attach-file"/);
  assert.match(html,/id="attachment-camera"[^>]*type="file"[^>]*capture="environment"/);
  assert.match(css,/\.composer \.attach-file \{ background:var\(--bg-surface-elevated\)/);
});
