import test from 'node:test';
import assert from 'node:assert/strict';
import {renderContextDetails,wireContextDetails} from '../static/js/context-usage.js';

class Node {
  constructor() { this.children=[];this.attrs={};this.style={};this.hidden=true; }
  append(...nodes) { this.children.push(...nodes); }
  replaceChildren(...nodes) { this.children=nodes; }
  setAttribute(k,v) { this.attrs[k]=v; }
  getBoundingClientRect() { return {right:310,top:400,height:160}; }
}
globalThis.document={createElement:()=>new Node()};
globalThis.window={innerWidth:320};

test('context card renders exact counts, accessible bounded bar, and honest measurement details',()=>{
  const card=new Node();
  for (const [used,level] of [[0,'normal'],[750,'warning'],[900,'high'],[1100,'high']]) {
    renderContextDetails(card,{usedTokens:used,maxTokens:1000,measurement:'lastModelRequest'},true);
    assert.equal(card.children[2].children[0].textContent,`${used.toLocaleString()} / 1,000 tokens`);
    const bar=card.children[3];
    assert.equal(bar.value,Math.min(used,1000));assert.equal(bar.max,1000);
    assert.equal(bar.attrs['data-level'],level);assert.match(bar.attrs['aria-label'],/Context:/);
    assert.match(card.children[4].textContent,/last model request/);
    assert.match(card.children[5].textContent,/Stale/);
  }
  renderContextDetails(card,null,false);
  assert.equal(card.children[2].textContent,'Context unavailable');
  assert.equal(card.children.length,3);
});

test('context hover, keyboard dismissal, tap and live updates use the same reported state',()=>{
  const button=new Node(),popup=new Node();button.hidden=false;
  let usage={usedTokens:35_000,maxTokens:272_000},opened;
  const controller=wireContextDetails({button,popup,getState:()=>({usage,stale:false}),openDetails:value=>{opened=value;}});
  button.onmouseenter();assert.equal(popup.hidden,false);
  assert.equal(popup.children[2].children[0].textContent,'35,000 / 272,000 tokens');
  assert.equal(popup.style.left,'12px');assert.equal(popup.style.width,'296px');
  usage={usedTokens:40_000,maxTokens:272_000};controller.update();
  assert.equal(popup.children[3].value,40_000);
  button.onkeydown({key:'Escape'});assert.equal(popup.hidden,true);
  controller.update();assert.equal(popup.hidden,true);
  button.onfocus();assert.equal(popup.hidden,false);
  button.onclick();assert.equal(popup.hidden,true);assert.equal(opened.usage,usage);
  button.onmouseenter();button.hidden=true;controller.update();assert.equal(popup.hidden,true);
});
