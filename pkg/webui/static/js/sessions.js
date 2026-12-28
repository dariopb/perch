import {el, keyed, setText} from './core.js';
import {setRunning} from './activity.js';

export function renderSessionGroups(parent, sessions, {hostID, selected, selectSession, isRunning, needsInput = () => false, onDisclosureChange}) {
  const groups = new Map();
  for (const session of sessions) {
    const provider = session.provider || '';
    if (!groups.has(provider)) groups.set(provider, {provider, sessions:[]});
    groups.get(provider).sessions.push(session);
  }
  keyed(parent, [...groups.values()], group => JSON.stringify([hostID,group.provider]), () => {
    const group = el('details', undefined, 'session-agent-group');
    group.open = true;
    group.heading = el('summary');
    group.list = el('div', undefined, 'session-agent-list');
    group.append(group.heading,group.list);
    return group;
  }, (group, data) => {
    setText(group.heading, `${data.provider || 'Unknown agent'} (${data.sessions.length})`);
    setRunning(group.heading,data.sessions.some(isRunning));
    const waiting = data.sessions.filter(needsInput).length;
    group.heading.setAttribute('data-needs-input',String(waiting > 0));
    group.heading.setAttribute('aria-label',`${data.provider || 'Unknown agent'} (${data.sessions.length})${waiting ? ` — ${waiting} needing input` : ''}`);
    group.ontoggle = onDisclosureChange;
    keyed(group.list, data.sessions, session => session.handle, () => {
      const button = el('button', undefined, 'session-item');
      button.type = 'button';
      return button;
    }, (button, session) => {
      button.handle = session.handle;
      button.onclick = () => selectSession(session.handle);
      setText(button,session.title || session.uri);
      button.className = `session-item${session.handle === selected ? ' active' : ''}`;
      button.setAttribute('aria-pressed',String(session.handle === selected));
      button.setAttribute('data-needs-input',String(needsInput(session)));
      button.setAttribute('aria-label',`${session.title || session.uri}${needsInput(session) ? ' — Input required' : ''}`);
      setRunning(button,isRunning(session));
    });
  });
}
