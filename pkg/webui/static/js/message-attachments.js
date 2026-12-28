import {el, keyed, setText} from './core.js';
import {inlineBytes, signature} from './tool-output.js';

const images=new Set(['image/png','image/jpeg','image/gif','image/webp']);
const audio=new Set(['audio/wav','audio/x-wav','audio/ogg','audio/mpeg','audio/mp4','audio/webm','audio/aac']);
const mimeOf=value=>typeof value.contentType==='string'?value.contentType.split(';')[0].trim().toLowerCase():'application/octet-stream';
const textType=mime=>mime.startsWith('text/')||['application/json','application/xml','application/yaml'].includes(mime)||mime.endsWith('+json');
const kindOf=mime=>images.has(mime)?'image':audio.has(mime)?'audio':textType(mime)?'text':'file';
let observer;
function lazy(row) {
  if(typeof globalThis.IntersectionObserver!=='function'){row.load();return;}
  observer ||= new IntersectionObserver(entries=>{
    for(const entry of entries){if(entry.isIntersecting){observer.unobserve(entry.target);entry.target.load();}else if(entry.target.isConnected===false)observer.unobserve(entry.target);}
  },{rootMargin:'160px'});
  observer.observe(row);
}

export function attachmentPreview(value) {
  const bytes=inlineBytes(value.data),mime=mimeOf(value),kind=kindOf(mime);
  if(!bytes)throw new Error('Attachment data is invalid or exceeds the 4 MiB preview limit.');
  if(kind==='image'&&!signature(bytes,mime))throw new Error('Image data does not match its declared format.');
  const preview={kind,mime,size:bytes.length,dataURL:`data:${mime};base64,${value.data}`};
  if(kind==='text'){
    try{preview.text=new TextDecoder('utf-8',{fatal:true}).decode(bytes);}catch{throw new Error('This document is not valid UTF-8. Use Download instead.');}
  }
  return preview;
}

function paint(row) {
  const source=row.source,preview=row.preview,mime=preview?.mime || mimeOf(source),kind=preview?.kind || kindOf(mime);
  const label=source.label || 'Attached file';
  const canPreview=['image','audio','text'].includes(kind)||source.type==='simple'&&typeof source.modelRepresentation==='string';
  const tag=canPreview?'button':'a';
  if(!row.head||row.head.tagName.toLowerCase()!==tag){
    row.head?.remove();row.head=el(tag,undefined,'message-attachment-open');row.insertBefore(row.head,row.feedback);
  }
  for(const child of [...row.head.children])child.remove();
  if(tag==='button'){
    row.head.type='button';row.head.disabled=!!row.pending;
    row.head.onclick=async()=>{
      const loaded=await row.load();
      if(!loaded||row.isConnected===false)return;
      row.context.openAttachment?.(loaded,label,row.context.fileURL);
    };
  }else{
    if(row.context.fileURL){row.head.href=row.context.fileURL;row.head.target='_blank';row.head.rel='noopener noreferrer';}
    else{row.head.removeAttribute?.('href');}
  }
  if(kind==='image'&&preview){
    const thumbnail=el('img');thumbnail.src=preview.dataURL;thumbnail.alt=label;thumbnail.loading='lazy';thumbnail.decoding='async';thumbnail.referrerPolicy='no-referrer';
    thumbnail.onerror=()=>setText(row.feedback,'Image could not be decoded. Use Download instead.');
    row.head.append(thumbnail);
  }else{
    const icon=el('span',kind==='audio'?'♫':kind==='image'?'▧':mime==='application/pdf'?'PDF':'▤','attachment-thumbnail');icon.setAttribute('aria-hidden','true');row.head.append(icon);
  }
  const caption=el('span',label,'attachment-caption');row.head.append(caption);
  row.head.setAttribute('aria-label',`${kind==='file'?(mime==='application/pdf'?'Open PDF':'Open or download file'):'Preview '+kind}: ${label}`);
  if(!row.download){row.download=el('a','Download','attachment-download');row.append(row.download);}
  row.download.hidden=!row.context.fileURL || !['embeddedResource','resource'].includes(source.type);
  if(row.context.fileURL){row.download.href=row.context.fileURL+'?download=1';row.download.download=label;row.download.rel='noopener noreferrer';}
}

export function renderMessageAttachments(container,attachments,context={}) {
  const files=attachments.slice(0,256).map((file,index)=>({file,index}));
  const kept=new Set(files.map(({file,index})=>`${index}:${file.type}:${file.label || ''}`));
  for(const [key,node] of container._keys || [])if(!kept.has(key)){observer?.unobserve(node);node.sourceKey='removed';}
  keyed(container,files,({file,index})=>`${index}:${file.type}:${file.label || ''}`,()=>{
    const row=el('div',undefined,'message-attachment');row.feedback=el('small');row.feedback.setAttribute('role','status');row.append(row.feedback);return row;
  },(row,{file,index})=>{
    row.context={...context,fileURL:context.attachmentURL?.(context.turnId,index,context.chatHandle)};
    const sourceKey=JSON.stringify([file,row.context.fileURL]);
    if(row.sourceKey===sourceKey){
      if(row.wasStale&&!context.stale)row.failed=false;
      row.wasStale=!!context.stale;
      if(file.type==='resource'&&!row.preview&&!row.pending&&!row.failed&&!context.stale&&images.has(mimeOf(file)))lazy(row);
      return;
    }
    observer?.unobserve(row);row.sourceKey=sourceKey;row.source=file;row.preview=null;row.pending=null;row.failed=false;row.wasStale=!!context.stale;setText(row.feedback,'');
    row.load=async()=>{
      if(row.preview)return row.preview;
      if(row.pending)return row.pending;
      const current=row.sourceKey;row.failed=false;
      const task=(async()=>{
        try{
          let content;
          if(file.type==='embeddedResource')content=file;
          else if(file.type==='simple'&&typeof file.modelRepresentation==='string'){
            row.preview={kind:'text',text:file.modelRepresentation};return row.preview;
          }else if(file.type==='resource'&&row.context.loadAttachment)content=await row.context.loadAttachment(context.turnId,index,context.chatHandle);
          else throw new Error('Attachment content is unavailable from this host.');
          if(row.sourceKey!==current||row.isConnected===false)return null;
          const preview=attachmentPreview(content);
          if(preview.kind==='file')throw new Error('Use the file link or Download to open this format.');
          row.preview=preview;setText(row.feedback,'');return preview;
        }catch(error){if(row.sourceKey===current){row.failed=true;setText(row.feedback,error.status?'Attachment could not be loaded. Reconnect or retry.':error.message || 'Could not load attachment.');}return null;}
      })();
      row.pending=task;paint(row);
      try{return await task;}finally{if(row.sourceKey===current){row.pending=null;paint(row);}}
    };
    if(file.type==='embeddedResource'&&images.has(mimeOf(file))){
      try{row.preview=attachmentPreview(file);}catch(error){setText(row.feedback,error.message);}
    }
    paint(row);
    if(file.type==='resource'&&!context.stale&&(images.has(mimeOf(file))||file.displayKind==='image'))lazy(row);
  });
}
