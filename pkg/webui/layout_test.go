package webui

import (
	"bytes"
	"strings"
	"testing"

	"golang.org/x/net/html"
)

// Parse the rendered shell so whitespace, attribute order and multiline main
// markup do not make layout tests depend on template formatting.
func layoutShell(t *testing.T) (*html.Node, map[string]*html.Node) {
	t.Helper()
	var out bytes.Buffer
	if err := Shell(&out, "/bridge/ahp"); err != nil {
		t.Fatal(err)
	}
	root, err := html.Parse(&out)
	if err != nil {
		t.Fatal(err)
	}
	ids := make(map[string]*html.Node)
	var visit func(*html.Node)
	visit = func(n *html.Node) {
		if id, ok := layoutAttr(n, "id"); ok {
			if ids[id] != nil {
				t.Errorf("duplicate shell id %q", id)
			}
			ids[id] = n
		}
		for child := n.FirstChild; child != nil; child = child.NextSibling {
			visit(child)
		}
	}
	visit(root)
	return root, ids
}

func layoutAttr(n *html.Node, name string) (string, bool) {
	if n != nil {
		for _, attr := range n.Attr {
			if attr.Key == name {
				return attr.Val, true
			}
		}
	}
	return "", false
}

func layoutID(t *testing.T, ids map[string]*html.Node, id string) *html.Node {
	t.Helper()
	n := ids[id]
	if n == nil {
		t.Fatalf("missing shell id %q", id)
	}
	return n
}

func layoutWithin(n, ancestor *html.Node) bool {
	for p := n; p != nil; p = p.Parent {
		if p == ancestor {
			return true
		}
	}
	return false
}

func layoutAncestor(n *html.Node, tag string) *html.Node {
	for p := n.Parent; p != nil; p = p.Parent {
		if p.Type == html.ElementNode && p.Data == tag {
			return p
		}
	}
	return nil
}

func layoutChild(n *html.Node, tag string) *html.Node {
	for child := n.FirstChild; child != nil; child = child.NextSibling {
		if child.Type == html.ElementNode && child.Data == tag {
			return child
		}
	}
	return nil
}

func layoutText(n *html.Node) string {
	var text strings.Builder
	var visit func(*html.Node)
	visit = func(n *html.Node) {
		if n.Type == html.TextNode {
			text.WriteString(n.Data)
		}
		for child := n.FirstChild; child != nil; child = child.NextSibling {
			visit(child)
		}
	}
	visit(n)
	return strings.Join(strings.Fields(text.String()), " ")
}

