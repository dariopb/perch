import test from 'node:test';
import assert from 'node:assert/strict';
import {renderTimeline} from '../static/js/timeline.js';

// Deliberately does not parse HTML: Go tests verify sanitization, this double
// checks the browser trust boundary and that unchanged markup is not replaced.
class Node {
  constructor(tag) { this.tagName = tag; this.children = []; this.parentNode = null; this._text = ''; this._html = ''; this.htmlWrites = 0; this.open = false; }
  append(...nodes) { for (const n of nodes) this.insertBefore(n, null); }
  insertBefore(n, before) { n.remove(); this.children.splice(before ? this.children.indexOf(before) : this.children.length, 0, n); n.parentNode = this; }
  remove() { if (this.parentNode) { const list = this.parentNode.children; list.splice(list.indexOf(this), 1); this.parentNode = null; } }
  setAttribute() {} addEventListener() {}
  get textContent() { return this._text; }
  set textContent(value) { this._text = value; this._html = ''; }
  get innerHTML() { return this._html; }
  set innerHTML(value) { this.htmlWrites++; this._html = value; this._text = ''; }
}
globalThis.document = {createElement: tag => new Node(tag)};

test('server enrichment alone renders HTML and unchanged markup preserves keyed state', () => {
  const pane = new Node('div');
  const context = {actionable:true, command:async () => {}, renderedMarkdown:'<script>context is not trusted</script>'};
  const chat = {activeTurn:{id:'turn', message:{text:'<img src=x>'}, responseParts:[
    {kind:'markdown', id:'a', content:'**bold**', html:'<script>raw hint</script>', renderedMarkdown:'<script>part hint</script>'},
    {kind:'toolCall', toolCall:{toolCallId:'tool', status:'pending-confirmation', displayName:'Tool'}},
    {kind:'reasoning', id:'reason', content:'<script>reasoning text</script>'},
    {kind:'markdown', id:'b', content:'```go\nx < y\n```'},
  ]}};
  renderTimeline(pane, chat, context);
  const turn = pane.children[0], [markdown, code] = turn.parts.children, tool = turn.prompts.children[0], reasoning = turn.steps.children[0];
  assert.equal(markdown.htmlWrites, 0); assert.equal(markdown.textContent, '**bold**');
  assert.equal(turn.message.textContent, '<img src=x>');
  assert.equal(reasoning.body.textContent, '<script>reasoning text</script>');
  tool.details.open = true; reasoning.details.open = true;
  chat.renderedMarkdown = {'turn:0':'<p><strong>bold</strong></p>\n', 'turn:3':'<pre><code class="language-go">x &lt; y\n</code></pre>\n', 'turn:2':'<script>wrong kind is ignored</script>'};
  renderTimeline(pane, chat, context);
  assert.equal(markdown.innerHTML, chat.renderedMarkdown['turn:0']); assert.equal(markdown.htmlWrites, 1);
  assert.equal(code.innerHTML, chat.renderedMarkdown['turn:3']); assert.equal(code.htmlWrites, 1);
  assert.equal(reasoning.body.htmlWrites, 0);
  // Raw changes and repeated same server HTML must not destroy selection/state.
  chat.activeTurn.responseParts[0].content = '<script>changed raw payload</script>';
  renderTimeline(pane, chat, context); renderTimeline(pane, chat, context);
  assert.equal(markdown.htmlWrites, 1); assert.equal(code.htmlWrites, 1);
  assert.equal(pane.children[0], turn); assert.equal(turn.parts.children[0], markdown);
  assert.equal(turn.prompts.children[0], tool); assert(tool.details.open); assert(reasoning.details.open);
  assert.equal(tool.approvals.parentNode, tool); assert.equal(tool.approvals.hidden, false);
  chat.renderedMarkdown['turn:0'] = '<p><strong>new tokens</strong></p>\n';
  renderTimeline(pane, chat, context);
  assert.equal(markdown.htmlWrites, 2); assert.equal(code.htmlWrites, 1); assert(tool.details.open);
  // Enrichment removal clears old HTML and restores literal raw text safely.
  delete chat.renderedMarkdown;
  renderTimeline(pane, chat, context);
  assert.equal(markdown.innerHTML, ''); assert.equal(markdown.textContent, '<script>changed raw payload</script>');
  assert.equal(markdown.className, 'response-part'); assert.equal(markdown.htmlWrites, 2);
});

test('absent, inherited or non-string enrichment cannot authorize HTML insertion', () => {
  const chat = {turns:[{id:'t', responseParts:[{kind:'markdown', id:'m', content:'<img src=x onerror=bad>', html:'<img src=remote>', renderedMarkdown:'<script>bad</script>'}]}]};
  for (const map of [undefined, {}, Object.create({'t:0':'<script>inherited</script>'}), {'t:0':{html:'<script>object</script>'}}, {'other:0':'<script>wrong key</script>'}]) {
    chat.renderedMarkdown = map;
    const pane = new Node('div'); renderTimeline(pane, chat, {});
    const part = pane.children[0].parts.children[0];
    assert.equal(part.htmlWrites, 0); assert.equal(part.textContent, '<img src=x onerror=bad>');
  }
  // Empty sanitized output is still authoritative (raw HTML was stripped).
  chat.renderedMarkdown = {'t:0':''};
  const pane = new Node('div'); renderTimeline(pane, chat, {});
  assert.equal(pane.children[0].parts.children[0].innerHTML, '');
  assert.equal(pane.children[0].parts.children[0].textContent, '');
});
