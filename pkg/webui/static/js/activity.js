// Activity is derived from fresh AHP state, not timers or optimistic commands.
const activeTools = new Set(['streaming','running','pending-confirmation','pending-result-confirmation','auth-required']);
const inProgress = status => Number.isInteger(status) && (status & 8) !== 0;

export function subagents(chat) {
  const found = new Map();
  for (const turn of [...(chat?.turns || []).filter(t => t.id !== chat?.activeTurn?.id), ...(chat?.activeTurn ? [chat.activeTurn] : [])]) {
    for (const part of turn.responseParts || []) {
      for (const child of part.toolCall?.content || []) {
        if (child.type === 'subagent' && typeof child.resource === 'string' && child.resource.startsWith('ahp-chat:/')) found.set(child.resource, child);
      }
    }
  }
  return [...found.values()];
}

export function chatRunning(chat, chats, seen = new Set()) {
  if (!chat || chat.stale) return false;
  if (chat.activeTurn || inProgress(chat.status)) return true;
  const key = chat.uri || chat;
  if (seen.has(key) || seen.size >= 128) return false;
  seen.add(key);
  return subagents(chat).some(child => chatRunning(chats?.get(child.resource),chats,seen));
}

export function partRunning(part, context) {
  if (context.stale) return false;
  if (part.kind === 'reasoning') return context.active && context.lastPart;
  const tool = part.toolCall;
  if (!tool) return false;
  if (context.active && activeTools.has(tool.status)) return true;
  return (tool.content || []).some(child => child.type === 'subagent' && chatRunning(context.subagentChats?.get(child.resource),context.subagentChats));
}

export function turnRunning(turn, context) {
  return !context.stale && (context.active || (turn.responseParts || []).some(part => partRunning(part,{...context,active:false})));
}

export function sessionRunning(summary, session, chat, chats) {
  if (inProgress(summary?.status)) return true;
  return !!session && !session.stale && (inProgress(session.status) || chatRunning(chat,chats));
}

export function sessionNeedsInput(summary) {
  return !summary?.stale && Number.isInteger(summary?.status) && (summary.status & 24) === 24;
}

export function setRunning(node, running) {
  node.setAttribute('data-running',String(!!running));
  node.setAttribute('aria-busy',String(!!running));
}
