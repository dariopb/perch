import test from 'node:test';
import assert from 'node:assert/strict';
import {readFile} from 'node:fs/promises';

test('CSS assigns conversation scrolling to main, not turns or a fixed composer', async () => {
  const css = await readFile(new URL('../static/css/app.css',import.meta.url),'utf8');
  const rule = selector => {
    const escaped = selector.replace(/[.*+?^${}()|[\]\\]/g,'\\$&');
    return css.match(new RegExp(`${escaped} \\{([^}]+)\\}`))?.[1] || '';
  };
  assert.match(rule('.chat-view'),/overflow-y:auto/);
  assert.match(rule('.chat-view'),/height:100%/);
  assert.match(rule('.chat-view'),/overflow-anchor:none/);
  assert.doesNotMatch(rule('.chat-timeline'),/overflow\s*:/);
  assert.doesNotMatch(rule('.composer'),/position\s*:\s*(fixed|sticky|absolute)/);
  assert.doesNotMatch(rule('.chat-header'),/position\s*:\s*(fixed|sticky|absolute)/);
  assert.match(rule('.chat-view > *'),/flex-shrink:0/);
  assert.match(css,/@media\(max-width:768px\)/);
  assert.match(css,/font-size:16px; min-height:44px/);
  assert.match(css,/height:100dvh/);
  assert.match(css,/safe-area-inset-bottom/);
  assert.match(rule('body'),/overflow:hidden/);
  assert.match(rule('#sidebar-toggle'),/width:44px; height:44px/);
  assert.match(rule('#latest'),/position:absolute/);
  assert.match(rule('.markdown-body pre'),/white-space:pre/);
});

test('sent file and photo attachments align right like user bubbles and wrap within the turn', async () => {
  const css = await readFile(new URL('../static/css/app.css',import.meta.url),'utf8');
  const attachments = css.match(/\.message-attachments \{([^}]+)\}/)?.[1] || '';
  assert.match(css,/\.user-message \{[^}]*align-self:flex-end/);
  assert.match(attachments,/align-self:flex-end/);
  assert.match(attachments,/justify-content:flex-end/);
  assert.match(attachments,/flex-wrap:wrap/);
  assert.match(attachments,/max-width:100%/);
});

test('hosts styling provides hierarchy, wrapping and native control affordances', async () => {
  const css = await readFile(new URL('../static/css/app.css',import.meta.url),'utf8');
  assert.match(css,/--bg-canvas:#0d1117/);
  assert.match(css,/:root\[data-theme=light\]/);
  assert.match(css,/body \{[^}]*font:16px/);
  assert.match(css,/\.hosts-heading h1 \{[^}]*font-size:24px/);
  assert.match(css,/\.chat-header h1 \{[^}]*font-size:18px/);
  assert.match(css,/\.host-card-top \{[^}]*flex-wrap:wrap/);
  assert.match(css,/\.host-label \{[^}]*overflow-wrap:anywhere/);
  assert.match(css,/\.host-endpoint \{[^}]*overflow-wrap:anywhere/);
  assert.match(css,/\.host-meta \{[^}]*flex-wrap:wrap/);
  assert.match(css,/#add-host\.add-host \{[^}]*border:1px dashed/);
  assert.match(css,/button\.primary \{[^}]*background:var\(--color-primary\)/);
  assert.match(css,/button \{[^}]*min-height:30px; padding:3px 8px; font-size:13px/);
  assert.doesNotMatch(css,/button\.host-session \{[^}]*min-height:44px/);
  assert.match(css,/select \{ min-height:30px; padding:3px 8px;/);
  assert.match(css,/\.composer \.actions \{[^}]*align-items:flex-end/);
  assert.match(css,/summary \{[^}]*padding:2px 8px; min-height:26px/);
  assert.match(css,/#sidebar-close \{[^}]*width:44px; height:44px/);
  const mobile = css.slice(css.indexOf('@media(max-width:768px)'));
  assert.match(mobile,/\.sidebar \{[^}]*width:calc\(100% - 48px\)/);
  assert.doesNotMatch(mobile,/width:min\(320px/);
});