func TestShellNavigationLayout(t *testing.T) {
	_, ids := layoutShell(t)
	for _, id := range []string{"workspace", "sidebar", "sidebar-toggle", "sidebar-close", "sidebar-backdrop", "timeline", "turns", "session-title", "chat-title", "dialog"} {
		layoutID(t, ids, id)
	}
	workspace, sidebar, main := ids["workspace"], ids["sidebar"], ids["timeline"]
	if sidebar.Data != "aside" || sidebar.Parent != workspace {
		t.Error("navigation must be an aside directly in the workspace")
	}
	if main.Data != "main" || main.Parent != workspace {
		t.Error("timeline must be the main directly in the workspace")
	}
	if !layoutWithin(ids["turns"], main) {
		t.Error("main timeline must contain the turns container")
	}
	if layoutWithin(ids["turns"], sidebar) || layoutWithin(main, sidebar) {
		t.Error("conversation must not be nested in navigation")
	}
	for _, id := range []string{"sidebar-close", "theme", "refresh", "logout", "hosts", "sessions", "add-host", "new-session", "chats", "session-status", "patch-session", "dispose-session"} {
		if !layoutWithin(layoutID(t, ids, id), sidebar) {
			t.Errorf("%s must remain inside navigation", id)
		}
	}
	for _, id := range []string{"sidebar-toggle", "sidebar-close", "sidebar-backdrop"} {
		n := ids[id]
		if n.Data != "button" {
			t.Errorf("%s must be a native button", id)
		}
		if value, _ := layoutAttr(n, "type"); value != "button" {
			t.Errorf("%s must not submit a form", id)
		}
	}
	if controls, _ := layoutAttr(ids["sidebar-toggle"], "aria-controls"); controls != "sidebar" {
		t.Error("navigation toggle must identify the sidebar it controls")
	}
	if expanded, ok := layoutAttr(ids["sidebar-toggle"], "aria-expanded"); !ok || (expanded != "true" && expanded != "false") {
		t.Error("navigation toggle must declare its expanded state")
	}
	if _, hidden := layoutAttr(ids["sidebar-backdrop"], "hidden"); !hidden {
		t.Error("backdrop must not be visible before authentication/navigation initialization")
	}
	if layoutWithin(ids["dialog"], workspace) {
		t.Error("native dialog must remain outside the inert-able workspace")
	}
	if ids["dialog"].Data != "dialog" {
		t.Error("dialog must retain native modal semantics")
	}
	if _, hidden := layoutAttr(workspace, "hidden"); !hidden {
		t.Error("workspace must start hidden until authentication succeeds")
	}
	if value, _ := layoutAttr(workspace, "data-nav-open"); value != "false" {
		t.Error("workspace must declare closed navigation before initialization")
	}
	for _, attr := range []string{"hidden", "inert"} {
		if _, ok := layoutAttr(sidebar, attr); !ok {
			t.Errorf("closed sidebar must start %s", attr)
		}
	}
	if value, _ := layoutAttr(main, "class"); value != "chat-view" {
		t.Error("main timeline must carry the chat-view scrolling layout")
	}
	if value, _ := layoutAttr(ids["turns"], "class"); value != "chat-timeline" {
		t.Error("turns must carry the chat-timeline layout")
	}
}

func TestShellConversationToolbar(t *testing.T) {
	_, ids := layoutShell(t)
	main := layoutID(t, ids, "timeline")
	for _, id := range []string{"session-title", "chat-title"} {
		n := layoutID(t, ids, id)
		if !layoutWithin(n, main) {
			t.Errorf("%s must be in the conversation main", id)
		}
		if layoutAncestor(n, "details") != nil {
			t.Errorf("normal conversation toolbar control %s must not be hidden in a disclosure", id)
		}
	}
	if value, _ := layoutAttr(ids["session-title"], "tabindex"); value != "-1" {
		t.Error("session title must support programmatic focus without entering the Tab order")
	}
}

func TestShellHostsOverview(t *testing.T) {
	_, ids := layoutShell(t)
	sidebar := layoutID(t, ids, "sidebar")
	for _, id := range []string{"hosts-heading", "hosts-summary", "host-cards", "host-advanced", "sessions-heading", "settings-panel"} {
		if !layoutWithin(layoutID(t, ids, id), sidebar) {
			t.Errorf("%s must stay inside the navigation drawer", id)
		}
	}
	if layoutText(ids["hosts-heading"]) != "Hosts" || ids["hosts-heading"].Data != "h1" {
		t.Error("hosts overview needs its own prominent heading")
	}
	if value, _ := layoutAttr(ids["host-cards"], "aria-labelledby"); value != "hosts-heading" {
		t.Error("host cards must identify their heading")
	}
	for _, id := range []string{"theme", "refresh", "logout"} {
		if layoutAncestor(layoutID(t, ids, id), "details") != ids["settings-panel"] {
			t.Errorf("%s must be grouped inside native Settings", id)
		}
	}
	for _, id := range []string{"host-status", "edit-host", "connect", "disconnect", "delete-host"} {
		if layoutAncestor(layoutID(t, ids, id), "details") != ids["host-advanced"] {
			t.Errorf("%s must be grouped inside native Host actions", id)
		}
	}
	for _, id := range []string{"host-advanced", "settings-panel"} {
		n := ids[id]
		if n.Data != "details" || layoutChild(n, "summary") == nil {
			t.Errorf("%s must use a native labeled disclosure", id)
		}
		if _, open := layoutAttr(n, "open"); open {
			t.Errorf("%s should start collapsed", id)
		}
	}
	for _, id := range []string{"hosts", "add-host", "sessions", "new-session"} {
		if layoutAncestor(layoutID(t, ids, id), "details") != nil {
			t.Errorf("primary navigation %s must stay available outside disclosures", id)
		}
	}
}

