import test from 'node:test';
import assert from 'node:assert/strict';
import {readFile} from 'node:fs/promises';
import {sessionChoice,pickerChoice,createSessionPickers} from '../static/js/session-pickers.js';

class Node {
  constructor(tag,text='') { this.tagName=tag;this.textContent=text;this.children=[];this.attrs={};this.value=''; }
  append(...nodes) { this.children.push(...nodes); }
  setAttribute(key,value) { this.attrs[key]=value; }
  set innerHTML(_) { throw Error('Unsafe HTML'); }
}
globalThis.document={createElement:tag=>new Node(tag)};
function fixture() {
  const config={schema:{properties:{
    model:{type:'string',title:'Model',enum:['model-a','model-b'],enumLabels:['Model A','Model B'],sessionMutable:true},
    reasoningEffort:{type:'string',title:'Reasoning effort',enum:['medium','high'],sessionMutable:true},
  }},values:{model:'model-a',reasoningEffort:'medium'}};
  let state={config,ready:true,scope:'host/session',generation:1,path:'hosts/host/sessions/session'};
  const modelButton=new Node('button'),reasoningButton=new Node('button'),permissionsButton=new Node('button'),fields=new Node('div'),calls=[];
  let modal;
  const controller=createSessionPickers({modelButton,reasoningButton,permissionsButton,fields,getState:()=>state,
    openDialog:(title,build,action,labels)=>{modal={title,select:build(),action,labels};},
    command:async(...args)=>{calls.push(args);},setDraftModel:id=>{state.draftModel=id;},
  });
  controller.render();
  return {config,modelButton,reasoningButton,permissionsButton,fields,calls,controller,get modal(){return modal;},get state(){return state;},set state(next){state=next;}};
}
const buttonText = button => button.children.map(node=>node.textContent).join(' ');

test('Copilot picker stages only a local per-chat turn model and does not invent reasoning support',async()=>{
  const f=fixture();f.state={...f.state,modelState:{canSelectPerTurn:true,canConfigure:false,model:{id:'cp-a',name:'Copilot A'},models:[{id:'cp-a',name:'Copilot A'},{id:'cp-b',name:'Copilot B'}]}};
  f.controller.render();assert(f.reasoningButton.disabled);assert.equal(f.modelButton.disabled,false);
  f.modelButton.onclick();assert(f.fields.children.some(n=>n.textContent.includes('local')));
  f.modal.select.value='"cp-b"';await f.modal.action(f.modal.select);assert.equal(f.state.draftModel,'cp-b');assert.equal(f.calls.length,0);f.controller.render();assert(buttonText(f.modelButton).includes('Copilot B'));
  f.modelButton.onclick();f.modal.select.value='""';await f.modal.action(f.modal.select);assert.equal(f.state.draftModel,'');assert.equal(f.calls.length,0);
});

test('current values and labels come from AHP session config, not hardcoded choices',()=>{
  const f=fixture();
  assert.equal(buttonText(f.modelButton),'◈ Model A'); assert.equal(buttonText(f.reasoningButton),'◇ medium');
  assert.equal(f.modelButton.disabled,false); assert.equal(f.reasoningButton.disabled,false);
  assert.equal(sessionChoice({schema:{properties:{model_id:{...f.config.schema.properties.model}}},values:{model_id:'model-b'}},'model').label,'Model B');
  assert.equal(sessionChoice({schema:{properties:{'reasoning-effort':{...f.config.schema.properties.reasoningEffort,default:'high'}}}},'reasoning').label,'high');
});

test('Copilot reasoning applies to the idle session while its model remains a local turn choice',async()=>{
  const f=fixture();
  f.state.modelState={canSelectPerTurn:true,canConfigure:true,reasoning:'medium',
    model:{id:'cp-a',configSchema:{properties:{reasoning:{type:'string',title:'Reasoning',enum:['medium','high'],enumLabels:['Medium','High']}}}},
    models:[{id:'cp-a'},{id:'cp-b'}]};
  f.controller.render();assert.equal(f.reasoningButton.disabled,false);assert.equal(buttonText(f.reasoningButton),'◇ Medium');
  f.reasoningButton.onclick();assert(f.fields.children.some(n=>n.textContent.includes('idle session')));
  f.modal.select.value='"high"';await f.modal.action(f.modal.select);
  assert.deepEqual(f.calls,[['hosts/host/sessions/session','PATCH',{inference:{reasoning:'high'}}]]);
  f.controller.render();assert.equal(buttonText(f.reasoningButton),'◇ Medium');
  f.state.modelState.reasoning='high';f.controller.render();assert.equal(buttonText(f.reasoningButton),'◇ High');
  f.modelButton.onclick();f.modal.select.value='"cp-b"';await f.modal.action(f.modal.select);
  assert.equal(f.state.draftModel,'cp-b');assert.equal(f.calls.length,1);
  f.state.modelState.canConfigure=false;f.reasoningButton.onclick();assert.equal(f.modal.labels.applyDisabled,true);
});

