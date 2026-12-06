package bridge

import (
	"bytes"
	"encoding/json"

	"github.com/dariopb/zot-ahp/internal/zotrpc"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

func mergeToolMeta(old, updates map[string]json.RawMessage) (map[string]json.RawMessage, bool) {
	changed := false
	for k, v := range updates {
		if !bytes.Equal(old[k], v) {
			changed = true
		}
	}
	if !changed {
		return old, false
	}
	next := make(map[string]json.RawMessage, len(old)+len(updates))
	for k, v := range old {
		next[k] = v
	}
	for k, v := range updates {
		next[k] = append(json.RawMessage(nil), v...)
	}
	return next, true
}
func toolContent(t *toolCall, content []ahptypes.ToolResultContent) []ahptypes.ToolResultContent {
	if t.childURI == "" {
		return content
	}
	return append(content, ahptypes.ToolResultContent{Value: &ahptypes.ToolResultSubagentContent{Type: ahptypes.ToolResultContentTypeSubagent, Resource: t.childURI, Title: t.childTitle, AgentName: linkString("zot"), Description: linkString(t.childTitle)}})
}
func (m *turnMapper) toolLink(ev zotrpc.Event) []ahptypes.StateAction {
	t := m.tool(ev.ID, "subagent")
	if t == nil || t.done {
		return nil
	}
	var uri, title string
	_ = json.Unmarshal(ev.ToolMeta["subagentChatUri"], &uri)
	_ = json.Unmarshal(ev.ToolMeta["subagentDescription"], &title)
	if uri == "" {
		return nil
	}
	if t.childURI != "" && t.childURI != uri {
		return nil
	}
	t.childURI, t.childTitle = uri, title
	t.linkRendered = false
	return m.toolStatus(zotrpc.Event{ID: ev.ID, Name: "subagent", Text: ev.Text, ToolMeta: ev.ToolMeta})
}
func linkString(s string) *string { return &s }
func childLinkMeta(uri, title, status string) map[string]json.RawMessage {
	meta := map[string]json.RawMessage{}
	for k, v := range map[string]string{"toolKind": "subagent", "subagentChatUri": uri, "subagentDescription": title, "subagentAgentName": "zot", "progressMessage": status} {
		meta[k], _ = json.Marshal(v)
	}
	return meta
}
