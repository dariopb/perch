// Local navigation only: never changes the selected scope or issues commands.
export function createNavigation({get, doc, media, onChange}) {
  const workspace = get('workspace'), sidebar = get('sidebar'), toggle = get('sidebar-toggle');
  const backdrop = get('sidebar-backdrop'), main = get('timeline');
  let authenticated = false, open = !media?.matches, opener = null;
  const mobile = () => !!media?.matches;
  const focus = node => node?.focus?.({preventScroll:true});
  function sync(notify = true) {
    const visible = authenticated && open;
    workspace.setAttribute?.('data-nav-open', String(visible));
    toggle.hidden = !authenticated;
    toggle.setAttribute?.('aria-expanded', String(visible));
    toggle.setAttribute?.('aria-label', visible ? 'Close navigation' : 'Open navigation');
    sidebar.hidden = !visible; sidebar.inert = !visible;
    main.inert = visible && mobile();
    backdrop.hidden = !(visible && mobile());
    if (notify) onChange?.();
  }
  function available(node) {
    const style = doc.defaultView?.getComputedStyle?.(node);
    if (style?.visibility === 'hidden' || style?.visibility === 'collapse') return false;
    for (let ancestor = node; ancestor; ancestor = ancestor.parentElement) {
      if (ancestor.hidden || ancestor.inert ||
          doc.defaultView?.getComputedStyle?.(ancestor)?.display === 'none') return false;
      // Firefox can report client rects for the untabbable contents of closed
      // details. Only its first direct summary is a sequential focus target.
      if (ancestor.tagName === 'DETAILS' && !ancestor.open &&
          node !== Array.from(ancestor.children).find(child => child.tagName === 'SUMMARY')) return false;
    }
    return !node.getClientRects || node.getClientRects().length > 0;
  }
  function focusable() {
    return [sidebar,get('session-attention')].filter(Boolean).flatMap(root => Array.from(root.querySelectorAll('button, input, select, textarea, a[href], summary, [tabindex]')))
      .filter(node => !node.disabled && node.tabIndex >= 0 && available(node));
  }
  function close(target = opener || toggle) {
    if (!authenticated || !open) return;
    open = false; sync(); focus(target?.isConnected === false ? toggle : target);
    opener = null;
  }
  toggle.onclick = () => {
    if (!authenticated) return;
    if (open) close();
    else {
      opener = doc.activeElement || toggle;
      open = true; sync(); focus(focusable()[0] || sidebar);
    }
  };
  get('sidebar-close').onclick = () => close();
  backdrop.onclick = () => close();
  doc.addEventListener?.('keydown', event => {
    // Native dialogs own Escape/Tab while on the top layer.
    if (!authenticated || !open || get('dialog')?.open || event.defaultPrevented) return;
    if (event.key === 'Escape') { event.preventDefault(); close(); return; }
    if (event.key !== 'Tab' || !mobile()) return;
    const nodes = focusable(), first = nodes[0], last = nodes.at(-1);
    if (!first) { event.preventDefault(); focus(sidebar); return; }
    const inside = nodes.includes(doc.activeElement);
    if (!inside || (event.shiftKey ? doc.activeElement === first : doc.activeElement === last)) {
      event.preventDefault(); focus(event.shiftKey ? last : first);
    }
  });
  let redirectingFocus = false;
  doc.addEventListener?.('focusin', event => {
    if (redirectingFocus || !authenticated || !open || !mobile() || get('dialog')?.open ||
        sidebar.contains?.(event.target || doc.activeElement) ||
        get('session-attention')?.contains?.(event.target || doc.activeElement)) return;
    // Recover from programmatic focus or browser tab-order differences without
    // recursing if focus fails (for example while the drawer is being updated).
    redirectingFocus = true;
    try { focus(focusable()[0] || sidebar); }
    finally { redirectingFocus = false; }
  });
  const changed = () => {
    const hadFocus = sidebar.contains?.(doc.activeElement);
    open = !mobile(); opener = null; sync();
    if (authenticated && !open && hadFocus) focus(toggle);
  };
  if (media?.addEventListener) media.addEventListener('change', changed);
  else media?.addListener?.(changed);
  sync(false);
  return {
    setAuthenticated(value) {
      authenticated = value; open = value && !mobile(); opener = null; sync();
    },
    selected() {
      if (!authenticated) return;
      if (mobile() && open) close(get('session-title'));
      else focus(get('session-title'));
    },
  };
}