test('popup supplies advertised options and Cancel/Apply; cancel makes no request',()=>{
  const f=fixture(); f.modelButton.onclick();
  assert.equal(f.modal.title,'Change model'); assert.deepEqual(f.modal.labels,{cancel:'Cancel',apply:'Apply'});
  assert.deepEqual(f.modal.select.children.map(n=>[n.textContent,n.value]),[['Model A','"model-a"'],['Model B','"model-b"']]);
  assert.equal(f.modal.select.value,'"model-a"'); assert.equal(f.calls.length,0);
  // Closing the shared native dialog does not invoke its apply action.
  f.reasoningButton.onclick(); assert.deepEqual(f.modal.select.children.map(n=>n.textContent),['medium','high']); assert.equal(f.calls.length,0);
});

test('apply patches only the selected session field; labels await authoritative state',async()=>{
  const f=fixture(); f.modelButton.onclick(); f.modal.select.value='"model-b"'; await f.modal.action(f.modal.select);
  assert.deepEqual(f.calls,[['hosts/host/sessions/session','PATCH',{config:{model:'model-b'}}]]);
  f.controller.render(); assert.equal(buttonText(f.modelButton),'◈ Model A');
  f.config.values.model='model-b'; f.controller.render(); assert.equal(buttonText(f.modelButton),'◈ Model B');
  f.reasoningButton.onclick(); f.modal.select.value='"high"'; await f.modal.action(f.modal.select);
  assert.deepEqual(f.calls[1],['hosts/host/sessions/session','PATCH',{config:{reasoningEffort:'high'}}]);
});

test('unavailable, immutable, read-only and stale selectors cannot write',()=>{
  for(const kind of ['missing','immutable','readonly','stale','no-options']) {
    const f=fixture();
    if(kind==='missing') delete f.state.config;
    if(kind==='immutable') f.config.schema.properties.model.sessionMutable=false;
    if(kind==='readonly') f.config.schema.properties.model.readOnly=true;
    if(kind==='stale') f.state.ready=false;
    if(kind==='no-options') delete f.config.schema.properties.model.enum;
    f.controller.render(); assert(f.modelButton.disabled); f.modelButton.onclick(); assert.equal(f.modal,undefined); assert.equal(f.calls.length,0);
  }
});

test('apply fences changed session/value/mutability and rejects unadvertised options',async()=>{
  for(const change of [f=>f.state.scope='other/session',f=>f.state.generation++,f=>f.state.ready=false,f=>f.config.values.model='model-b',f=>f.config.schema.properties.model.readOnly=true]) {
    const f=fixture(); f.modelButton.onclick(); f.modal.select.value='"model-b"'; change(f);
    await assert.rejects(f.modal.action(f.modal.select),/Session configuration changed/); assert.equal(f.calls.length,0);
  }
  const f=fixture(); f.modelButton.onclick(); f.modal.select.value='"not-advertised"'; await assert.rejects(f.modal.action(f.modal.select),/advertised option/); assert.equal(f.calls.length,0);
  f.modal.select.value='"model-a"'; await f.modal.action(f.modal.select); assert.equal(f.calls.length,0);
});

test('selector preserves typed enum values and treats hostile labels as literal text',async()=>{
  const f=fixture(); f.config.schema.properties.reasoningEffort.enum=[1,2]; f.config.schema.properties.reasoningEffort.enumLabels=['<img onerror=bad>','Two']; f.config.values.reasoningEffort=1;
  f.reasoningButton.onclick(); assert.equal(f.modal.select.children[0].textContent,'<img onerror=bad>');
  f.modal.select.value='2'; await f.modal.action(f.modal.select); assert.equal(f.calls[0][2].config.reasoningEffort,2);
});

