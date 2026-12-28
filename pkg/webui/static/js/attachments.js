import {el, keyed, setText, randomID} from './core.js';

export const MAX_ATTACHMENTS = 4, MAX_ATTACHMENT_BYTES = 512 * 1024, MAX_PHOTO_BYTES = 256 * 1024;
const documents = Object.assign(Object.create(null),{'txt':'text/plain','md':'text/markdown','csv':'text/csv','json':'application/json','yaml':'application/yaml','yml':'application/yaml','xml':'application/xml','log':'text/plain','pdf':'application/pdf','doc':'application/msword','docx':'application/vnd.openxmlformats-officedocument.wordprocessingml.document','rtf':'application/rtf'});
const imageTypes = Object.assign(Object.create(null),{jpg:'image/jpeg',jpeg:'image/jpeg',png:'image/png',webp:'image/webp',gif:'image/gif',avif:'image/avif',heic:'image/heic',heif:'image/heif'});
const documentTypes = new Set([...Object.values(documents),'text/yaml','text/xml']);
const fileName = name => Array.from(String(name || 'attachment').replace(/[\x00-\x1f\x7f/\\]/g,'_')).slice(0,60).join('');
export const wireAttachments = files => files.map(({label,contentType,data}) => ({label,contentType,data}));
export function checkAttachments(files) {
  if (files.length > MAX_ATTACHMENTS || files.reduce((total,file)=>total+file.size,0)>MAX_ATTACHMENT_BYTES) throw new Error('Attach at most 4 files, totalling at most 512 KiB. Remove a file or choose a smaller document.');
}
export function photoDimensions(width,height,max = 1280) {
  if (!Number.isFinite(width) || !Number.isFinite(height) || width<1 || height<1 || width*height>60e6) throw new Error('Photo dimensions are too large or invalid.');
  const scale=Math.min(1,max/Math.max(width,height));
  return {width:Math.max(1,Math.round(width*scale)),height:Math.max(1,Math.round(height*scale))};
}
function readAsDataURL(blob) {
  return new Promise((resolve,reject)=>{const reader=new FileReader();reader.onload=()=>resolve(reader.result);reader.onerror=()=>reject(new Error('Could not read the selected file.'));reader.readAsDataURL(blob);});
}
async function decodePhoto(file) {
  if (typeof globalThis.createImageBitmap === 'function') return globalThis.createImageBitmap(file);
  const image=new Image();
  const loaded=new Promise((resolve,reject)=>{image.onload=()=>resolve(image);image.onerror=()=>reject(new Error('Cannot decode this photo. Try JPEG or PNG.'));});
  image.src=await readAsDataURL(file);return loaded;
}
const toBlob = (canvas,type,quality) => new Promise((resolve,reject)=>canvas.toBlob(blob=>blob?resolve(blob):reject(new Error('Could not compress this photo.')),type,quality));
export async function smallPhoto(file,{decode=decodePhoto,createCanvas=()=>document.createElement('canvas')} = {}) {
  if(file.size>25*1024*1024)throw new Error('Choose a photo smaller than 25 MiB.');
  let image;
  try { image=await decode(file); } catch { throw new Error('Cannot decode this photo. Try JPEG or PNG.'); }
  try {
    const dimensions=photoDimensions(image.width || image.naturalWidth,image.height || image.naturalHeight);
    let edge=Math.max(dimensions.width,dimensions.height),quality=.8;
    for(let attempt=0;attempt<9;attempt++) {
      const size=photoDimensions(dimensions.width,dimensions.height,edge),canvas=createCanvas();canvas.width=size.width;canvas.height=size.height;
      const ctx=canvas.getContext('2d');if(!ctx)throw new Error('Photo compression is unavailable in this browser.');
      // Preserve small PNGs; use a white backing when converting to JPEG.
      if(file.type!=='image/png'||attempt>0){ctx.fillStyle='#fff';ctx.fillRect(0,0,size.width,size.height);}
      ctx.drawImage(image,0,0,size.width,size.height);
      const type=file.type==='image/png'&&attempt===0?'image/png':'image/jpeg';
      const blob=await toBlob(canvas,type,quality);
      if(blob.size<=MAX_PHOTO_BYTES)return blob;
      if(quality>.6)quality-=.12;else{edge=Math.max(1,Math.floor(edge*.8));quality=.76;}
    }
    throw new Error('Could not reduce this photo below 256 KiB. Try a smaller image.');
  } finally { image.close?.(); }
}
export async function prepareAttachment(file) {
  let blob=file,label=fileName(file.name),contentType=(file.type || '').toLowerCase().split(';')[0].trim();
  const extension=String(file.name || '').split('.').at(-1).toLowerCase();
  if(!contentType || contentType==='application/octet-stream')contentType=imageTypes[extension] || documents[extension] || '';
  if(contentType.startsWith('image/')) {
    if(!['image/jpeg','image/png','image/webp','image/gif','image/avif','image/heic','image/heif'].includes(contentType))throw new Error('Choose a raster photo such as JPEG or PNG; SVG is not supported.');
    blob=await smallPhoto(file);contentType=blob.type;
    label=label.replace(/\.[^.]*$/,'')+(contentType==='image/png'?'.png':'.jpg');
  } else {
    if(!documentTypes.has(contentType))throw new Error('Choose a photo, PDF, Word/RTF document, or UTF-8 text document.');
    if(blob.size>MAX_ATTACHMENT_BYTES)throw new Error('Documents must be 512 KiB or smaller.');
  }
  if(blob.size===0)throw new Error('The selected file is empty.');
  const dataURL=await readAsDataURL(blob),data=dataURL.slice(dataURL.indexOf(',')+1);
  return {id:randomID(),label,contentType,data,size:blob.size};
}