func TestShellConversationDisclosures(t *testing.T) {
	_, ids := layoutShell(t)
	main := layoutID(t, ids, "timeline")
	queue := layoutID(t, ids, "queue-panel")
	if queue.Data != "details" {
		t.Fatal("pending messages must use a native details disclosure")
	}
	if _, hidden := layoutAttr(queue, "hidden"); !hidden {
		t.Error("empty pending messages panel must start hidden")
	}
	if _, open := layoutAttr(queue, "open"); open {
		t.Error("pending messages disclosure must start collapsed")
	}
	if layoutChild(queue, "summary") == nil {
		t.Error("pending messages disclosure needs a native summary")
	}
	if !layoutWithin(layoutID(t, ids, "queue"), queue) || !layoutWithin(queue, main) {
		t.Error("queue rows must be inside the queue disclosure in main")
	}
	status := layoutID(t, ids, "status-panel")
	if status.Data != "details" {
		t.Fatal("notices must be behind a native details disclosure")
	}
	if !layoutWithin(status, main) || layoutChild(status, "summary") == nil {
		t.Error("status disclosure must be in main and have a summary")
	}
	if _, open := layoutAttr(status, "open"); open {
		t.Error("status disclosure must start collapsed")
	}
	advanced := layoutAncestor(layoutID(t, ids, "completions"), "details")
	if advanced == nil {
		t.Fatal("advanced completion command must be in a native details disclosure")
	}
	if layoutChild(advanced, "summary") == nil || !strings.Contains(strings.ToLower(layoutText(layoutChild(advanced, "summary"))), "advanced") {
		t.Error("advanced disclosure must have a descriptive summary")
	}
	if _, open := layoutAttr(advanced, "open"); open {
		t.Error("advanced actions must start collapsed")
	}
	// Cancel and resume remain available; do not require them to share the
	// advanced disclosure, since those are primary active-turn controls.
	for _, id := range []string{"draft", "mode", "send", "recover-draft", "cancel", "resume", "completions"} {
		if !layoutWithin(layoutID(t, ids, id), main) {
			t.Errorf("composer control %s must remain in main", id)
		}
	}
	if status == queue || status == advanced || queue == advanced {
		t.Error("queue, status and advanced actions must have independent disclosures")
	}
}

func TestShellComposerNoticeAndCompactControls(t *testing.T) {
	_, ids := layoutShell(t)
	main, composer := layoutID(t, ids, "timeline"), layoutID(t, ids, "composer")
	notice := layoutID(t, ids, "notice")
	if !layoutWithin(notice, main) || layoutWithin(notice, ids["sidebar"]) || layoutAncestor(notice, "details") != ids["status-panel"] {
		t.Error("live notice must remain inside the status disclosure near the composer, outside navigation")
	}
	if notice.Parent.Parent != composer.Parent {
		t.Error("live notice must share the composer's local layout region")
	}
	if value, _ := layoutAttr(notice, "role"); value != "status" {
		t.Error("notice must retain status semantics")
	}
	if value, _ := layoutAttr(notice, "aria-live"); value != "polite" {
		t.Error("notice must retain polite live announcements")
	}
	if ids["help-panel"] != nil || strings.Contains(layoutText(composer), "Help and rendering policy") {
		t.Error("rendering policy section must be removed")
	}
	mode := layoutID(t, ids, "mode")
	if value, _ := layoutAttr(mode, "aria-label"); value != "Turn mode" {
		t.Error("turn selector must retain an accessible name")
	}
	if strings.Contains(layoutText(mode.Parent), "Mode") {
		t.Error("turn selector must not have a visible Mode caption")
	}
}
