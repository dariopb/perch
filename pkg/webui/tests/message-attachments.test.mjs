import test from 'node:test';
import assert from 'node:assert/strict';
import {renderMessageAttachments,attachmentPreview} from '../static/js/message-attachments.js';

class Node{
  constructor(tag){this.tagName=tag;this.children=[];this.parentNode=null;this.textContent='';this.attrs={};this.isConnected=true;}
  append(...nodes){for(const node of nodes)this.insertBefore(node,null);}
  insertBefore(node,before){node.remove();this.children.splice(before?this.children.indexOf(before):this.children.length,0,node);node.parentNode=this;}
  remove(){if(this.parentNode){const list=this.parentNode.children;list.splice(list.indexOf(this),1);this.parentNode=null;}}
  setAttribute(k,v){this.attrs[k]=v;}removeAttribute(k){delete this.attrs[k];}
  set innerHTML(_){throw Error('File previews must use text/DOM APIs');}
}
globalThis.document={createElement:tag=>new Node(tag)};
const png='iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAusB9Wl6kjwAAAAASUVORK5CYII=';
const embedded=(mime,data,label='uploaded')=>({type:'embeddedResource',contentType:mime,data,label});
const b64=text=>Buffer.from(text).toString('base64');
const tick=()=>new Promise(resolve=>setTimeout(resolve,0));
const context={turnId:'turn',chatHandle:'chat',attachmentURL:(turn,index)=>`http://localhost/client/api/v1/turns/${turn}/attachments/${index}/file`};

test('independent clients render snapshot images and click previews without local upload state',async()=>{
  const file=embedded('image/png',png,'photo.png'),a=new Node('div'),b=new Node('div'),opened=[];
  renderMessageAttachments(a,[file],{...context,openAttachment:(...args)=>opened.push(args)});renderMessageAttachments(b,[file],context);
  const row=a.children[0],thumbnail=row.head.children[0];
  assert.equal(thumbnail.tagName,'img');assert.equal(thumbnail.src,'data:image/png;base64,'+png);
  assert.equal(b.children[0].head.children[0].src,thumbnail.src);
  await row.head.onclick();assert.equal(opened[0][0].kind,'image');assert.equal(opened[0][1],'photo.png');
  renderMessageAttachments(a,[file],context);assert.equal(a.children[0].head.children[0],thumbnail);
});

test('referenced images load by owning turn/index only; audio loads on click and opens a player',async()=>{
  const pane=new Node('div'),reads=[],opened=[];
  const files=[{type:'resource',uri:'zot-attachment:/image',label:'photo',contentType:'image/png'},{type:'resource',uri:'zot-attachment:/audio',label:'sound',contentType:'audio/wav'}];
  const ctx={...context,loadAttachment:async(turn,index,chat)=>{reads.push([turn,index,chat]);return index===0?embedded('image/png',png):embedded('audio/wav',b64('RIFF0000WAVE'));},openAttachment:(...args)=>opened.push(args)};
  renderMessageAttachments(pane,files,ctx);await tick();
  assert.deepEqual(reads,[['turn',0,'chat']]);assert.equal(pane.children[0].head.children[0].tagName,'img');
  assert.equal(pane.children[1].head.children[0].textContent,'♫');await pane.children[1].head.onclick();
  assert.deepEqual(reads[1],['turn',1,'chat']);assert.equal(opened[0][0].kind,'audio');
  renderMessageAttachments(pane,files,ctx);await tick();assert.equal(reads.length,2);
});

test('text previews are literal and exact; PDF/Office/unknown files use authorized native links',async()=>{
  const pane=new Node('div'),opened=[],text='<script>bad()</script>\n{"id":9007199254740993}';
  renderMessageAttachments(pane,[embedded('text/plain',b64(text),'note.txt'),embedded('application/pdf',b64('%PDF-1.4'),'file.pdf'),{type:'resource',uri:'https://SECRET.invalid/private.docx',contentType:'application/vnd.openxmlformats-officedocument.wordprocessingml.document',label:'file.docx'}],{...context,openAttachment:p=>opened.push(p)});
  await pane.children[0].head.onclick();assert.equal(opened[0].text,text);
  assert.equal(pane.children[1].head.tagName,'a');assert.equal(pane.children[1].head.target,'_blank');assert.equal(pane.children[1].head.rel,'noopener noreferrer');
  assert(pane.children[2].head.href.startsWith('http://localhost/client/api/'));assert(!pane.children[2].head.href.includes('SECRET'));
  assert.equal(attachmentPreview(embedded('application/json',b64('{"id":9007199254740993}'))).text,'{"id":9007199254740993}');
});

test('SVG/HTML never become active images/documents; malformed and oversized previews fail safely',async()=>{
  const pane=new Node('div');renderMessageAttachments(pane,[embedded('image/svg+xml',b64('<svg onload="bad()"/>'),'bad.svg'),embedded('text/html',b64('<img onerror="bad()">'),'bad.html')],context);
  assert.equal(pane.children[0].head.tagName,'a');assert(pane.children[0].download.href.endsWith('?download=1'));
  assert.equal(pane.children[1].head.children[0].tagName,'span');assert.equal(attachmentPreview(embedded('text/html',b64('<script>bad()</script>'))).text,'<script>bad()</script>');
  assert.throws(()=>attachmentPreview(embedded('image/png','%%%')),/invalid/);
  assert.throws(()=>attachmentPreview(embedded('image/png',b64('not an image'))),/format/);
  assert.throws(()=>attachmentPreview(embedded('image/png','a'.repeat(6*1024*1024))),/4 MiB/);
});

test('failed resource reads do not storm on rerenders; stale recovery retries and removed responses are fenced',async()=>{
  const pane=new Node('div'),file={type:'resource',contentType:'image/png',uri:'zot-attachment:/file'},ctx={...context};let calls=0;
  ctx.loadAttachment=async()=>{calls++;throw {status:404,message:'SECRET'};};
  renderMessageAttachments(pane,[file],ctx);await tick();
  for(let i=0;i<5;i++)renderMessageAttachments(pane,[file],ctx);
  await tick();assert.equal(calls,1);assert(!pane.children[0].feedback.textContent.includes('SECRET'));
  renderMessageAttachments(pane,[file],{...ctx,stale:true});renderMessageAttachments(pane,[file],ctx);await tick();assert.equal(calls,2);
  let release;ctx.loadAttachment=()=>new Promise(resolve=>{release=resolve;});
  renderMessageAttachments(pane,[file],ctx);
  const pending=pane.children[0].head.onclick();renderMessageAttachments(pane,[],ctx);release(embedded('image/png',png));await pending;assert.equal(pane.children.length,0);
});
