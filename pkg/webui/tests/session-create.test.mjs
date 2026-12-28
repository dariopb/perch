import test from 'node:test';
import assert from 'node:assert/strict';
import {buildSessionCreation} from '../static/js/session-create.js';

class Node{
 constructor(tag){this.tagName=tag;this.children=[];this.attrs={};this.textContent='';this.value='';}
 append(...nodes){for(const node of nodes){node.parentNode=this;this.children.push(node);}}
 replaceChildren(...nodes){for(const n of this.children)n.parentNode=null;this.children=[];this.append(...nodes);}
 setAttribute(k,v){this.attrs[k]=v;}
 set innerHTML(_){throw Error('Unsafe agent markup');}
}
globalThis.document={createElement:tag=>new Node(tag)};
const catalog={hostId:'host-b',generation:1,agents:[{provider:'zot',name:'Zot',multipleWorkingDirectories:true},{provider:'copilot',name:'GitHub Copilot <script>literal</script>',multipleWorkingDirectories:false}]};
function fixture(respond=()=>catalog){
 const fields=new Node('div'),calls=[];
 const field=(name,value='',type='text')=>{const label=new Node('label');label.textContent=name;const input=new Node(type==='textarea'?'textarea':'input');input.value=value;label.append(input);fields.append(label);return input;};
 const ui=buildSessionCreation({fields,field,jsonObject:n=>JSON.parse(n.value),hostID:'host-b',path:'hosts/host-b',getHost:()=>({label:'Host B',status:'connected'}),request:async(path,method='GET',body)=>{calls.push({path,method,body});return method==='GET'?respond():{schema:{properties:{}}};},command:async(...args)=>calls.push({command:args})});
 const input=name=>fields.children.find(n=>n.tagName==='label'&&n.textContent===name).children[0];
 return {fields,calls,ui,input};
}
test('creation offers only clicked-host agents, requires an explicit multi-agent choice and never logs in to Copilot',async()=>{
 const f=fixture();await f.ui.loaded;const agent=f.input('Agent');
 assert.equal(agent.tagName,'select');assert.equal(agent.value,'');assert.deepEqual(agent.children.map(n=>n.value),['','zot','copilot']);assert(agent.children[2].textContent.includes('<script>literal</script>'));
 await assert.rejects(f.ui.submit(),/Choose an agent/);
 agent.value='copilot';agent.onchange();assert(f.input('Configuration values (JSON object)').disabled);
 f.input('Title').value='A new Copilot session';f.input('Remote working directories, one absolute path or URI per line').value='/remote/project';
 await f.ui.submit();assert.deepEqual(f.calls.at(-1).command,['hosts/host-b/sessions','POST',{title:'A new Copilot session',provider:'copilot',workingDirectories:['/remote/project'],config:{}}]);
 assert(f.calls.filter(c=>!c.command).every(c=>c.method==='GET'));assert(f.fields.children[0].textContent.includes('Host B'));
});
test('directory capability and changed agent catalogue are checked again before creation',async()=>{
 const f=fixture();await f.ui.loaded;const agent=f.input('Agent');agent.value='copilot';agent.onchange();f.input('Remote working directories, one absolute path or URI per line').value='/one\n/two';
 await assert.rejects(f.ui.submit(),/one working directory/);assert(!f.calls.some(c=>c.command));
 agent.value='zot';agent.onchange();await f.ui.submit();assert(f.calls.at(-1).command);
 let read=0;const changed=fixture(()=>({...catalog,generation:++read}));await changed.ui.loaded;changed.input('Agent').value='zot';
 await assert.rejects(changed.ui.submit(),/connection changed/);assert(!changed.calls.some(c=>c.command));
});
test('one advertised agent is selected automatically; closing fences deferred discovery',async()=>{
 const single=fixture(()=>({...catalog,agents:[catalog.agents[0]]}));await single.ui.loaded;assert.equal(single.input('Agent').value,'zot');
 let release;const late=fixture(()=>new Promise(resolve=>release=resolve));late.fields.replaceChildren();release(catalog);await late.ui.loaded;assert.equal(late.fields.children.length,0);
});
