import test from 'node:test';
import assert from 'node:assert/strict';
import {createFileTree,sortedEntries} from '../static/js/file-tree.js';

class Node {
  constructor(tag){this.tagName=tag.toUpperCase();this.children=[];this.attrs={};this.isConnected=true;this.textContent='';}
  append(...nodes){for(const node of nodes){node.parentElement=this;this.children.push(node);}}
  replaceChildren(...nodes){for(const node of this.children)node.parentElement=null;this.children=[];this.append(...nodes);}
  setAttribute(key,value){this.attrs[key]=value;}
  removeAttribute(key){delete this.attrs[key];}
  set innerHTML(_){throw new Error('Tree must use literal DOM text');}
}
globalThis.document={createElement:tag=>new Node(tag)};
const tick=()=>new Promise(resolve=>setImmediate(resolve));
function nodes(root){return [root,...root.children.flatMap(nodes)];}
function button(ui,text){return nodes(ui.container).find(n=>n.tagName==='BUTTON'&&n.textContent===text);}
function checkbox(ui,path){return nodes(ui.container).find(n=>n.tagName==='INPUT'&&n.title===path);}
function folder(ui,path){return nodes(ui.container).find(n=>n.tagName==='SUMMARY'&&n.title===path).parentElement;}
function choose(check,value=true){check.checked=value;check.onchange();}

test('explorer sorts folders first naturally and rejects invalid entry names without mutating input',()=>{
 const entries=[{name:'file10',type:'file'},{name:'file2',type:'file'},{name:'z-folder',type:'directory'},{name:'../escape',type:'file'},{name:'..',type:'directory'},{name:'bad\\name',type:'file'}];
 assert.deepEqual(sortedEntries(entries).map(e=>e.name),['z-folder','file2','file10']);assert.equal(entries[0].name,'file10');
});

test('folders load lazily once, selection survives collapse and downloads span sibling folders',async()=>{
 const calls=[],downloads=[],opened=[];
 const ui=createFileTree({roots:['/workspace'],status:{},current:()=>true,
   request:async body=>{calls.push(body);return body.path?[{name:'b.txt',type:'file'}]:[{name:'nested',type:'directory'},{name:'a.txt',type:'file'}];},
   download:async(root,paths)=>downloads.push({root,paths}),openFile:async(root,path,live)=>{assert(live());opened.push({root,path});}});
 ui.mount();await tick();assert.deepEqual(calls,[{root:0,path:''}]);
 const file=nodes(ui.container).find(n=>n.tagName==='BUTTON'&&n.title==='a.txt');await file.onclick();assert.deepEqual(opened,[{root:0,path:'a.txt'}]);assert.equal(checkbox(ui,'a.txt').checked,false);
 choose(checkbox(ui,'a.txt'));assert.equal(opened.length,1);
 const nested=folder(ui,'nested');nested.open=true;nested.ontoggle();nested.ontoggle();await tick();assert.equal(calls.length,2);
 choose(checkbox(ui,'nested/b.txt'));nested.open=false;nested.ontoggle();nested.open=true;nested.ontoggle();await tick();assert.equal(calls.length,2);
 assert(checkbox(ui,'a.txt').checked);assert(checkbox(ui,'nested/b.txt').checked);
 await button(ui,'Download selected').onclick();assert.deepEqual(downloads,[{root:0,paths:['a.txt','nested/b.txt']}]);
 button(ui,'Refresh files').onclick();await tick();assert.equal(calls.length,4);assert(folder(ui,'nested').open);assert(checkbox(ui,'a.txt').checked);assert(checkbox(ui,'nested/b.txt').checked);
 button(ui,'Clear selection').onclick();assert.equal(button(ui,'Download selected').disabled,true);assert.equal(checkbox(ui,'a.txt').checked,false);
});

test('switching roots fences delayed listings and clears previous-root selection',async()=>{
 let release;
 const ui=createFileTree({roots:['/first','/second'],status:{},current:()=>true,
   request:body=>body.root===0?new Promise(resolve=>release=resolve):Promise.resolve([{name:'new.txt',type:'file'}]),download:async()=>{}});
 ui.mount();await tick();const select=nodes(ui.container).find(n=>n.tagName==='SELECT');select.value='1';select.onchange();await tick();
 release([{name:'old.txt',type:'file'}]);await tick();assert(checkbox(ui,'new.txt'));assert.equal(checkbox(ui,'old.txt'),undefined);
});

test('selection is bounded to 32 files and stale controls cannot download',async()=>{
 let current=true,downloads=0;const status={};
 const ui=createFileTree({roots:['/workspace'],status,current:()=>current,request:async()=>Array.from({length:33},(_,i)=>({name:`file${i}`,type:'file'})),download:async()=>downloads++});
 ui.mount();await tick();for(let i=0;i<33;i++)choose(checkbox(ui,`file${i}`));
 assert.equal(checkbox(ui,'file32').checked,false);assert.match(status.textContent,/32/);current=false;await button(ui,'Download selected').onclick();assert.equal(downloads,0);
});
