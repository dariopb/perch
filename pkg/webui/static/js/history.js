import {setText} from './core.js';

export function isPrepend(before,after) {
  if(!before||!after)return false;
  const first=before.turns?.[0]?.id;
  if(first)return (after.turns || []).findIndex(turn=>turn.id===first)>0;
  return !!before.turnsNextCursor && before.turnsNextCursor!==after.turnsNextCursor && !!after.turns?.length;
}

export function captureHistoryAnchor(pane,container) {
  if(!pane?.getBoundingClientRect||!container)return null;
  const viewport=pane.getBoundingClientRect(),nodes=container.querySelectorAll?Array.from(container.querySelectorAll('.turn-group')):Array.from(container.children || []);
  let node=null;
  for(const candidate of nodes){
    const rect=candidate.getBoundingClientRect?.();if(!rect||rect.height===0||rect.bottom<=viewport.top||rect.top>=viewport.bottom)continue;
    if(!node||rect.top<=viewport.top)node=candidate;
  }
  node ||= container.children?.[container.children.length-1];
  return {pane,container,node,offset:node?.getBoundingClientRect?.().top-viewport.top,
    top:pane.scrollTop,height:pane.scrollHeight,first:Array.from(container._keys?.keys() || [])[0]};
}
export function restoreHistoryAnchor(anchor,force=false) {
  if(!anchor)return false;
  const {pane,container,node}=anchor,keys=Array.from(container._keys?.keys() || []);
  const prepend=anchor.first!==undefined&&keys.indexOf(anchor.first)>0;
  if(!force&&!prepend || node?.isConnected===false)return false;
  if(node&&Number.isFinite(anchor.offset))pane.scrollTop+=node.getBoundingClientRect().top-pane.getBoundingClientRect().top-anchor.offset;
  else pane.scrollTop=anchor.top+pane.scrollHeight-anchor.height;
  return true;
}

// HTTP history is read-only, but explicit POST preserves browser CSRF/origin
// protections. Never concatenate an empty RPC response into local message state.
export function createHistory({button,menuButton,controls,status,getState,request,apply,onChange,onError,onReveal}) {
  const pending=new Map(),errors=new Map(),settling=new Map();
  async function load(state=getState(),container) {
    state={...state,viewScope:getState().scope};
    if(!state.ready||typeof state.cursor!=='string'||!state.cursor||pending.has(state.scope))return;
    pending.set(state.scope,{viewScope:state.viewScope,container});errors.delete(state.scope);onChange();
    try { const snapshot=await request(state.path,state.cursor);apply(snapshot,state);return true; }
    catch(error){errors.set(state.scope,error.status?error.message:'Could not load older turns. Refresh the connection and retry.');onError?.(error);}
    finally{pending.delete(state.scope);settling.set(state.viewScope,container);onChange();}
  }
  button.onclick=()=>load();
  if(menuButton)menuButton.onclick=async()=>{
    const state=getState(),loaded=await load(),latest=getState();
    if(loaded && latest.scope===state.scope && latest.generation===state.generation)onReveal?.();
  };
  return {
    load,
    busy:scope=>pending.has(scope),
    error:scope=>errors.get(scope),
    preserve:()=>settling.set(getState().scope,null),
    beforeRender(pane,container,snapshot){
      const scope=getState().scope,task=Array.from(pending.values()).find(task=>task.viewScope===scope);
      const first=container?._keys?.keys().next().value;
      const prepend=first!==undefined&&((snapshot?.turns || []).findIndex(turn=>turn.id===first)>0 || snapshot?.activeTurn?.id===first&&(snapshot?.turns?.length || 0)>0);
      if(!task&&!settling.has(scope)&&!prepend)return null;
      const target=task?.container || settling.get(scope);
      const anchor=captureHistoryAnchor(pane,target?.isConnected!==false&&target || container);
      if(anchor)anchor.force=!!task||settling.has(scope);
      return anchor;
    },
    afterRender(anchor){
      const restored=restoreHistoryAnchor(anchor,anchor?.force);
      settling.delete(getState().scope);return restored;
    },
    render(){
      const state=getState(),busy=pending.has(state.scope),error=errors.get(state.scope),cursor=typeof state.cursor==='string'&&!!state.cursor;
      controls.hidden=!cursor&&!busy&&!error;button.disabled=!state.ready||!cursor||busy;
      setText(button,busy?'Loading older turns…':'Load older turns');
      if(menuButton){
        menuButton.disabled=button.disabled;
        setText(menuButton,busy?'Loading older entries…':'Load older chat entries');
        menuButton.title=cursor?'Read-only history; does not submit a model turn.':'The host is not advertising another page of history.';
      }
      setText(status,error || '');status.hidden=!error;
    },
  };
}