// Files stay entirely in the scoped tab-local draft until explicit Submit.
// capture=environment uses the mobile native picker (also on LAN HTTP), not a
// getUserMedia stream; capture remains a browser/device hint on desktop.
export function createAttachments({button,filesInput,cameraInput,pasteTarget,list,status,fields,openDialog,closeDialog,getScope,getDraft,onChange,prepare=prepareAttachment}) {
  const pending=new Map(),errors=new Map(),pickerScopes=new Map();
  let enabled=false;
  async function attach(scope,files) {
    if(!files.length)return;
    if(files.length+getDraft(scope).attachments.length>MAX_ATTACHMENTS){errors.set(scope,'Attach at most 4 files.');onChange();return;}
    pending.set(scope,(pending.get(scope)||0)+1);errors.delete(scope);onChange();
    try {
      // Sequential processing bounds memory even when selecting several photos.
      const ready=[];
      for(const file of files){ready.push(await prepare(file));checkAttachments([...getDraft(scope).attachments,...ready]);}
      getDraft(scope).attachments.push(...ready);
    } catch(error) { errors.set(scope,error.message || 'Could not attach the selected file.'); }
    finally {pending.set(scope,pending.get(scope)-1);onChange();}
  }
  for(const input of [filesInput,cameraInput]) input.onchange=()=>{
    const scope=pickerScopes.get(input) ?? getScope(),files=Array.from(input.files || []);input.value='';
    return attach(scope,files);
  };
  if(pasteTarget)pasteTarget.onpaste=event=>{
    const scope=getScope();
    if(!enabled || getDraft(scope).busy)return;
    const clipboard=event.clipboardData;
    const files=clipboard?.items?.length
      ? Array.from(clipboard.items).filter(item=>item.kind==='file' && item.type.startsWith('image/')).map(item=>item.getAsFile()).filter(Boolean)
      : Array.from(clipboard?.files || []).filter(file=>file.type.startsWith('image/'));
    if(!files.length)return;
    event.preventDefault();
    return attach(scope,files);
  };
  button.onclick=()=>{
    if(button.disabled)return;
    const scope=getScope();
    openDialog('Attach a file',()=>{
      for(const [label,input] of [['Choose photo / document',filesInput],['Take photo',cameraInput]]) {
        const choice=el('button',label);choice.type='button';choice.onclick=()=>{pickerScopes.set(input,scope);closeDialog();input.click();};fields.append(choice);
      }
      fields.append(el('small','Photos are resized to at most 1280 px and 256 KiB. Up to 4 attachments / 512 KiB total. Files stay private until Submit.'));return null;
    },null,{cancel:'Cancel'});
  };
  return {
    busy:()=>!!pending.get(getScope()),
    render(available) {
      enabled=available;
      const scope=getScope(),draft=getDraft(scope),busy=!!pending.get(scope);
      button.disabled=!enabled || busy || draft.busy;
      setText(status,busy?'Preparing attachment…':errors.get(scope)||'');status.hidden=!busy&&!errors.has(scope);
      list.hidden=!draft.attachments.length;
      keyed(list,draft.attachments,file=>file.id,()=>{const row=el('div',undefined,'draft-attachment');row.image=el('img');row.image.alt='Attached photo preview';row.text=el('span');row.removeButton=el('button','×');row.removeButton.type='button';row.append(row.image,row.text,row.removeButton);return row;},(row,file)=>{
        row.image.hidden=!file.contentType.startsWith('image/');
        if(!row.image.hidden&&row.image.attachmentID!==file.id){row.image.src=`data:${file.contentType};base64,${file.data}`;row.image.attachmentID=file.id;}
        setText(row.text,`${file.label} · ${Math.max(1,Math.ceil(file.size/1024))} KiB`);
        row.removeButton.disabled=draft.busy;row.removeButton.setAttribute('aria-label',`Remove ${file.label}`);
        row.removeButton.onclick=()=>{if(draft.busy)return;draft.attachments=draft.attachments.filter(item=>item.id!==file.id);errors.delete(scope);onChange();};
      });
    },
  };
}
