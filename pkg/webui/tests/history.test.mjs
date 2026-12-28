import test from 'node:test';
import assert from 'node:assert/strict';
import {isPrepend,captureHistoryAnchor,restoreHistoryAnchor,createHistory} from '../static/js/history.js';

function geometry(){
  const pane={scrollTop:1000,scrollHeight:3000,getBoundingClientRect:()=>({top:0,bottom:500})};
  const node={offset:1000,isConnected:true,getBoundingClientRect(){return {top:this.offset-pane.scrollTop,bottom:this.offset-pane.scrollTop+400,height:400};}};
  const container={children:[node],_keys:new Map([['existing',node]]),querySelectorAll:()=>[node],isConnected:true};return {pane,node,container};
}
const control=()=>({textContent:'',hidden:true,disabled:true});

test('prepended turns preserve the visible keyed row, appends/reset do not fake a prepend',()=>{
  const {pane,node,container}=geometry(),anchor=captureHistoryAnchor(pane,container);
  node.offset+=600;pane.scrollHeight+=600;container._keys=new Map([['older',{}],['existing',node]]);
  assert(restoreHistoryAnchor(anchor));assert.equal(node.getBoundingClientRect().top,0);assert.equal(pane.scrollTop,1600);
  assert(isPrepend({turns:[{id:'existing'}]},{turns:[{id:'older'},{id:'existing'}]}));
  assert.equal(isPrepend({turns:[{id:'existing'}]},{turns:[{id:'existing'},{id:'new'}]}),false);
  assert.equal(isPrepend({turns:[{id:'existing'}]},{turns:[{id:'reset'}]}),false);
  node.isConnected=false;assert.equal(restoreHistoryAnchor(anchor,true),false);
});

test('history controls hide at exhaustion and deduplicate pending requests',async()=>{
  const button=control(),controls=control(),status=control();let state={scope:'root',path:'host/chat',ready:true,cursor:'opaque'},release,requests=0,applied;
  const ui=createHistory({button,controls,status,getState:()=>state,request:()=>{requests++;return new Promise(resolve=>{release=resolve;});},apply:snapshot=>{applied=snapshot;state={...state,cursor:snapshot.turnsNextCursor};},onChange:()=>ui.render()});
  ui.render();assert.equal(controls.hidden,false);assert.equal(button.disabled,false);
  const first=button.onclick();await button.onclick();assert.equal(requests,1);assert(button.disabled);
  release({turns:[{id:'older'}],turnsNextCursor:null});await first;
  assert.equal(applied.turns[0].id,'older');assert(controls.hidden);assert(button.disabled);
});

test('child history uses its own cursor/path and retains a child anchor during completion',async()=>{
  const {pane,node,container}=geometry(),root={...container,_keys:new Map([['root',{}]])};
  const button=control(),controls=control(),status=control();let release;
  const ui=createHistory({button,controls,status,getState:()=>({scope:'root',ready:true}),request:(path,cursor)=>{assert.equal(path,'child/path');assert.equal(cursor,'child-cursor');return new Promise(resolve=>{release=resolve;});},apply:()=>{},onChange:()=>ui.render()});
  const pending=ui.load({scope:'child',path:'child/path',cursor:'child-cursor',ready:true},container);
  const anchor=ui.beforeRender(pane,root);assert.equal(anchor.container,container);assert(anchor.force);
  node.offset+=300;pane.scrollHeight+=300;assert(ui.afterRender(anchor));assert.equal(node.getBoundingClientRect().top,0);
  release({});await pending;
  const settling=ui.beforeRender(pane,root);assert.equal(settling.container,container);assert(settling.force);
});

test('failed reads retain cursor and report errors without treating history as draft delivery',async()=>{
  const button=control(),controls=control(),status=control();
  const ui=createHistory({button,controls,status,getState:()=>({scope:'root',path:'path',cursor:'opaque',ready:true}),request:async()=>{throw Error('Delivery unknown');},apply:()=>assert.fail('must not invent a page'),onChange:()=>ui.render()});
  await ui.load();assert.equal(button.disabled,false);assert.equal(controls.hidden,false);assert.match(status.textContent,/older turns/);assert(!status.textContent.includes('draft'));
});

test('Advanced history shortcut shares pending/cursor state and reveals only the current view',async()=>{
  const button=control(),menuButton=control(),controls=control(),status=control();let state={scope:'root',generation:1,path:'path',cursor:'older',ready:true},release,calls=0,revealed=0;
  const ui=createHistory({button,menuButton,controls,status,getState:()=>state,request:()=>{calls++;return new Promise(resolve=>release=resolve);},apply:()=>{state={...state,cursor:null};},onChange:()=>ui.render(),onReveal:()=>revealed++});
  ui.render();assert.equal(menuButton.disabled,false);
  const loading=menuButton.onclick();await button.onclick();assert.equal(calls,1);assert(button.disabled&&menuButton.disabled);
  release({});await loading;assert.equal(revealed,1);assert(menuButton.disabled);assert.match(menuButton.title,/not advertising/);
  state={...state,cursor:'next'};ui.render();const late=menuButton.onclick();state={...state,generation:2};release({});await late;assert.equal(revealed,1);
});
