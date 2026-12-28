import {el, setText, keyed, partKey, plain, tokenUsageLabel, operationDTO} from './core.js';
import {renderToolOutput} from './tool-output.js';
import {renderMessageAttachments} from './message-attachments.js';
import {subagents, chatRunning, partRunning, turnRunning, setRunning} from './activity.js';
export {subagents} from './activity.js';

export function actionTitle(tool) {
  let input = tool.toolInput;
  if (typeof input === 'string') { try { input = JSON.parse(input); } catch { input = null; } }
  const name = tool.toolName || tool.displayName || 'Tool';
  const command = input?.command || input?.cmd;
  if (/bash|shell|exec|terminal|^run$/i.test(name)) return `Run: ${plain(command || tool.invocationMessage || tool.intention || 'command').replace(/\s+/g, ' ').trim()}`;
  const path = input?.file_path || input?.filePath || input?.path;
  if (typeof path === 'string' && /read|view|edit|write|patch/i.test(name)) return `${tool.displayName || name}: ${path}`;
  return plain(tool.invocationMessage || tool.intention || tool.displayName || name).replace(/\s+/g, ' ').trim();
}

function actionIcon(tool) {
  const name = `${tool.toolName || ''} ${tool.displayName || ''}`;
  if (/bash|shell|exec|terminal|\brun\b/i.test(name)) return '>_';
  if (/agent|task|delegate/i.test(name)) return '◈';
  if (/search|grep|glob|find/i.test(name)) return '⌕';
  if (/edit|write|patch|create/i.test(name)) return '✎';
  if (/read|view|open/i.test(name)) return '▤';
  return '⚙';
}

function activityStatus(node, label, turn, active, stale) {
  const start = Date.parse(turn?.startedAt);
  node.setAttribute('data-started-at', active && !stale && Number.isFinite(start) ? String(start) : '');
  const duration = active && Number.isFinite(start) ? Date.now() - start : turn?.duration;
  const seconds = Math.max(0, Math.floor((duration || 0) / 1000));
  const elapsed = duration == null ? '' : ` · ${Math.floor(seconds / 60)}m ${seconds % 60}s`;
  node.activityLabel = `${label} — ${stale ? 'stale' : active ? 'running' : turn?.state || 'complete'}`;
  setText(node, node.activityLabel + elapsed);
}

export function updateRunningTimes(container, now = Date.now()) {
  for (const node of container.querySelectorAll('[data-started-at]')) {
    const start = node.getAttribute('data-started-at');
    if (!start) continue;
    const seconds = Math.max(0, Math.floor((now - Number(start)) / 1000));
    setText(node, `${node.activityLabel} · ${Math.floor(seconds / 60)}m ${seconds % 60}s`);
  }
}

