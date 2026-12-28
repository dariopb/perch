// Typed tool results, rendered with DOM/text APIs only. Never fetch model URLs
// or interpret tool output as HTML. Binary previews accept inline raster media.
import {el, keyed, setText, plain} from './core.js';

const MAX_BYTES = 4 * 1024 * 1024;
const MAX_BLOCKS = 256;
const raster = new Set(['image/png','image/jpeg','image/gif','image/webp']);
const textMime = mime => mime.startsWith('text/') || ['application/json','application/xml','application/yaml','application/x-yaml','application/javascript'].includes(mime) || mime.endsWith('+json') || mime.endsWith('+xml');
const mimeOf = block => String(block.contentType || block.mimeType || '').split(';',1)[0].trim().toLowerCase();
const jsonText = value => typeof value === 'string' ? value : JSON.stringify(value, null, 2);

export function inlineBytes(data) {
  if (typeof data !== 'string' || data.length > Math.ceil(MAX_BYTES / 3) * 4 || data.length % 4 !== 0 || !/^(?:[A-Za-z0-9+/]{4})*(?:[A-Za-z0-9+/]{2}==|[A-Za-z0-9+/]{3}=)?$/.test(data)) return null;
  try { const bytes = Uint8Array.from(atob(data), c => c.charCodeAt(0)); return bytes.length <= MAX_BYTES ? bytes : null; }
  catch { return null; }
}
export function signature(bytes, mime) {
  const prefix = (...values) => values.every((value,i) => bytes[i] === value);
  if (mime === 'image/png') return prefix(137,80,78,71,13,10,26,10);
  if (mime === 'image/jpeg') return prefix(255,216,255);
  if (mime === 'image/gif') return new TextDecoder().decode(bytes.slice(0,6)) === 'GIF87a' || new TextDecoder().decode(bytes.slice(0,6)) === 'GIF89a';
  if (mime === 'image/webp') return new TextDecoder().decode(bytes.slice(0,4)) === 'RIFF' && new TextDecoder().decode(bytes.slice(8,12)) === 'WEBP';
  return false;
}

// Decode a text block containing a familiar JSON tool-result envelope, but not
// arbitrary objects with coincidentally named properties. Depth/count are bounded.
export function resultBlocks(content, depth = 0, budget = {left:MAX_BLOCKS}) {
  const out = [];
  const visit = value => {
    if (budget.left-- <= 0) return;
    if (typeof value === 'string') {
      let decoded;
      if (depth < 4 && value.length <= MAX_BYTES) { try { decoded = JSON.parse(value); } catch { /* ordinary text */ } }
      if (decoded && typeof decoded === 'object') {
        const blocks = Array.isArray(decoded.content) ? decoded.content : Array.isArray(decoded.result?.content) ? decoded.result.content : null;
        if (blocks) { out.push(...resultBlocks(blocks, depth+1, budget)); return; }
      }
      out.push({type:'text',text:value}); return;
    }
    if (!value || typeof value !== 'object') { out.push({type:'text',text:jsonText(value)}); return; }
    if (value.type === 'text' && typeof value.text === 'string') {
      if (depth < 4) out.push(...resultBlocks([value.text], depth+1, budget));
      else out.push(value);
    } else if (['image','audio','embeddedResource','resource','fileEdit','terminal','subagent'].includes(value.type)) out.push(value);
    else if (!value.type && (Array.isArray(value.content) || Array.isArray(value.result?.content)) && depth < 4) out.push(...resultBlocks(value.content || value.result.content, depth+1, budget));
    else out.push({type:'json',value});
  };
  for (const block of Array.isArray(content) ? content : [content]) visit(block);
  if (budget.left < 0 && !out.some(b => b.type === 'truncated')) out.push({type:'truncated'});
  return out;
}

