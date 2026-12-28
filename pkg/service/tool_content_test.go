package service

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"

	"github.com/dariopb/perch/pkg/model"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

func seedToolResult(t *testing.T, b *fakeBackend, host, block string) {
	t.Helper()
	wire := `{"resource":"` + testChatURI + `","title":"Chat","status":1,"turns":[{"id":"turn","state":"complete","message":{"text":"hi","origin":{"kind":"user"}},"responseParts":[{"kind":"toolCall","toolCall":{"status":"completed","toolCallId":"tool","toolName":"read","displayName":"Read","success":true,"content":[` + block + `]}}]}]}`
	var state ahptypes.ChatState
	if err := json.Unmarshal([]byte(wire), &state); err != nil {
		t.Fatal(err)
	}
	b.mu.Lock()
	b.chats[host][testChatURI] = &state
	b.mu.Unlock()
}

func TestToolContentReferencesAreScopedBoundedAndReadOnly(t *testing.T) {
	b := newFakeBackend()
	s := testService(t, b, "one", "two")
	seedToolResult(t, b, "one", `{"type":"resource","uri":"zot-content:/result","contentType":"text/plain"}`)
	seedToolResult(t, b, "two", `{"type":"text","text":"not a resource"}`)
	reads := 0
	b.requestHook = func(_ context.Context, host, method string, params, out any) error {
		reads++
		p, ok := params.(ahptypes.ResourceReadParams)
		if !ok || host != "one" || method != "resourceRead" || p.Uri != "zot-content:/result" || p.Channel != ahptypes.RootResourceURI || p.Length == nil || *p.Length != maxToolContentBytes+1 || p.Encoding == nil || *p.Encoding != ahptypes.ContentEncodingBase64 {
			t.Fatalf("unscoped read: %s %s %#v", host, method, params)
		}
		*out.(*ahptypes.ResourceReadResult) = ahptypes.ResourceReadResult{Data: base64.StdEncoding.EncodeToString([]byte("actual tool output")), Encoding: ahptypes.ContentEncodingBase64}
		return nil
	}
	ctx := context.Background()
	session, chat := model.Handle(testSessionURI), model.Handle(testChatURI)
	result, err := s.ToolContent(ctx, "one", session, chat, "turn", "tool", 0)
	if err != nil || result.Type != "embeddedResource" || result.ContentType != "text/plain" {
		t.Fatalf("result %+v %v", result, err)
	}
	decoded, _ := base64.StdEncoding.DecodeString(result.Data)
	if string(decoded) != "actual tool output" || reads != 1 {
		t.Fatal("reference was not read")
	}
	for _, tc := range []struct {
		host, session, chat, turn, tool string
		index                           int
	}{
		{"two", session, chat, "turn", "tool", 0},
		{"one", session, chat, "wrong", "tool", 0},
		{"one", session, chat, "turn", "wrong", 0},
		{"one", session, chat, "turn", "tool", 1},
		{"one", session, model.Handle("ahp-chat:/other"), "turn", "tool", 0},
		{"one", session, chat, "turn", "tool", -1},
	} {
		if _, err := s.ToolContent(ctx, tc.host, tc.session, tc.chat, tc.turn, tc.tool, tc.index); err == nil {
			t.Fatal("accepted foreign or invalid reference")
		}
	}
	if reads != 1 {
		t.Fatal("invalid scope triggered resource reads")
	}
	if err := s.Disconnect(ctx, "one"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ToolContent(ctx, "one", session, chat, "turn", "tool", 0); err == nil {
		t.Fatal("read from disconnected host")
	}
}

func TestToolContentRejectsOversizeInvalidEncodingAndUpstreamErrors(t *testing.T) {
	for _, tc := range []struct {
		name   string
		result ahptypes.ResourceReadResult
		fail   bool
	}{
		{"bad base64", ahptypes.ResourceReadResult{Data: "%%%", Encoding: ahptypes.ContentEncodingBase64}, false},
		{"unknown encoding", ahptypes.ResourceReadResult{Data: "text", Encoding: "unknown"}, false},
		{"too large", ahptypes.ResourceReadResult{Data: strings.Repeat("a", maxToolContentBytes+1), Encoding: ahptypes.ContentEncodingUtf8}, false},
		{"upstream error", ahptypes.ResourceReadResult{}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := newFakeBackend()
			s := testService(t, b, "one")
			seedToolResult(t, b, "one", `{"type":"resource","uri":"zot-content:/result","contentType":"text/plain"}`)
			b.requestHook = func(_ context.Context, _, _ string, _, out any) error {
				if tc.fail {
					return model.Err("unsupported", "SECRET_VALUE")
				}
				*out.(*ahptypes.ResourceReadResult) = tc.result
				return nil
			}
			_, err := s.ToolContent(context.Background(), "one", model.Handle(testSessionURI), model.Handle(testChatURI), "turn", "tool", 0)
			if err == nil || strings.Contains(err.Error(), "SECRET_VALUE") {
				t.Fatal("invalid resource accepted or secret leaked")
			}
		})
	}
}

func TestToolImageProjectionAdmitsOnlyInlineRasterAndStripsExtensions(t *testing.T) {
	for _, tc := range []struct {
		mime, data string
		allowed    bool
	}{
		{"image/png", "iVBORw0KGgo=", true},
		{"image/svg+xml", base64.StdEncoding.EncodeToString([]byte("<svg/>")), false},
		{"image/png", "%%%", false},
	} {
		wire := `{"type":"image","mimeType":"` + tc.mime + `","data":"` + tc.data + `","url":"https://PRIVATE_URL","_meta":{"secret":"PRIVATE_META"},"secret":"PRIVATE_EXTRA"}`
		var content ahptypes.ToolResultContent
		if err := json.Unmarshal([]byte(wire), &content); err != nil {
			t.Fatal(err)
		}
		public := publicProjection(content)
		data, _ := json.Marshal(public)
		if strings.Contains(string(data), "PRIVATE") || strings.Contains(string(data), `"data"`) != tc.allowed {
			t.Fatalf("invalid image boundary: %s", data)
		}
	}
}
