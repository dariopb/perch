import {el, plain} from './core.js';
import {createFileTree} from './file-tree.js';
import {attachmentPreview} from './message-attachments.js';

export function filePreview(value) {
  const preview=attachmentPreview(value);
  if(preview.kind==='file' && preview.mime==='application/octet-stream') {
    try {const bytes=Uint8Array.from(atob(value.data),c=>c.charCodeAt(0));const text=new TextDecoder('utf-8',{fatal:true}).decode(bytes);if(!text.includes('\x00'))return {...preview,kind:'text',text};}catch{}
  }
  return preview;
}

export function textPreview(value) {
  if (!/^(text\/|application\/(json|xml|yaml)(;|$))/i.test(value?.contentType || '')) return 'Binary content — text preview unavailable.';
  const bytes = Uint8Array.from(atob(value.data), c => c.charCodeAt(0));
  if (bytes.length > 4 * 1024 * 1024) throw new Error('Preview exceeds 4 MiB.');
  try { return new TextDecoder('utf-8', {fatal:true}).decode(bytes); }
  catch { return 'Content is not valid UTF-8 — text preview unavailable.'; }
}
export function availableOperations(view, file = '') {
  if(!view?.state?.files?.length || view.state.files.some(f=>(f.status & 1)!==0))return [];
  return (view?.state?.operations || []).filter(op => ['accept','reject'].includes(op.id) && op.status === 'idle' && view.state.status === 'ready' && op.scopes?.includes(file ? 'resource' : 'changeset'));
}
export function createFiles({button, changesButton, fields, openDialog, getState, request, command, onError}) {
  const open = (initial = 'files') => {
    const state = getState(); if (!state.ready) return;
    let revision = 0, busy = false;
    const current = () => fields.contains(panel) && getState().scope === state.scope && getState().generation === state.generation && getState().ready;
    const panel = el('section', undefined, 'files-panel'), status = el('p', '', 'files-status'); status.setAttribute('role','status');
    const tabs = el('div', undefined, 'actions'), body = el('div');
    const act = (label, fn, parent = tabs) => { const b = el('button',label); b.type='button'; b.onclick=async()=>{if(!current() || busy)return; try{await fn();}catch(error){if(current())status.textContent=error.message;onError?.(error);}};parent.append(b);return b; };
    const previewPane=el('section',undefined,'workspace-preview');previewPane.hidden=true;
    let previewSequence=0;
    function clearPreview(){previewSequence++;previewPane.hidden=true;previewPane.replaceChildren();}
    async function downloadFiles(root,paths){
      if(busy)return;busy=true;
      try {
        const blob=await request(`${state.path}/files/download`,{root,path:'',paths},true);
        if(!current() || !body.contains(explorer.container))return;
        const url=URL.createObjectURL(blob),a=el('a');a.href=url;a.download=paths.length===1?paths[0].split('/').at(-1):'selected-files.zip';document.body.append(a);a.click();a.remove();setTimeout(()=>URL.revokeObjectURL(url),30000);
      } finally {busy=false;}
    }
    const explorer = createFileTree({roots:state.session.workingDirectories || [],status,onError,current,onReset:clearPreview,
      request:body=>request(`${state.path}/files/list`,body),download:downloadFiles,
      openFile:async(root,path,live)=>{
        const seq=++previewSequence,opener=document.activeElement;
        const valid=()=>current() && live() && seq===previewSequence;
        const header=el('div',undefined,'actions'),close=el('button','Close file'),save=el('button','Download file');close.type=save.type='button';
        header.append(el('h3',path),close,save);previewPane.hidden=false;previewPane.replaceChildren(header,el('p','Loading file…'));
        close.onclick=()=>{clearPreview();if(opener?.isConnected)opener.focus();};
        save.onclick=async()=>{if(!valid() || busy)return;save.disabled=true;try{await downloadFiles(root,[path]);}catch(error){if(valid())status.textContent=error.message;onError?.(error);}finally{save.disabled=false;}};
        try {
          const value=await request(`${state.path}/files/content`,{root,path});
          if(!valid())return;
          const preview=filePreview(value);previewPane.replaceChildren(header);
          if(preview.kind==='text')previewPane.append(el('pre',preview.text,'workspace-file-text'));
          else if(preview.kind==='image'){const image=el('img');image.src=preview.dataURL;image.alt=path;previewPane.append(image);}
          else if(preview.kind==='audio'){const audio=el('audio');audio.controls=true;audio.preload='none';audio.src=preview.dataURL;previewPane.append(audio);}
          else previewPane.append(el('p','This format cannot be previewed here. Download the file to open it.'));
        }catch(error){if(valid()){previewPane.replaceChildren(header,el('p',error.message));onError?.(error);}}
        if(valid())previewPane.scrollIntoView?.({block:'nearest'});
      }});
    explorer.container.append(previewPane);
    function browse() {
      ++revision;
      if(!state.session.workingDirectories?.length)throw new Error('No session working directories advertised.');
      body.replaceChildren(explorer.container);explorer.mount();
    }
    async function changes(index=0) {
      const seq=++revision;status.textContent='Loading changes…';
      const view=await request(`${state.path}/changes`,{changeset:index,revision:''});
      if(!current() || seq!==revision)return;
      body.replaceChildren();status.textContent=`Changes: ${view.state.status}. Review content before confirming an operation.`;
      const controls=el('div',undefined,'actions'),catalog=el('select');catalog.setAttribute('aria-label','Changeset');
      (state.session.changesets||[]).forEach((c,i)=>{const o=el('option',c.label);o.value=i;catalog.append(o);});catalog.value=index;catalog.onchange=()=>changes(Number(catalog.value)).catch(error=>{if(current())status.textContent=error.message;});controls.append(catalog);act('Refresh changes',()=>changes(index),controls);body.append(controls);
      if(view.state.error)body.append(el('p',plain(view.state.error.message || 'Host reported a changeset error.')));
      const review=el('div');body.append(review);
      const operationControls=(file,parent)=>{
        if(state.session.lifecycle!=='ready' || (state.session.status & ~ (32|64))!==1)return;
        for(const op of availableOperations(view,file)) {
          const box=el('fieldset'),legend=el('legend',`${op.label}${file?' file':' all displayed changes'}`);box.append(legend);
          if(op.description)box.append(el('p',op.description));
          box.append(el('p',op.id==='reject'?'Reject can restore or delete files on the host. Newer disk edits may prevent rejection.':'Accept keeps the displayed edits. This is not a Git commit.'));
          if(op.confirmation)box.append(el('p',plain(op.confirmation)));
          const label=el('label'),check=el('input');check.type='checkbox';label.append(check,document.createTextNode('I confirm this operation on the reviewed changes'));box.append(label);
          const invoke=act(`Confirm ${op.label}`,async()=>{
            if(seq!==revision)throw new Error('Review changed; refresh changes first.');
            const live=getState().session;if(live?.lifecycle!=='ready' || (live.status & ~(32|64))!==1)throw new Error('Session must be idle.');
            if(!check.checked)throw new Error('Confirmation is required.');busy=true;
            body.querySelectorAll('button,input,select').forEach(n=>n.disabled=true);
            try {await command(`${state.path}/changes/invoke`,'POST',{changeset:index,file,revision:view.revision,operation:op.id,confirmed:true});if(current())status.textContent='Submitted to host. Outcome is tracked in Activity. Refresh changes to reconcile; do not blindly retry.';}
            finally {busy=false;controls.querySelectorAll('button,select').forEach(n=>n.disabled=false);}
          },box);invoke.disabled=true;check.onchange=()=>{invoke.disabled=!check.checked;};parent.append(box);
        }
      };
      operationControls('',body);
      // Leave refresh available after submission, but never optimistically remove files.
      for(const f of view.state.files || []) {
        const card=el('section',undefined,'change-file'),title=el('h3',f.edit.after?.uri || f.edit.before?.uri || f.id);card.append(title);body.append(card);
        if(f.edit.diff)card.append(el('p',`+${f.edit.diff.added ?? '?'} / −${f.edit.diff.removed ?? '?'}`));
        act('Review before / after',async()=>{
          if(seq!==revision)return;
          const previews=el('div',undefined,'change-previews');review.replaceChildren(el('h3',title.textContent),previews);
          for(const side of ['before','after']) {
            const section=el('section');section.append(el('h4',side==='before'?'Before':'After'));previews.append(section);
            if(!f.edit[side]){section.append(el('p','No file on this side.'));continue;}
            try {const value=await request(`${state.path}/changes/content`,{changeset:index,file:f.id,side,revision:view.revision});if(!current() || seq!==revision)return;section.append(el('pre',textPreview(value),'change-content'));}
            catch(error){section.append(el('p',error.message));}
          }
          if(current() && seq===revision)operationControls(f.id,review);
        },card);
      }
      if(!view.state.files?.length)body.append(el('p','No changed files.'));
      for(const op of view.state.operations || [])if(op.status==='error')body.append(el('p',`${op.label}: host reported an operation error.`));
    }
    act('Files',()=>{if(!state.session.workingDirectories?.length)throw new Error('No session working directories advertised.');return browse();});
    act('Changes',()=>{if(!state.session.changesets?.length)throw new Error('No session changesets advertised.');return changes();});
    panel.append(tabs,status,body);
    openDialog(initial==='changes'?'Review changes':'File explorer',()=>{fields.append(panel);},null);
    if(initial==='changes')changes().catch(error=>{if(current())status.textContent=error.message;});
    else if(state.session.workingDirectories?.length)browse();
    else status.textContent='No session working directories advertised. Select Changes to review host changesets.';
  };
  button.onclick=()=>open('files');
  if(changesButton)changesButton.onclick=()=>open('changes');
  return {render(){button.disabled=!getState().ready;if(changesButton)changesButton.disabled=!getState().ready;}};
}