function renderBlock(node, block, context, index) {
  // Preserve images/selection/loaded references through unrelated token updates.
  const fingerprint = JSON.stringify(block);
  node.context = context;
  if (node.fingerprint === fingerprint || node.loadedFor === fingerprint) return;
  delete node.loadedFor;
  node.fingerprint = fingerprint;
  for (const child of [...node.children]) child.remove();
  node.className = 'tool-output-block';
  switch (block.type) {
    case 'text': node.append(el('pre', block.text, 'tool-output-text')); return;
    case 'json': node.append(el('pre', jsonText(block.value), 'tool-output-json')); return;
    case 'image': case 'audio': case 'embeddedResource': {
      const mime = mimeOf(block), bytes = inlineBytes(block.data);
      if (!bytes) { node.append(el('p','Invalid or oversized embedded result (maximum 4 MiB).','tool-output-unavailable')); return; }
      if (raster.has(mime) && signature(bytes,mime)) {
        const image = el('img'); image.alt = 'Tool result image'; image.loading = 'lazy'; image.decoding = 'async'; image.referrerPolicy = 'no-referrer';
        image.src = `data:${mime};base64,${block.data}`; node.append(image); return;
      }
      const isAudio = mime === 'audio/wav' && new TextDecoder().decode(bytes.slice(0,4)) === 'RIFF' && new TextDecoder().decode(bytes.slice(8,12)) === 'WAVE' || mime === 'audio/ogg' && new TextDecoder().decode(bytes.slice(0,4)) === 'OggS' || mime === 'audio/mpeg' && (new TextDecoder().decode(bytes.slice(0,3)) === 'ID3' || bytes[0] === 255 && (bytes[1] & 224) === 224);
      if (isAudio) {
        const audio = el('audio'); audio.controls = true; audio.preload = 'none'; audio.src = `data:${mime};base64,${block.data}`;
        audio.setAttribute('aria-label','Tool result audio'); node.append(audio); return;
      }
      if (textMime(mime)) {
        let text;
        try { text = new TextDecoder('utf-8',{fatal:true}).decode(bytes); }
        catch { node.append(el('p','Text result is not valid UTF-8.','tool-output-unavailable')); return; }
        if (mime === 'application/json' || mime.endsWith('+json')) { try { text = JSON.stringify(JSON.parse(text),null,2); } catch { /* preserve malformed JSON as text */ } }
        node.append(el('pre',text,'tool-output-text')); return;
      }
      node.append(el('p', raster.has(mime) ? 'Image data does not match its declared format.' : `Preview unavailable for ${mime || 'unknown media type'} (${bytes.length} bytes).`, 'tool-output-unavailable'));
      return;
    }
    case 'resource': {
      const mime = mimeOf(block);
      // MCP embedded-resource wrappers may already contain their text/blob.
      if (block.resource && typeof block.resource.text === 'string') { node.append(el('pre',block.resource.text,'tool-output-text')); return; }
      if (block.resource && typeof block.resource.blob === 'string') { renderBlock(node,{type:'embeddedResource',data:block.resource.blob,contentType:block.resource.mimeType},context,index); return; }
      node.append(el('p',`Referenced result${mime ? ' · '+mime : ''}`,'tool-output-caption'));
      if (!context.loadContent || !Number.isInteger(block.sourceIndex)) { node.append(el('small','This referenced result is not available for inline loading.')); return; }
      const button = el('button','Load result'), feedback = el('p'); button.type = 'button'; feedback.setAttribute('role','status');
      button.onclick = async () => {
        if (button.disabled) return;
        button.disabled = true; setText(feedback,'Loading result…');
        try {
          const loaded = await node.context.loadContent(block.sourceIndex);
          // Ignore a response for a result that changed while loading.
          if (node.fingerprint !== fingerprint) return;
          renderBlock(node,loaded,node.context,index);
          node.loadedFor = fingerprint;
        } catch { if (node.fingerprint === fingerprint) { setText(feedback,'Could not load result. It may have changed or the host may be unavailable.'); button.disabled=false; } }
      };
      node.append(button,feedback); return;
    }
    case 'terminal':
      node.append(el('p',block.title || 'Terminal result','tool-output-caption'));
      if (typeof block.result?.preview === 'string') node.append(el('pre',block.result.preview,'tool-output-text'));
      if (block.result?.exitCode != null) node.append(el('small',`Exit code: ${block.result.exitCode}${block.result.truncated ? ' · output truncated' : ''}`));
      if (!block.result?.preview && block.result?.exitCode == null) node.append(el('small','Terminal output is not included in this result.'));
      return;
    case 'fileEdit': {
      const before = block.before?.uri, after = block.after?.uri;
      node.append(el('p',after || before || 'File change','tool-output-caption'));
      if (block.diff) node.append(el('small',`+${block.diff.added ?? 0} / −${block.diff.removed ?? 0} lines`));
      return;
    }
    case 'subagent': node.append(el('p',block.title || block.agentName || 'Subagent','tool-output-caption')); return;
    case 'truncated': node.append(el('p','Additional result blocks omitted.','tool-output-unavailable')); return;
    default: node.append(el('pre',jsonText(block),'tool-output-json'));
  }
}

export function renderToolOutput(parent, tool, context = {}) {
  const content = Array.isArray(tool.content) ? tool.content.map((block, sourceIndex) => ({...block, sourceIndex})) : tool.result ?? tool.output;
  const blocks = content === undefined ? [] : resultBlocks(content);
  if (tool.error != null) blocks.push({type:'text',text:`Error: ${jsonText(tool.error)}`});
  if (!blocks.length && tool.structuredContent !== undefined) blocks.push({type:'json',value:tool.structuredContent});
  if (!blocks.length && tool.pastTenseMessage) blocks.push({type:'text',text:plain(tool.pastTenseMessage)});
  if (!blocks.length) blocks.push({type:'text',text:tool.status === 'running' || tool.status === 'streaming' ? 'Waiting for tool output…' : 'No result content.'});
  keyed(parent, blocks, (block,index) => `${index}:${block.type}`, () => el('div'), (node,block,index) => renderBlock(node,block,context,index));
}
