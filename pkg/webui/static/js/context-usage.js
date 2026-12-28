import {el, contextUsageLabel} from './core.js';

export function renderContextDetails(container, usage, stale) {
  container.replaceChildren();
  container.append(el('strong','Session Info'),el('h3','Context Window'));
  const label = contextUsageLabel(usage);
  if (!label) {
    container.append(el('p','Context unavailable'));
    return;
  }
  const percent = usage.usedTokens * 100 / usage.maxTokens;
  const counts = el('div',undefined,'context-counts');
  counts.append(el('span',`${usage.usedTokens.toLocaleString()} / ${usage.maxTokens.toLocaleString()} tokens`),
    el('span',contextUsageLabel(usage,true)));
  const bar = el('progress');
  bar.max = usage.maxTokens; bar.value = Math.min(usage.usedTokens,usage.maxTokens);
  bar.setAttribute('aria-label',label);
  bar.setAttribute('data-level',percent >= 90 ? 'high' : percent >= 75 ? 'warning' : 'normal');
  container.append(counts,bar);
  if (usage.measurement === 'lastModelRequest') container.append(el('small','Based on the last model request.'));
  if (stale) container.append(el('small','Stale measurement; waiting for current session state.'));
}

export function wireContextDetails({button,popup,getState,openDetails}) {
  popup.hidden = true;
  button.setAttribute('aria-describedby','context-popover');
  let hovered = false, focused = false, dismissed = false;
  let hideTimer;
  const show = () => {
    clearTimeout(hideTimer);
    if (button.hidden || dismissed) return;
    const {usage,stale} = getState();
    renderContextDetails(popup,usage,stale);
    popup.hidden = false;
    const rect = button.getBoundingClientRect();
    const width = Math.min(360,window.innerWidth - 24);
    popup.style.width = `${width}px`;
    popup.style.left = `${Math.max(12,Math.min(rect.right - width,window.innerWidth - width - 12))}px`;
    popup.style.top = `${Math.max(12,rect.top - popup.getBoundingClientRect().height - 8)}px`;
  };
  const hide = () => {
    clearTimeout(hideTimer);
    hideTimer = setTimeout(()=>{ if (!hovered && !focused) popup.hidden = true; },150);
  };
  button.onmouseenter = () => { hovered = true; dismissed = false; show(); };
  button.onmouseleave = () => { hovered = false; hide(); };
  popup.onmouseenter = () => { hovered = true; clearTimeout(hideTimer); };
  popup.onmouseleave = () => { hovered = false; hide(); };
  button.onfocus = () => { focused = true; dismissed = false; show(); };
  button.onblur = () => { focused = false; hide(); };
  button.onkeydown = event => {
    if (event.key === 'Escape') { dismissed = true; popup.hidden = true; }
  };
  button.onclick = () => {
    if (button.hidden) return;
    dismissed = true; popup.hidden = true;
    openDetails(getState());
  };
  return {
    update() { if (!popup.hidden) { if (button.hidden) popup.hidden = true; else show(); } },
  };
}
