import {el} from './core.js';

export function sortedEntries(entries) {
  return entries.filter(e => e && ['file','directory'].includes(e.type) && typeof e.name === 'string' && e.name && !['.','..'].includes(e.name) && !/[\\/\x00\r\n]/.test(e.name))
    .slice().sort((a,b) => a.type === b.type ? a.name.localeCompare(b.name,undefined,{numeric:true,sensitivity:'base'}) : a.type === 'directory' ? -1 : 1);
}

// Native disclosure controls keep the nested explorer usable with keyboard and
// screen readers. Folders are loaded only when expanded, never recursively crawled.
export function createFileTree({roots, request, current, download, openFile, onReset, status, onError}) {
  const container = el('section',undefined,'file-explorer');
  const controls = el('div',undefined,'actions file-tree-controls');
  const rootChoice = el('select');rootChoice.setAttribute('aria-label','Working directory');
  const labels=roots.map(name=>{try {return name.startsWith('file:')?decodeURIComponent(new URL(name).pathname):name;}catch{return name;}});
  labels.forEach((name,index) => {const option=el('option',name);option.value=index;rootChoice.append(option);});
  const count=el('span','0 selected','file-selection-count');count.setAttribute('role','status');
  const refresh=el('button','Refresh files'),clear=el('button','Clear selection'),save=el('button','Download selected');
  for(const b of [refresh,clear,save])b.type='button';
  controls.append(rootChoice,refresh,clear,save,count);
  const tree=el('ul',undefined,'files-tree');tree.setAttribute('aria-label','Workspace file tree');
  const help=el('p','Click a filename to open it. Use the checkbox on the right to select files for download.','file-tree-help');
  container.append(controls,help,tree);
  let root=0,epoch=0,nodeCount=0,busy=false;
  const selected=new Set(),checks=new Map(),expanded=new Set(['']);
  const live = token => token===epoch && current() && container.isConnected;
  function selectionChanged(){
    count.textContent=`${selected.size} selected`;clear.disabled=busy || selected.size===0;save.disabled=busy || selected.size===0;
    for(const [p,check] of checks)check.checked=selected.has(p);
  }
  function report(error){if(current() && container.isConnected)status.textContent=error.message;onError?.(error);}
  function folder(name,p,depth,token){
    const item=el('li'),details=el('details',undefined,'file-folder'),summary=el('summary');
    const icon=el('span','📁','file-icon');icon.setAttribute('aria-hidden','true');summary.append(icon,el('span',name,'file-name'));summary.title=p || roots[root];
    const children=el('ul',undefined,'file-children');details.append(summary,children);item.append(details);
    let loaded=false,pending=false;
    async function load(){
      if(loaded || pending || !live(token))return;
      if(depth>32){children.replaceChildren(el('li','Folder nesting limit reached.'));return;}
      pending=true;summary.setAttribute('aria-busy','true');children.replaceChildren(el('li','Loading…','file-tree-message'));
      try {
        const entries=sortedEntries(await request({root,path:p}));
        if(!live(token))return;
        if(nodeCount+entries.length>8192)throw new Error('Expanded tree exceeds 8192 entries. Refresh and expand fewer folders.');
        nodeCount+=entries.length;children.replaceChildren();loaded=true;
        for(const entry of entries){
          const path=p?`${p}/${entry.name}`:entry.name;
          if(entry.type==='directory')children.append(folder(entry.name,path,depth+1,token));
          else {
            const row=el('li',undefined,'file-row'),open=el('button',undefined,'file-open'),check=el('input');open.type='button';open.title=path;open.setAttribute('aria-label',`Open ${entry.name}`);
            check.type='checkbox';check.checked=selected.has(path);check.title=path;check.setAttribute('aria-label',`Select ${entry.name} for download`);
            const icon=el('span','▤','file-icon');icon.setAttribute('aria-hidden','true');open.append(icon,el('span',entry.name,'file-name'));row.append(open,check);checks.set(path,check);children.append(row);
            open.onclick=async()=>{if(!live(token) || busy)return;try{await openFile?.(root,path,()=>live(token));}catch(error){if(live(token))report(error);}};
            check.onchange=()=>{
              if(!live(token) || busy){check.checked=selected.has(path);return;}
              if(check.checked && selected.size>=32){check.checked=false;status.textContent='Select up to 32 files.';return;}
              if(check.checked)selected.add(path);else selected.delete(path);selectionChanged();
            };
          }
        }
        if(!entries.length)children.append(el('li','Empty folder','file-tree-message'));
      } catch(error) {
        if(!live(token))return;
        const message=el('li',undefined,'file-tree-message'),retry=el('button','Retry');retry.type='button';retry.onclick=()=>{if(!busy)load();};message.append(el('span',error.message),retry);children.replaceChildren(message);onError?.(error);
      } finally {pending=false;summary.removeAttribute('aria-busy');}
    }
    details.ontoggle=()=>{
      if(!live(token))return;
      if(details.open){expanded.add(p);load();}else expanded.delete(p);
    };
    if(expanded.has(p)){details.open=true;queueMicrotask(load);}
    return item;
  }
  function reset(){
    epoch++;onReset?.();nodeCount=0;checks.clear();const name=labels[root].split('/').filter(Boolean).at(-1) || '/';tree.replaceChildren(folder(name, '',0,epoch));selectionChanged();
    status.textContent='Select up to 32 files (4 MiB each, 16 MiB total).';
  }
  rootChoice.onchange=()=>{if(busy){rootChoice.value=root;return;}root=Number(rootChoice.value);selected.clear();expanded.clear();expanded.add('');reset();};
  refresh.onclick=()=>{if(current() && !busy)reset();};
  clear.onclick=()=>{if(current() && !busy){selected.clear();selectionChanged();}};
  save.onclick=async()=>{
    if(!current() || busy || !selected.size)return;
    const token=epoch,paths=Array.from(selected);busy=true;rootChoice.disabled=true;refresh.disabled=true;selectionChanged();
    try {await download(root,paths);if(live(token))status.textContent='Download ready.';}
    catch(error){if(live(token))report(error);}
    finally {busy=false;rootChoice.disabled=false;refresh.disabled=false;selectionChanged();}
  };
  tree.onkeydown=event=>{
    const target=event.target;if(!['SUMMARY','INPUT','BUTTON'].includes(target.tagName))return;
    const folder=target.tagName==='SUMMARY'?target.parentElement:null;
    if(event.key==='ArrowRight' && folder){event.preventDefault();folder.open=true;return;}
    if(event.key==='ArrowLeft'){
      const parent=folder?.open?folder:target.parentElement?.closest('ul')?.parentElement?.closest('details');
      if(parent){event.preventDefault();if(parent===folder)parent.open=false;else parent.querySelector('summary').focus();}return;
    }
    if(!['ArrowDown','ArrowUp','Home','End'].includes(event.key))return;
    const visible=Array.from(tree.querySelectorAll('summary,button.file-open,input')).filter(n=>n.getClientRects().length>0),index=visible.indexOf(target);
    const next=event.key==='Home'?0:event.key==='End'?visible.length-1:index+(event.key==='ArrowDown'?1:-1);
    if(visible[next]){event.preventDefault();visible[next].focus();}
  };
  return {container,mount(){reset();}};
}