export function answerValue(question, control) {
  if (question.kind === 'text') return {kind: 'text', value: control.value};
  if (question.kind === 'number') {
    if (control.value === '' || !Number.isFinite(Number(control.value))) throw new Error('A finite number is required');
    return {kind: 'number', value: Number(control.value)};
  }
  if (question.kind === 'boolean') return {kind: 'boolean', value: control.value === 'true'};
  if (question.kind === 'single-select') return {kind: 'selected', value: control.value};
  if (question.kind === 'multi-select') return {kind: 'selected-many', value: Array.from(control.selectedOptions, option => option.value)};
  throw new Error('This question type is unavailable');
}
function questionControl(q) {
  const label = el('div'), prompt = el('label', q.title ? `${q.title}: ${q.message}` : q.message);
  const select = ['boolean', 'single-select', 'multi-select'].includes(q.kind);
  const control = el(select ? 'select' : 'input');
  if (select) {
    if (q.kind === 'boolean') {
      for (const [value, text] of [['true', 'Yes'], ['false', 'No']]) { const o = el('option', text); o.value = value; control.append(o); }
    } else {
      control.multiple = q.kind === 'multi-select';
      for (const option of q.options || []) { const o = el('option', option.label); o.value = option.id; control.append(o); }
    }
  } else {
    control.type = q.kind === 'number' ? 'number' : 'text';
    if (q.kind === 'number') { control.step = 'any'; if (q.min !== undefined) control.min = q.min; if (q.max !== undefined) control.max = q.max; }
    // Text constraints are validated upstream by Unicode code-point count.
  }
  if (q.defaultValue !== undefined) control.value = String(q.defaultValue);
  control.required = q.required === true;
  prompt.append(control); label.append(prompt);
  let skip = null;
  if (!q.required) { const skipLabel = el('label', 'Skip this optional question'); skip = el('input'); skip.type = 'checkbox'; skipLabel.append(skip); label.append(skipLabel); }
  if (q.allowFreeformInput) label.append(el('small', 'Freeform selection entry is unavailable; choose an advertised option.'));
  return {label, control, skip, question: q};
}
function buildInput(node, part) {
  const request = part.request;
  node.className = 'response-part input-request';
  node.append(el('p', request.message || 'Input requested'));
  const questions = request.questions || [];
  const supported = !request.url && questions.length > 0 && questions.every(q => ['text','number','boolean','single-select','multi-select'].includes(q.kind));
  if (!supported) {
    node.append(el('p', 'This input schema or URL elicitation is unavailable in this interface.'), el('pre', JSON.stringify(request, null, 2)));
    return;
  }
  const form = el('form'); form.className = 'input-request';
  const controls = questions.map(questionControl);
  for (const item of controls) form.append(item.label);
  const submit = el('button', 'Submit answers'), error = el('p'); error.setAttribute('role', 'alert');
  form.append(submit, error); node.append(form); node.inputForm = form; node.inputSubmit = submit;
  form.addEventListener('submit', async event => {
    event.preventDefault(); if (!node.context.actionable || !node.context.active || node.responsePart.response || node.busy) return;
    const answers = Object.create(null);
    try {
      for (const item of controls) answers[item.question.id] = item.skip?.checked ? {state:'skipped'} : {state:'submitted', value:answerValue(item.question, item.control)};
      node.busy = true; submit.disabled = true; setText(error, 'Submitting…');
      await node.context.command(`inputs/${encodeURIComponent(request.id)}/answers`, 'POST', {answers});
      setText(error, 'Accepted; awaiting authoritative state.');
    } catch (err) { setText(error, err.message); }
    finally { node.busy = false; submit.disabled = !node.context.actionable || !node.context.active || !!node.responsePart.response; }
  });
}
function createPart(part) {
  const node = el('div', undefined, 'response-part');
  if (part.kind === 'toolCall' || part.kind === 'reasoning') {
    node.className += part.kind === 'toolCall' ? ' tool-call-card' : ' thinking-accordion';
    node.details = el('details'); node.summary = el('summary'); node.body = el(part.kind === 'toolCall' ? 'div' : 'pre');
    node.details.append(node.summary, node.body); node.append(node.details);
    if (part.kind === 'toolCall') {
      node.body.className = 'tool-call-body';
      node.inputDetails = el('details', undefined, 'tool-input');
      node.input = el('pre'); node.inputDetails.append(el('summary','Arguments'),node.input);
      node.output = el('div', undefined, 'tool-output'); node.output.setAttribute('aria-label','Tool result');
      node.rawDetails = el('details',undefined,'tool-raw'); node.raw = el('pre');
      node.rawDetails.append(el('summary','Raw result details'),node.raw);
      node.body.append(node.inputDetails,node.output,node.rawDetails);
      node.approvals = el('div', undefined, 'tool-confirm-bar');
      node.approvals.append(el('span', 'Confirmation required'));
      node.choices = el('span'); node.approvals.append(node.choices);
      node.feedback = el('p'); node.feedback.setAttribute('role', 'status');
      node.append(node.approvals, node.feedback); // Deliberately outside details, visible while collapsed.
    }
  } else if (part.kind === 'inputRequest') buildInput(node, part);
  else node.body = node;
  return node;
}
function updatePart(node, part, context) {
  node.responsePart = part; node.context = context;
  if (node.summary) setRunning(node.summary,partRunning(part,context));
  switch (part.kind) {
    case 'markdown': {
      // HTML comes exclusively from the server's sanitized projection, never
      // part.html/content or any upstream per-part rendering hints.
      const html = context.renderedMarkdown;
      if (typeof html === 'string') {
        if (node.markdownHTML !== html) node.body.innerHTML = html;
        node.markdownHTML = html;
        node.className = 'response-part markdown-body';
      } else {
        if (node.markdownHTML !== undefined) node.body.textContent = '';
        delete node.markdownHTML;
        node.className = 'response-part';
        setText(node.body, part.content);
      }
      break;
    }
    case 'reasoning': node.summary.setAttribute('data-action-icon','◇'); setText(node.summary, 'Reasoning'); setText(node.body, part.content); break;
    case 'toolCall': {
      const tool = part.toolCall;
      node.summary.setAttribute('data-action-icon',actionIcon(tool));
      setText(node.summary, `${actionTitle(tool)} — ${tool.status || 'unknown'}`);
      node.summary.setAttribute('data-tool-success', tool.success === true ? 'true' : tool.success === false ? 'false' : '');
      let input = tool.toolInput ?? tool.partialInput;
      if (typeof input === 'string') { try { input = JSON.parse(input); } catch { /* show literal arguments */ } }
      node.inputDetails.hidden = input == null;
      setText(node.input, typeof input === 'string' ? input : JSON.stringify(input,null,2));
      setText(node.raw,JSON.stringify(tool,null,2));
      renderToolOutput(node.output,tool,{loadContent:context.loadToolContent ? index => context.loadToolContent(context.turnId,tool.toolCallId,index,context.chatHandle) : undefined});
      node.approvals.hidden = !context.active || !['pending-confirmation','pending-result-confirmation'].includes(tool.status);
      const choices = tool.status === 'pending-confirmation' && tool.options?.length
        ? tool.options.map(option => ({id:option.id,label:option.label,approved:option.kind === 'approve'}))
        : [{label:'Approve',approved:true},{label:'Reject',approved:false}];
      const signature = JSON.stringify([context.turnId,tool.toolCallId,tool.status,choices]);
      if (node.confirmationSignature !== signature) {
        node.confirmationSignature = signature; node.confirmationPending = null; setText(node.feedback,'');
      }
      if (node.confirmationPending?.operationID && context.operationState?.(node.confirmationPending.operationID) === 'failed') {
        node.confirmationPending = null;
        setText(node.feedback,'Approval failed. Review the current request before retrying.');
      }
      keyed(node.choices, choices, choice => JSON.stringify([choice.id,choice.approved]), choice => {
        const button = el('button'); button.type = 'button';
        button.onclick = async () => {
          if (node.busy || node.confirmationPending || !node.context.actionable || !node.context.active) return;
          const pending = {operationID:null};
          node.confirmationPending = pending;
          node.busy = true; node.buttons.forEach(b => b.disabled = true);
          setText(node.feedback,'Submitting decision…');
          const body = {approved:choice.approved,turnId:node.context.turnId};
          if (choice.id !== undefined) body.selectedOptionId = choice.id;
          try {
            const result = await node.context.command(`tools/${encodeURIComponent(node.responsePart.toolCall.toolCallId)}/confirmation`, 'POST', body);
            const op = operationDTO(result); pending.operationID = op?.id || null;
            if (node.confirmationPending === pending) {
              if (op?.state === 'failed' || op && node.context.operationState?.(op.id) === 'failed') {
                node.confirmationPending = null;
                setText(node.feedback,'Approval failed. Review the current request before retrying.');
              } else setText(node.feedback,'Decision submitted; waiting for current tool state.');
            }
          } catch (err) {
            if (node.confirmationPending === pending) {
              if (err.status >= 400 && err.status < 500 && ![408,409].includes(err.status)) node.confirmationPending = null;
              setText(node.feedback,err.status === 409
                ? 'This approval changed or was already handled. Waiting for current state.'
                : err.message);
            }
          } finally {
            node.busy = false;
            node.buttons.forEach(b => b.disabled = !!node.confirmationPending || !node.context.actionable || !node.context.active);
          }
        };
        return button;
      }, (button, choice) => {
        setText(button,choice.label);
        button.disabled = node.busy || !!node.confirmationPending || !context.actionable || !context.active;
      });
      node.buttons = Array.from(node.choices.children);
      break;
    }
    case 'inputRequest':
      if (node.inputForm) {
        node.inputSubmit.disabled = node.busy || !context.actionable || !context.active || !!part.response;
        for (const control of node.inputForm.querySelectorAll('input,select')) control.disabled = !context.actionable || !context.active || !!part.response;
      }
      break;
    case 'systemNotification': setText(node.body, plain(part.content)); break;
    case 'error': setText(node.body, `Error: ${part.error?.message || JSON.stringify(part.error)}`); break;
    default: setText(node.body, `Rich rendering unavailable (${part.kind}).\n${JSON.stringify(part, null, 2)}`);
  }
}
export function renderTimeline(container, chat, context) {
  const stale = !!(context.stale || chat?.stale);
  const turns = [...(chat?.turns || [])];
  if (chat?.activeTurn) {
    const index = turns.findIndex(t => t.id === chat.activeTurn.id);
    if (index >= 0) turns[index] = chat.activeTurn; else turns.push(chat.activeTurn);
  }
  keyed(container, turns, turn => turn.id, () => {
    const node = el('section', undefined, 'turn-group');
    node.message = el('div', undefined, 'user-message');
    node.userAttachments = el('div',undefined,'message-attachments');
    node.agent = el('details', undefined, 'agent-node'); node.summary = el('summary');
    node.steps = el('div', undefined, 'agent-steps'); node.agent.append(node.summary, node.steps);
    node.childrenList = el('div', undefined, 'subagent-list');
    node.parts = el('div'); node.prompts = el('div'); node.usage = el('small',undefined,'turn-usage');
    node.append(node.message, node.userAttachments, node.agent, node.childrenList, node.prompts, node.parts, node.usage); return node;
  }, (node, turn) => {
    setText(node.message, turn.message?.text);
    node.message.hidden = !!context.subagent || !turn.message?.text;
    const attachments = turn.message?.attachments || [];
    node.userAttachments.hidden = !attachments.length;
    renderMessageAttachments(node.userAttachments,attachments,{...context,turnId:turn.id,chatHandle:chat?.handle,stale});
    if (context.subagent) { node.agent.open = true; node.summary.hidden = true; }
    const active = turn.id === chat?.activeTurn?.id;
    activityStatus(node.summary, context.subagent ? 'Steps' : 'Agent', turn, active, stale);
    node.summary.setAttribute('data-action-icon','◈');
    const running = turnRunning(turn,{...context,active,stale});
    setRunning(node.summary,running);
    const childrenOrder = Array.from(node.children);
    const textBeforeLogs = childrenOrder.indexOf(node.parts) < childrenOrder.indexOf(node.agent);
    if (textBeforeLogs !== (active || running)) {
      const before = active || running ? node.agent : null;
      node.insertBefore(node.parts,before); node.insertBefore(node.usage,before);
    }
    const usageLabel = tokenUsageLabel(chat?.usageByTurn?.[turn.id]);
    setText(node.usage,usageLabel); node.usage.hidden = !usageLabel;
    const rows = (turn.responseParts || []).map((part, index) => ({part, index}));
    const needsInput = part => part.kind === 'inputRequest' || part.kind === 'toolCall' && active && ['pending-confirmation','pending-result-confirmation'].includes(part.toolCall.status);
    const isStep = part => ['toolCall','reasoning'].includes(part.kind);
    const renderParts = (parent, items) => keyed(parent, items,
      ({part, index}) => partKey(part, index) + (part.kind === 'inputRequest' ? JSON.stringify([part.request.questions, part.request.url]) : ''),
      ({part}) => createPart(part), (partNode, {part, index}) => {
      const key = `${turn.id}:${index}`, map = chat?.renderedMarkdown;
      const renderedMarkdown = map && Object.hasOwn(map, key) && typeof map[key] === 'string' ? map[key] : undefined;
      updatePart(partNode, part, {...context, renderedMarkdown, turnId:turn.id, active, stale, lastPart:index === rows.length-1, chatHandle:chat?.handle});
    });
    renderParts(node.steps, rows.filter(({part}) => isStep(part) && !needsInput(part)));
    renderParts(node.prompts, rows.filter(({part}) => needsInput(part)));
    renderParts(node.parts, rows.filter(({part}) => !isStep(part) && !needsInput(part)));
    const children = subagents({turns:[turn]});
    keyed(node.childrenList, children, child => child.resource, () => {
      const child = el('details', undefined, 'agent-node subagent-node');
      child.summary = el('summary'); child.body = el('div', undefined, 'agent-steps');
      child.feedback = el('p');
      child.historyButton=el('button','Load older turns', 'child-history');child.historyButton.type='button';
      child.historyError=el('p');child.historyError.setAttribute('role','status');
      child.append(child.summary, child.feedback, child.historyButton,child.historyError, child.body); return child;
    }, (childNode, child) => {
      const snapshot = context.subagentChats?.get(child.resource);
      const last = snapshot?.activeTurn || snapshot?.turns?.at(-1);
      const spawning = (turn.responseParts || []).find(p => p.toolCall?.content?.some(c => c.type === 'subagent' && c.resource === child.resource))?.toolCall;
      const running = snapshot ? !!snapshot.activeTurn : active && spawning?.status === 'running';
      activityStatus(childNode.summary, child.title || child.agentName || 'Subagent', last, running, stale || snapshot?.stale);
      childNode.summary.setAttribute('data-action-icon','◈');
      setRunning(childNode.summary,!stale && (snapshot ? chatRunning(snapshot,context.subagentChats) : running));
      childNode.feedback.hidden = !!snapshot;
      const historyBusy=context.historyBusy?.(snapshot?.handle) || false,error=context.historyError?.(snapshot?.handle);
      childNode.historyButton.hidden=!snapshot?.turnsNextCursor&&!historyBusy;
      childNode.historyButton.disabled=stale || !!snapshot?.stale || !snapshot?.turnsNextCursor || !context.loadHistory || historyBusy;
      setText(childNode.historyButton,historyBusy?'Loading older turns…':'Load older turns');
      setText(childNode.historyError,error || '');childNode.historyError.hidden=!error;
      childNode.historyButton.onclick=()=>{if(!childNode.historyButton.disabled)return context.loadHistory(snapshot,childNode.body);};
      if (snapshot && !(context.ancestors || []).includes(child.resource) && child.resource !== chat?.uri) {
        renderTimeline(childNode.body, snapshot, {...context, stale, subagent:true, actionable:false, ancestors:[...(context.ancestors || []), chat?.uri]});
      } else {
        setText(childNode.feedback, context.subagentErrors?.get(child.resource) || 'Loading subagent steps…');
      }
    });
  });
}