test('bridge running state and model-specific reasoning override unrelated session config/defaults',async()=>{
  const f=fixture();
  f.state.config=undefined;
  f.state.modelState={model:{id:'live',name:'Actual Model',configSchema:{properties:{reasoning:{title:'Reasoning',enum:['off','medium','high'],enumLabels:['Off','Medium','High'],default:'high'}}}},reasoning:'medium',models:[{id:'live',name:'Actual Model'},{id:'other',name:'Other Model'}]};
  f.controller.render();
  assert.equal(buttonText(f.modelButton),'◈ Actual Model'); assert.equal(buttonText(f.reasoningButton),'◇ Medium');
  f.modelButton.onclick(); assert.equal(f.modal.labels.applyDisabled,true);
  assert.deepEqual(f.modal.select.children.map(n=>n.textContent),['Actual Model','Other Model']);
  f.reasoningButton.onclick(); assert.equal(f.modal.labels.applyDisabled,true);
  assert.deepEqual(f.modal.select.children.map(n=>n.textContent),['Off','Medium','High']);
  assert.equal(f.modal.select.value,'"medium"');
  f.modal.select.value='"high"'; await assert.rejects(f.modal.action(f.modal.select),/configuration changed/); assert.equal(f.calls.length,0);
  f.state.modelState.reasoning=''; f.controller.render(); assert.equal(buttonText(f.reasoningButton),'◇ Off');
  f.state.modelState.reasoning='high'; f.controller.render(); assert.equal(buttonText(f.reasoningButton),'◇ High');
  f.state.modelState.canConfigure=true;
  f.reasoningButton.onclick(); assert.equal(f.modal.labels.applyDisabled,undefined);
  f.modal.select.value='"medium"'; await f.modal.action(f.modal.select);
  assert.deepEqual(f.calls[0],['hosts/host/sessions/session','PATCH',{inference:{reasoning:'medium'}}]);
  f.modelButton.onclick(); f.modal.select.value='"other"'; await f.modal.action(f.modal.select);
  assert.deepEqual(f.calls[1],['hosts/host/sessions/session','PATCH',{inference:{model:'other'}}]);
  f.state.modelState.model={id:'unlisted',name:'Unlisted Model'}; f.state.modelState.reasoning='custom';
  assert.equal(pickerChoice(f.state,'model').label,'Unlisted Model');
  assert.equal(pickerChoice(f.state,'reasoning').label,'custom');
});

test('buttons precede New turn and use compact transparent foreground styling',async()=>{
  const html=await readFile(new URL('../templates/shell.html',import.meta.url),'utf8'),css=await readFile(new URL('../static/css/app.css',import.meta.url),'utf8');
  assert(html.indexOf('id="session-model"')<html.indexOf('id="session-reasoning"')); assert(html.indexOf('id="session-reasoning"')<html.indexOf('id="mode"'));
  assert(html.indexOf('id="session-reasoning"')<html.indexOf('id="context-usage"'));
  assert(html.indexOf('id="context-usage"')<html.indexOf('id="mode"'));
  assert.match(html,/<button id="context-usage" type="button" class="composer-picker" aria-haspopup="dialog"/);
  assert.match(css,/\.composer \.composer-picker \{[^}]*background:transparent;[^}]*border-color:transparent/);
});

test('permission policy requires explicit acknowledgement and confirmed state, not a prompt or draft override',async()=>{
  const f=fixture();
  f.state.modelState={canSelectPerTurn:true,canConfigure:true,permissions:{value:'off',schema:{type:'string',enum:['off','auto','on'],enumLabels:['Manual','Assisted','Allow All']}}};
  f.controller.render();assert.equal(buttonText(f.permissionsButton),'⚿ Permissions: Manual');
  f.permissionsButton.onclick();
  assert.deepEqual(f.modal.select.children.map(n=>n.textContent),['Manual','Assisted','Allow All']);
  f.modal.select.value='"on"';
  await assert.rejects(f.modal.action(f.modal.select),/Confirm the session-wide/);assert.equal(f.calls.length,0);
  f.modal.select.permissionAcknowledgement.checked=true;
  await f.modal.action(f.modal.select);
  assert.deepEqual(f.calls,[['hosts/host/sessions/session','PATCH',{inference:{permissions:'on'}}]]);
  f.controller.render();assert.equal(buttonText(f.permissionsButton),'⚿ Permissions: Manual');
  f.state.modelState.permissions.value='on';f.controller.render();
  assert.equal(buttonText(f.permissionsButton),'⚿ Permissions: Allow All');
  assert.equal(f.state.draftModel,undefined);
  f.permissionsButton.onclick();f.modal.select.value='"invented"';
  await assert.rejects(f.modal.action(f.modal.select),/advertised option/);
  f.state.generation++;
  await assert.rejects(f.modal.action(f.modal.select),/configuration changed/);
});

test('permission controls stay unavailable without advertised support and respect read-only state',()=>{
  const f=fixture();f.controller.render();assert.equal(f.permissionsButton.disabled,true);
  f.state.modelState={canConfigure:true,permissions:{value:'off',schema:{type:'string',enum:['off','on'],readOnly:true}}};
  f.controller.render();f.permissionsButton.onclick();assert.equal(f.modal.labels.applyDisabled,true);
  delete f.state.modelState;
  f.config.schema.properties.permission_policy={type:'string',enum:['ask','allow'],sessionMutable:true};
  f.config.values.permission_policy='ask';f.controller.render();assert.equal(f.permissionsButton.disabled,false);
  assert.equal(pickerChoice(f.state,'permissions').key,'permission_policy');
});
