package service

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"testing"

	"github.com/dariopb/perch/pkg/model"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

func TestCommandDirectoryValidation(t *testing.T) {
	cases := []struct{ name, input, want string }{
		{"POSIX root", "/", "file:///"},
		{"POSIX clean", "/remote/a/../b//./", "file:///remote/b"},
		{"POSIX above root", "/../../work", "file:///work"},
		{"POSIX reserved characters", "/work/a b#c?d%2F", "file:///work/a%20b%23c%3Fd%252F"},
		{"POSIX unicode", "/work/日本", "file:///work/%E6%97%A5%E6%9C%AC"},
		{"Windows root", `c:\`, "file:///C:/"},
		{"Windows clean", `c:\work\a\..\b`, "file:///C:/work/b"},
		{"Windows forward slashes", "d:/work/./a/../b", "file:///D:/work/b"},
		{"Windows mixed separators", `d:\work/a\..\b`, "file:///D:/work/b"},
		{"Windows above drive root", `C:\..\..\work`, "file:///C:/work"},
		{"Windows reserved characters", `C:\work\a b#c?d%`, "file:///C:/work/a%20b%23c%3Fd%25"},
		{"UNC share root", `\\server\share`, "file://server/share/"},
		{"UNC clean", `\\server\share\a\..\b`, "file://server/share/b"},
		{"UNC cannot escape share", `\\server\share\..\..\work`, "file://server/share/work"},
		{"UNC escapes", `\\server\my share\a#b?c%`, "file://server/my%20share/a%23b%3Fc%25"},
		{"file URI clean", "file:///work/a/../b", "file:///work/b"},
		{"file URI drive above root", "file:///c:/../../work", "file:///C:/work"},
		{"file URI drive root traversal", "file:///c:/work/../..", "file:///C:/"},
		{"file URI drive encoded traversal", "file:///c%3A/%2e%2e/%2e%2e/work", "file:///C:/work"},
		{"file URI share above root", "file://server/share/../../work", "file://server/share/work"},
		{"file URI share root traversal", "file://server/share/work/../..", "file://server/share/"},
		{"file URI share encoded traversal", "file://server/my%20share/%2e%2e/%2e%2e/work", "file://server/my%20share/work"},
		{"file URI drive-like POSIX component", "file:///c:work/../other", "file:///other"},
		{"file URI encoded characters", "file:///work/a%20b%23c%3Fd%25", "file:///work/a%20b%23c%3Fd%25"},
		{"URI escaped dot traversal", "file:///work/%2e%2e/other", "file:///other"},
		{"URI escaped slash", "file:///work/a%2Fb", "file:///work/a/b"},
		{"remote URI", "vscode-remote://ssh-remote+host/work/a/../b", "vscode-remote://ssh-remote+host/work/b"},
		{"empty", "", ""}, {"relative", "work/a", ""},
		{"leading whitespace", " /work", ""}, {"trailing whitespace", "/work ", ""},
		{"NUL", "/work\x00x", ""}, {"newline", "/work\nx", ""}, {"CR", "/work\rx", ""},
		{"drive relative", `C:work`, ""}, {"bare drive", "C:", ""},
		{"root relative Windows", `\work`, ""}, {"POSIX backslash", `/work\a`, ""},
		{"UNC missing share", `\\server`, ""}, {"UNC empty share", `\\server\`, ""},
		{"UNC dot share", `\\server\.\work`, ""}, {"UNC parent share", `\\server\..\work`, ""},
		{"UNC empty server", `\\\share`, ""}, {"UNC credentials", `\\user@server\share`, ""},
		{"UNC invalid host", `\\server:80\share`, ""},
		{"file URI missing share", "file://server/", ""},
		{"file URI dot share", "file://server/./work", ""},
		{"file URI parent share", "file://server/%2e%2e/work", ""},
		{"opaque URI", "file:work", ""}, {"URI credentials", "file://user@server/work", ""},
		{"URI query", "file:///work?q=x", ""}, {"URI fragment", "file:///work#x", ""},
		{"URI invalid escape", "file:///work/%zz", ""}, {"URI encoded NUL", "file:///work/%00", ""},
		{"URI encoded newline", "file:///work/%0a", ""}, {"URI encoded CR", "file:///work/%0d", ""},
		{"URI encoded backslash", "file:///work/%5c", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := commandDirectory(tc.input)
			if tc.want == "" {
				requireCode(t, err, "invalid_request")
				if got != "" {
					t.Fatalf("invalid directory returned %q", got)
				}
				return
			}
			if err != nil || got != tc.want {
				t.Fatalf("commandDirectory(%q) = %q, %v; want %q", tc.input, got, err, tc.want)
			}
			// Converted paths must remain stable when Resolve normalizes them again.
			again, err := commandDirectory(got)
			if err != nil || again != got {
				t.Fatalf("normalizing %q again = %q, %v", got, again, err)
			}
		})
	}
}

func TestCommandConfigTypesAndConstraints(t *testing.T) {
	var yes = true
	var one, two int64 = 1, 2
	cases := []struct {
		name      string
		property  ahptypes.SessionConfigPropertySchema
		raw, code string
	}{
		{"string", ahptypes.SessionConfigPropertySchema{Type: "string"}, `"x"`, ""},
		{"string wrong type", ahptypes.SessionConfigPropertySchema{Type: "string"}, `1`, "invalid_request"},
		{"boolean false", ahptypes.SessionConfigPropertySchema{Type: "boolean"}, `false`, ""},
		{"boolean wrong type", ahptypes.SessionConfigPropertySchema{Type: "boolean"}, `"false"`, "invalid_request"},
		{"number fraction", ahptypes.SessionConfigPropertySchema{Type: "number"}, `-1.25e-3`, ""},
		{"number wrong type", ahptypes.SessionConfigPropertySchema{Type: "number"}, `"1"`, "invalid_request"},
		{"integer decimal", ahptypes.SessionConfigPropertySchema{Type: "integer"}, `1.00`, ""},
		{"integer exponent", ahptypes.SessionConfigPropertySchema{Type: "integer"}, `1.2e1`, ""},
		{"integer huge exact", ahptypes.SessionConfigPropertySchema{Type: "integer"}, `9007199254740993`, ""},
		{"integer negative zero", ahptypes.SessionConfigPropertySchema{Type: "integer"}, `-0.00`, ""},
		{"integer fraction", ahptypes.SessionConfigPropertySchema{Type: "integer"}, `1.2`, "invalid_request"},
		{"integer negative exponent", ahptypes.SessionConfigPropertySchema{Type: "integer"}, `1e-1`, "invalid_request"},
		{"integer huge exponent", ahptypes.SessionConfigPropertySchema{Type: "integer"}, `1e1000000000`, ""},
		{"numeric enum equivalence", ahptypes.SessionConfigPropertySchema{Type: "number", Enum: []json.RawMessage{json.RawMessage(`1.0`)}}, `10e-1`, ""},
		{"numeric enum exact mismatch", ahptypes.SessionConfigPropertySchema{Type: "integer", Enum: []json.RawMessage{json.RawMessage(`9007199254740992`)}}, `9007199254740993`, "invalid_request"},
		{"static enum rejects", ahptypes.SessionConfigPropertySchema{Type: "string", Enum: []json.RawMessage{json.RawMessage(`"seed"`)}}, `"other"`, "invalid_request"},
		{"dynamic enum accepts", ahptypes.SessionConfigPropertySchema{Type: "string", Enum: []json.RawMessage{json.RawMessage(`"seed"`)}, EnumDynamic: &yes}, `"other"`, ""},
		{"dynamic enum still typed", ahptypes.SessionConfigPropertySchema{Type: "string", EnumDynamic: &yes}, `1`, "invalid_request"},
		{"array lower bound", ahptypes.SessionConfigPropertySchema{Type: "array", Items: &ahptypes.ConfigPropertySchema{Type: "string"}, MinItems: &one, MaxItems: &two}, `["x"]`, ""},
		{"array upper bound", ahptypes.SessionConfigPropertySchema{Type: "array", Items: &ahptypes.ConfigPropertySchema{Type: "string"}, MinItems: &one, MaxItems: &two}, `["x","y"]`, ""},
		{"array too short", ahptypes.SessionConfigPropertySchema{Type: "array", MinItems: &one}, `[]`, "invalid_request"},
		{"array too long", ahptypes.SessionConfigPropertySchema{Type: "array", MaxItems: &two}, `[1,2,3]`, "invalid_request"},
		{"array item type", ahptypes.SessionConfigPropertySchema{Type: "array", Items: &ahptypes.ConfigPropertySchema{Type: "string"}}, `[1]`, "invalid_request"},
		{"array wrong type", ahptypes.SessionConfigPropertySchema{Type: "array"}, `{}`, "invalid_request"},
		{"object required", ahptypes.SessionConfigPropertySchema{Type: "object", Properties: map[string]ahptypes.ConfigPropertySchema{"x": {Type: "boolean"}}, Required: []string{"x"}}, `{"x":false}`, ""},
		{"object missing required", ahptypes.SessionConfigPropertySchema{Type: "object", Required: []string{"x"}}, `{}`, "invalid_request"},
		{"object unknown member", ahptypes.SessionConfigPropertySchema{Type: "object"}, `{"x":1}`, "invalid_request"},
		{"object additional typed", ahptypes.SessionConfigPropertySchema{Type: "object", AdditionalProperties: &ahptypes.ConfigPropertySchema{Type: "integer"}}, `{"x":1}`, ""},
		{"object additional wrong type", ahptypes.SessionConfigPropertySchema{Type: "object", AdditionalProperties: &ahptypes.ConfigPropertySchema{Type: "integer"}}, `{"x":"1"}`, "invalid_request"},
		{"object wrong type", ahptypes.SessionConfigPropertySchema{Type: "object"}, `[]`, "invalid_request"},
		{"unsupported type", ahptypes.SessionConfigPropertySchema{Type: "null"}, `1`, "unsupported"},
		{"null", ahptypes.SessionConfigPropertySchema{Type: "string"}, `null`, "invalid_request"},
		{"nested null", ahptypes.SessionConfigPropertySchema{Type: "array"}, `[null]`, "invalid_request"},
		{"duplicate object keys", ahptypes.SessionConfigPropertySchema{Type: "object", AdditionalProperties: &ahptypes.ConfigPropertySchema{Type: "integer"}}, `{"x":1,"x":2}`, "invalid_request"},
		{"trailing value", ahptypes.SessionConfigPropertySchema{Type: "integer"}, `1 2`, "invalid_request"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			schema := ahptypes.SessionConfigSchema{Type: "object", Properties: map[string]ahptypes.SessionConfigPropertySchema{"value": tc.property}}
			err := commandConfig(schema, map[string]json.RawMessage{"value": json.RawMessage(tc.raw)}, false, false)
			if tc.code != "" {
				requireCode(t, err, tc.code)
			} else if err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestCommandConfigOwnershipAndRequired(t *testing.T) {
	yes, no := true, false
	cases := []struct {
		name                     string
		readOnly, sessionMutable *bool
		mutable, resolved        bool
		code                     string
	}{
		{"create without mutable flag", nil, nil, false, false, ""},
		{"create explicitly immutable", nil, &no, false, false, ""},
		{"patch missing mutable", nil, nil, true, false, "unsupported"},
		{"patch immutable", nil, &no, true, false, "unsupported"},
		{"patch mutable", nil, &yes, true, false, ""},
		{"create readOnly", &yes, &yes, false, false, "invalid_request"},
		{"patch readOnly overrides mutable", &yes, &yes, true, false, "invalid_request"},
		{"resolved readOnly default", &yes, nil, false, true, ""},
		{"explicit writable", &no, &yes, true, false, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			schema := ahptypes.SessionConfigSchema{Type: "object", Properties: map[string]ahptypes.SessionConfigPropertySchema{"x": {Type: "string", ReadOnly: tc.readOnly, SessionMutable: tc.sessionMutable}}, Required: []string{"x"}}
			err := commandConfig(schema, map[string]json.RawMessage{"x": json.RawMessage(`"value"`)}, tc.mutable, tc.resolved)
			if tc.code != "" {
				requireCode(t, err, tc.code)
			} else if err != nil {
				t.Fatal(err)
			}
		})
	}
	schema := ahptypes.SessionConfigSchema{Type: "object", Properties: map[string]ahptypes.SessionConfigPropertySchema{"x": {Type: "string"}}, Required: []string{"x"}}
	if err := commandConfig(schema, nil, false, false); err != nil {
		t.Fatal("user may omit required values supplied by resolution:", err)
	}
	requireCode(t, commandConfig(schema, nil, false, true), "invalid_request")
	requireCode(t, commandConfig(schema, map[string]json.RawMessage{"unknown": json.RawMessage(`1`)}, false, false), "invalid_request")
	requireCode(t, commandConfig(ahptypes.SessionConfigSchema{Type: "array"}, nil, false, false), "unsupported")
}

func TestCreateProviderAndDirectoryCapabilities(t *testing.T) {
	cases := []struct {
		name, root, body, code string
		resolves               int
	}{
		{"nil root", `null`, `{}`, "unavailable", 0},
		{"empty agents", `{"agents":[]}`, `{}`, "unavailable", 0},
		{"ambiguous default", `{"agents":[{"provider":"a"},{"provider":"b"}]}`, `{}`, "invalid_request", 0},
		{"unknown provider", `{"agents":[{"provider":"a"}]}`, `{"provider":"b"}`, "invalid_request", 0},
		{"empty provider", `{"agents":[{"provider":""}]}`, `{}`, "invalid_request", 0},
		{"one directory no capability", `{"agents":[{"provider":"a"}]}`, `{"workingDirectories":["/work"]}`, "", 1},
		{"multiple no capabilities", `{"agents":[{"provider":"a"}]}`, `{"workingDirectories":["/a","/b"]}`, "unsupported", 0},
		{"multiple empty capabilities", `{"agents":[{"provider":"a","capabilities":{}}]}`, `{"workingDirectories":["/a","/b"]}`, "unsupported", 0},
		{"selected provider lacks capability", `{"agents":[{"provider":"a"},{"provider":"b","capabilities":{"multipleWorkingDirectories":{}}}]}`, `{"provider":"a","workingDirectories":["/a","/b"]}`, "unsupported", 0},
		{"selected provider supports multiple", `{"agents":[{"provider":"a"},{"provider":"b","capabilities":{"multipleWorkingDirectories":{}}}]}`, `{"provider":"b","workingDirectories":["/a","/b"]}`, "", 1},
		{"duplicate normalized POSIX", `{"agents":[{"provider":"a","capabilities":{"multipleWorkingDirectories":{}}}]}`, `{"workingDirectories":["/a/../work","file:///work"]}`, "invalid_request", 0},
		{"duplicate normalized Windows", `{"agents":[{"provider":"a","capabilities":{"multipleWorkingDirectories":{}}}]}`, `{"workingDirectories":["c:\\work","file:///C:/work"]}`, "invalid_request", 0},
		{"duplicate normalized UNC", `{"agents":[{"provider":"a","capabilities":{"multipleWorkingDirectories":{}}}]}`, `{"workingDirectories":["\\\\server\\share\\work","file://server/share/work"]}`, "invalid_request", 0},
		{"duplicate Windows drive root", `{"agents":[{"provider":"a","capabilities":{"multipleWorkingDirectories":{}}}]}`, `{"workingDirectories":["C:\\","file:///C:/"]}`, "invalid_request", 0},
		{"duplicate UNC share root", `{"agents":[{"provider":"a","capabilities":{"multipleWorkingDirectories":{}}}]}`, `{"workingDirectories":["\\\\server\\share","file://server/share/"]}`, "invalid_request", 0},
		{"duplicate drive URI traversal", `{"agents":[{"provider":"a","capabilities":{"multipleWorkingDirectories":{}}}]}`, `{"workingDirectories":["C:\\work","file:///c:/../../work"]}`, "invalid_request", 0},
		{"duplicate share URI traversal", `{"agents":[{"provider":"a","capabilities":{"multipleWorkingDirectories":{}}}]}`, `{"workingDirectories":["\\\\server\\share\\work","file://server/share/../../work"]}`, "invalid_request", 0},
		{"invalid relative directory", `{"agents":[{"provider":"a"}]}`, `{"workingDirectories":["relative"]}`, "invalid_request", 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b := newFakeBackend()
			s := testService(t, b, "one")
			var root *ahptypes.RootState
			if err := json.Unmarshal([]byte(tc.root), &root); err != nil {
				t.Fatal(err)
			}
			b.mu.Lock()
			b.roots["one"] = root
			b.mu.Unlock()
			c := model.Command{Principal: "alice", HostID: "one", Kind: "session.create", Body: json.RawMessage(tc.body)}
			p, err := s.prepare(context.Background(), c)
			if tc.code != "" {
				requireCode(t, err, tc.code)
			} else {
				if err != nil {
					t.Fatal(err)
				}
				params, ok := p.params.(*ahptypes.CreateSessionParams)
				if !ok || p.method != "createSession" || params.Provider == nil {
					t.Fatalf("prepared = %+v", p)
				}
				want := "a"
				if len(root.Agents) > 1 {
					want = "b"
				}
				if *params.Provider != want {
					t.Fatalf("provider = %q, want %q", *params.Provider, want)
				}
				calls := b.matching("resolveSessionConfig")
				if len(calls) != 1 {
					t.Fatalf("resolve calls = %+v", calls)
				}
				r := calls[0].params.(*ahptypes.ResolveSessionConfigParams)
				if r.Provider == nil || *r.Provider != want {
					t.Fatalf("resolve provider = %+v", r)
				}
				if len(params.WorkingDirectories) > 0 && (r.WorkingDirectory == nil || *r.WorkingDirectory != params.WorkingDirectories[0]) {
					t.Fatalf("resolve did not use primary directory: %+v", r)
				}
			}
			if got := len(b.matching("resolveSessionConfig")); got != tc.resolves {
				t.Fatalf("resolve calls = %d, want %d", got, tc.resolves)
			}
			if len(b.matching("Dispatch")) != 0 || len(b.matching("createSession")) != 0 {
				t.Fatal("prepare mutated upstream state")
			}
		})
	}
}

func TestCreateAndPatchConfigValidation(t *testing.T) {
	cases := []struct{ name, kind, body, resolved, code string }{
		{"create validates user types before defaults", "session.create", `{"config":{"x":1}}`, `{"x":"default"}`, "invalid_request"},
		{"create rejects readOnly user value", "session.create", `{"config":{"locked":"user"}}`, `{"x":"default","locked":"server"}`, "invalid_request"},
		{"create permits readOnly defaults", "session.create", `{}`, `{"x":"default","locked":"server"}`, ""},
		{"create rejects invalid resolved type", "session.create", `{}`, `{"x":1}`, "invalid_request"},
		{"create requires resolved keys", "session.create", `{}`, `{}`, "invalid_request"},
		{"patch mutable typed value", "session.patch", `{"config":{"x":"new"}}`, `{}`, ""},
		{"patch wrong type", "session.patch", `{"config":{"x":1}}`, `{}`, "invalid_request"},
		{"patch immutable", "session.patch", `{"config":{"fixed":"new"}}`, `{}`, "unsupported"},
		{"patch readOnly", "session.patch", `{"config":{"locked":"new"}}`, `{}`, "invalid_request"},
		{"patch unknown", "session.patch", `{"config":{"unknown":"new"}}`, `{}`, "invalid_request"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b := newFakeBackend()
			s := testService(t, b, "one")
			var schema ahptypes.SessionConfigSchema
			if err := json.Unmarshal([]byte(`{"type":"object","properties":{"x":{"type":"string","sessionMutable":true},"locked":{"type":"string","readOnly":true,"sessionMutable":true},"fixed":{"type":"string"}},"required":["x"]}`), &schema); err != nil {
				t.Fatal(err)
			}
			b.mu.Lock()
			b.sessions["one"][testSessionURI].Config = &ahptypes.SessionConfigState{Schema: schema}
			b.mu.Unlock()
			b.requestHook = func(_ context.Context, _, method string, _, out any) error {
				if method != "resolveSessionConfig" {
					return fmt.Errorf("unexpected request %s", method)
				}
				data, err := json.Marshal(schema)
				if err != nil {
					return err
				}
				return json.Unmarshal([]byte(`{"schema":`+string(data)+`,"values":`+tc.resolved+`}`), out)
			}
			c := testPatch(tc.body)
			if tc.kind == "session.create" {
				c = model.Command{Principal: "alice", HostID: "one", Kind: tc.kind, Body: json.RawMessage(tc.body)}
			}
			p, err := s.prepare(context.Background(), c)
			if tc.code != "" {
				requireCode(t, err, tc.code)
			} else {
				if err != nil {
					t.Fatal(err)
				}
				if tc.kind == "session.patch" {
					if len(p.actions) != 1 || p.channel != testSessionURI {
						t.Fatalf("patch = %+v", p)
					}
					a, ok := p.actions[0].Value.(*ahptypes.SessionConfigChangedAction)
					if !ok || a.Type != ahptypes.ActionTypeSessionConfigChanged || string(a.Config["x"]) != `"new"` {
						t.Fatalf("config action = %#v", p.actions[0].Value)
					}
				} else if params, ok := p.params.(*ahptypes.CreateSessionParams); !ok || string(params.Config["locked"]) != `"server"` {
					t.Fatalf("create = %+v", p)
				}
			}
			if len(b.matching("Dispatch")) != 0 || len(b.matching("createSession")) != 0 {
				t.Fatal("prepare performed mutation")
			}
		})
	}
}

// Decode fixtures through the generated unions, just like authoritative reads.
func validationChat(t *testing.T, b *fakeBackend, fields string) {
	t.Helper()
	chat := ahptypes.ChatState{Resource: ahptypes.URI(testChatURI), Status: ahptypes.SessionStatusIdle}
	if err := json.Unmarshal([]byte(`{`+fields+`}`), &chat); err != nil {
		t.Fatal(err)
	}
	b.mu.Lock()
	b.chats["one"][testChatURI] = &chat
	b.mu.Unlock()
}

func validationAction(t *testing.T, s *Service, b *fakeBackend, c model.Command, code string) ahptypes.StateAction {
	t.Helper()
	op, err := s.Execute(context.Background(), c)
	if code != "" {
		requireCode(t, err, code)
		if len(b.matching("Dispatch")) != 0 {
			t.Fatal("invalid command dispatched")
		}
		return ahptypes.StateAction{}
	}
	if err != nil {
		t.Fatal(err)
	}
	if op.Target != c.Target {
		t.Fatalf("operation target = %q, want exact %q", op.Target, c.Target)
	}
	awaitOperation(t, s, op, "confirmed", "")
	calls := b.matching("Dispatch")
	if len(calls) != 1 || calls[0].host != "one" || calls[0].uri != testChatURI {
		t.Fatalf("dispatches = %+v", calls)
	}
	return calls[0].action
}

func TestCommandStatusLegalBitsets(t *testing.T) {
	// InputNeeded includes InProgress in the generated protocol. Test the OR
	// explicitly: it must not be treated as an invalid combination of states.
	for _, activity := range []ahptypes.SessionStatus{ahptypes.SessionStatusIdle, ahptypes.SessionStatusError, ahptypes.SessionStatusInProgress, ahptypes.SessionStatusInputNeeded, ahptypes.SessionStatusInputNeeded | ahptypes.SessionStatusInProgress} {
		for _, flags := range []ahptypes.SessionStatus{0, ahptypes.SessionStatusIsRead, ahptypes.SessionStatusIsArchived, ahptypes.SessionStatusIsRead | ahptypes.SessionStatusIsArchived} {
			status := activity | flags
			t.Run(fmt.Sprintf("legal/%d", status), func(t *testing.T) {
				if !commandStatus(status) {
					t.Fatalf("legal status %d rejected", status)
				}
			})
		}
	}
	for _, status := range []ahptypes.SessionStatus{0, ahptypes.SessionStatusIsRead, ahptypes.SessionStatusIsArchived, 4, 16, 128, ahptypes.SessionStatusIdle | ahptypes.SessionStatusInProgress, ahptypes.SessionStatusError | ahptypes.SessionStatusInProgress, ahptypes.SessionStatusIdle | ahptypes.SessionStatusError, ahptypes.SessionStatusInputNeeded | 128} {
		t.Run(fmt.Sprintf("invalid/%d", status), func(t *testing.T) {
			if commandStatus(status) {
				t.Fatalf("invalid status %d accepted", status)
			}
		})
	}
}

func TestTurnCancelExactTargetAndStatus(t *testing.T) {
	cases := []struct {
		name, target string
		status       ahptypes.SessionStatus
		active       bool
		code         string
	}{
		{"exact active ID", "running", ahptypes.SessionStatusInProgress, true, ""},
		{"combined input flags", "running", ahptypes.SessionStatusInputNeeded | ahptypes.SessionStatusInProgress | ahptypes.SessionStatusIsRead | ahptypes.SessionStatusIsArchived, true, ""},
		{"wrong ID", "other", ahptypes.SessionStatusInProgress, true, "conflict"},
		{"case differs", "RUNNING", ahptypes.SessionStatusInProgress, true, "conflict"},
		{"empty ID", "", ahptypes.SessionStatusInProgress, true, "conflict"},
		{"no active turn", "running", ahptypes.SessionStatusIdle, false, "conflict"},
		{"active but idle", "running", ahptypes.SessionStatusIdle, true, "conflict"},
		{"in progress without active", "running", ahptypes.SessionStatusInProgress, false, "conflict"},
		{"unknown status bit", "running", ahptypes.SessionStatusInProgress | 128, true, "conflict"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b := newFakeBackend()
			s := testService(t, b, "one")
			b.mu.Lock()
			b.chats["one"][testChatURI].Status = tc.status
			b.sessions["one"][testSessionURI].Status = tc.status
			if tc.active {
				b.chats["one"][testChatURI].ActiveTurn = &ahptypes.ActiveTurn{Id: "running"}
			}
			b.mu.Unlock()
			c := testCommand("turn.cancel", `{}`)
			c.Target = tc.target
			a := validationAction(t, s, b, c, tc.code)
			if tc.code == "" {
				v, ok := a.Value.(*ahptypes.ChatTurnCancelledAction)
				if !ok || v.Type != ahptypes.ActionTypeChatTurnCancelled || v.TurnId != tc.target {
					t.Fatalf("cancel = %#v", a.Value)
				}
			}
		})
	}
}

func TestTurnResumeLatestResumableErrorOnly(t *testing.T) {
	resumable := `{"id":"latest","state":"error","responseParts":[{"kind":"error","error":{"message":"retry"},"resumable":true}]}`
	cases := []struct{ name, target, fields, code string }{
		{"latest error", "latest", `"turns":[` + resumable + `]`, ""},
		{"error with metadata flags", "latest", `"status":98,"turns":[` + resumable + `]`, ""},
		{"wrong ID", "other", `"turns":[` + resumable + `]`, "conflict"},
		{"case differs", "LATEST", `"turns":[` + resumable + `]`, "conflict"},
		{"empty ID", "", `"turns":[` + resumable + `]`, "conflict"},
		{"no turns", "latest", `"turns":[]`, "conflict"},
		{"older error", "latest", `"turns":[` + resumable + `,{"id":"newer","state":"complete","responseParts":[]}]`, "conflict"},
		{"complete state", "latest", `"turns":[{"id":"latest","state":"complete","responseParts":[{"kind":"error","resumable":true}]}]`, "conflict"},
		{"cancelled state", "latest", `"turns":[{"id":"latest","state":"cancelled","responseParts":[{"kind":"error","resumable":true}]}]`, "conflict"},
		{"no response", "latest", `"turns":[{"id":"latest","state":"error","responseParts":[]}]`, "conflict"},
		{"resumable absent", "latest", `"turns":[{"id":"latest","state":"error","responseParts":[{"kind":"error"}]}]`, "conflict"},
		{"resumable false", "latest", `"turns":[{"id":"latest","state":"error","responseParts":[{"kind":"error","resumable":false}]}]`, "conflict"},
		{"error not final part", "latest", `"turns":[{"id":"latest","state":"error","responseParts":[{"kind":"error","resumable":true},{"kind":"markdown","content":"after"}]}]`, "conflict"},
		{"active turn exists", "latest", `"status":8,"activeTurn":{"id":"running"},"turns":[` + resumable + `]`, "conflict"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b := newFakeBackend()
			s := testService(t, b, "one")
			validationChat(t, b, tc.fields)
			c := testCommand("turn.resume", `{}`)
			c.Target = tc.target
			a := validationAction(t, s, b, c, tc.code)
			if tc.code == "" {
				v, ok := a.Value.(*ahptypes.ChatTurnResumeAction)
				if !ok || v.Type != ahptypes.ActionTypeChatTurnResume || v.TurnId != tc.target {
					t.Fatalf("resume = %#v", a.Value)
				}
			}
		})
	}
}

func TestToolConfirmValidationAndTypedActions(t *testing.T) {
	cases := []struct {
		name, status, target, body, code string
		active                           bool
	}{
		{"approve invocation", "pending-confirmation", "tool", `{"turnId":"running","approved":true}`, "", true},
		{"reject invocation", "pending-confirmation", "tool", `{"turnId":"running","approved":false}`, "", true},
		{"approve result", "pending-result-confirmation", "tool", `{"turnId":"running","approved":true}`, "", true},
		{"reject result", "pending-result-confirmation", "tool", `{"turnId":"running","approved":false}`, "", true},
		{"missing decision", "pending-confirmation", "tool", `{"turnId":"running"}`, "invalid_request", true},
		{"missing turn", "pending-confirmation", "tool", `{"approved":false}`, "invalid_request", true},
		{"missing tool", "pending-confirmation", "", `{"turnId":"running","approved":true}`, "invalid_request", true},
		{"wrong turn", "pending-confirmation", "tool", `{"turnId":"other","approved":true}`, "conflict", true},
		{"wrong tool", "pending-confirmation", "other", `{"turnId":"running","approved":true}`, "conflict", true},
		{"case sensitive tool", "pending-confirmation", "TOOL", `{"turnId":"running","approved":true}`, "conflict", true},
		{"already complete", "completed", "tool", `{"turnId":"running","approved":true}`, "conflict", true},
		{"running tool", "running", "tool", `{"turnId":"running","approved":true}`, "conflict", true},
		{"historical tool only", "pending-confirmation", "tool", `{"turnId":"running","approved":true}`, "conflict", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b := newFakeBackend()
			s := testService(t, b, "one")
			parts := `[{"kind":"markdown","content":"before"},{"kind":"toolCall","toolCall":{"status":"pending-confirmation","toolCallId":"unrelated"}},{"kind":"toolCall","toolCall":{"status":"` + tc.status + `","toolCallId":"tool"}}]`
			fields := `"turns":[{"id":"running","state":"complete","responseParts":` + parts + `}]`
			if tc.active {
				fields = `"status":24,"activeTurn":{"id":"running","responseParts":` + parts + `}`
			}
			validationChat(t, b, fields)
			c := testCommand("tool.confirm", tc.body)
			c.Target = tc.target
			a := validationAction(t, s, b, c, tc.code)
			if tc.code != "" {
				return
			}
			var decision struct{ Approved bool }
			if err := json.Unmarshal([]byte(tc.body), &decision); err != nil {
				t.Fatal(err)
			}
			if tc.status == "pending-confirmation" {
				v, ok := a.Value.(*ahptypes.ChatToolCallConfirmedAction)
				if !ok || v.Type != ahptypes.ActionTypeChatToolCallConfirmed || v.TurnId != "running" || v.ToolCallId != "tool" || v.Approved != decision.Approved {
					t.Fatalf("confirmation = %#v", a.Value)
				}
			} else {
				v, ok := a.Value.(*ahptypes.ChatToolCallResultConfirmedAction)
				if !ok || v.Type != ahptypes.ActionTypeChatToolCallResultConfirmed || v.TurnId != "running" || v.ToolCallId != "tool" || v.Approved != decision.Approved {
					t.Fatalf("result confirmation = %#v", a.Value)
				}
			}
		})
	}
}

func TestToolConfirmAdvertisedOptions(t *testing.T) {
	options := `[{"id":"once","label":"Allow once","kind":"approve"},{"id":"always","label":"Always allow","kind":"approve"},{"id":"deny","label":"Deny","kind":"deny"}]`
	for _, tc := range []struct {
		name, status, options, selection, code string
		approved                               bool
	}{
		{"allow once", "pending-confirmation", options, "once", "", true},
		{"always allow", "pending-confirmation", options, "always", "", true},
		{"deny", "pending-confirmation", options, "deny", "", false},
		{"unknown option", "pending-confirmation", options, "invented", "invalid_request", true},
		{"empty option", "pending-confirmation", options, "", "invalid_request", true},
		{"wrong decision", "pending-confirmation", options, "always", "invalid_request", false},
		{"no options", "pending-confirmation", "[]", "always", "invalid_request", true},
		{"result confirmation", "pending-result-confirmation", "[]", "always", "invalid_request", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := newFakeBackend()
			s := testService(t, b, "one")
			validationChat(t, b, `"status":24,"activeTurn":{"id":"running","responseParts":[{"kind":"toolCall","toolCall":{"status":"`+tc.status+`","toolCallId":"tool","options":`+tc.options+`}}]}`)
			c := testCommand("tool.confirm", fmt.Sprintf(`{"turnId":"running","approved":%t,"selectedOptionId":%q}`, tc.approved, tc.selection))
			c.Target = "tool"
			a := validationAction(t, s, b, c, tc.code)
			if tc.code == "" {
				v, ok := a.Value.(*ahptypes.ChatToolCallConfirmedAction)
				if !ok || v.SelectedOptionId == nil || *v.SelectedOptionId != tc.selection || v.Approved != tc.approved {
					t.Fatalf("confirmation option = %#v", a.Value)
				}
			}
		})
	}
}

func TestInputSubmitValidationAndTypedAction(t *testing.T) {
	questions := `[{"kind":"text","id":"text","required":true,"min":1,"max":2},{"kind":"number","id":"number","min":1,"max":2},{"kind":"boolean","id":"bool"},{"kind":"single-select","id":"single","options":[{"id":"a"},{"id":"b"}]},{"kind":"multi-select","id":"multi","options":[{"id":"a"},{"id":"b"}],"min":1,"max":2},{"kind":"text","id":"optional"}]`
	validText := `"text":{"state":"submitted","value":{"kind":"text","value":"😀é"}}`
	cases := []struct {
		name, target, body, response, code string
		active                             bool
	}{
		{"typed answers", "request", `{"answers":{` + validText + `,"number":{"state":"submitted","value":{"kind":"number","value":1.5}},"bool":{"state":"submitted","value":{"kind":"boolean","value":false}},"single":{"state":"submitted","value":{"kind":"selected","value":"b"}},"multi":{"state":"submitted","value":{"kind":"selected-many","value":["a","b"]}},"optional":{"state":"skipped"}}}`, "", "", true},
		{"required only", "request", `{"answers":{` + validText + `}}`, "", "", true},
		{"missing answers", "request", `{}`, "", "invalid_request", true},
		{"missing required", "request", `{"answers":{}}`, "", "invalid_request", true},
		{"unknown question", "request", `{"answers":{` + validText + `,"unknown":{"state":"skipped"}}}`, "", "invalid_request", true},
		{"required skipped", "request", `{"answers":{"text":{"state":"skipped"}}}`, "", "invalid_request", true},
		{"wrong value kind", "request", `{"answers":{"text":{"state":"submitted","value":{"kind":"boolean","value":true}}}}`, "", "invalid_request", true},
		{"missing value", "request", `{"answers":{"text":{"state":"submitted","value":{"kind":"text"}}}}`, "", "invalid_request", true},
		{"unknown answer field", "request", `{"answers":{"text":{"state":"submitted","extra":true,"value":{"kind":"text","value":"x"}}}}`, "", "invalid_request", true},
		{"unknown value field", "request", `{"answers":{"text":{"state":"submitted","value":{"kind":"text","value":"x","extra":true}}}}`, "", "invalid_request", true},
		{"text too long", "request", `{"answers":{"text":{"state":"submitted","value":{"kind":"text","value":"abc"}}}}`, "", "invalid_request", true},
		{"number below min", "request", `{"answers":{` + validText + `,"number":{"state":"submitted","value":{"kind":"number","value":0}}}}`, "", "invalid_request", true},
		{"unknown option", "request", `{"answers":{` + validText + `,"single":{"state":"submitted","value":{"kind":"selected","value":"c"}}}}`, "", "invalid_request", true},
		{"duplicate selections", "request", `{"answers":{` + validText + `,"multi":{"state":"submitted","value":{"kind":"selected-many","value":["a","a"]}}}}`, "", "invalid_request", true},
		{"freeform not allowed", "request", `{"answers":{` + validText + `,"single":{"state":"submitted","value":{"kind":"selected","value":"","freeformValues":["custom"]}}}}`, "", "invalid_request", true},
		{"wrong request ID", "other", `{"answers":{` + validText + `}}`, "", "conflict", true},
		{"case sensitive request ID", "REQUEST", `{"answers":{` + validText + `}}`, "", "conflict", true},
		{"empty request ID", "", `{"answers":{` + validText + `}}`, "", "conflict", true},
		{"already answered", "request", `{"answers":{` + validText + `}}`, `,"response":"accept"`, "conflict", true},
		{"historical request only", "request", `{"answers":{` + validText + `}}`, "", "conflict", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b := newFakeBackend()
			s := testService(t, b, "one")
			// A draft answer must not silently satisfy the final required answer.
			parts := `[{"kind":"inputRequest","request":{"id":"unrelated"}},{"kind":"inputRequest","request":{"id":"request","questions":` + questions + `,"answers":{"text":{"state":"submitted","value":{"kind":"text","value":"draft"}}}}` + tc.response + `}]`
			fields := `"status":24,"activeTurn":{"id":"running","responseParts":` + parts + `}`
			if !tc.active {
				fields = `"turns":[{"id":"old","state":"complete","responseParts":` + parts + `}]`
			}
			validationChat(t, b, fields)
			c := testCommand("input.submit", tc.body)
			c.Target = tc.target
			a := validationAction(t, s, b, c, tc.code)
			if tc.code != "" {
				return
			}
			v, ok := a.Value.(*ahptypes.ChatInputCompletedAction)
			if !ok || v.Type != ahptypes.ActionTypeChatInputCompleted || v.RequestId != "request" || v.Response != ahptypes.ChatInputResponseKindAccept {
				t.Fatalf("input action = %#v", a.Value)
			}
			var wire struct{ Answers map[string]json.RawMessage }
			if err := json.Unmarshal([]byte(tc.body), &wire); err != nil {
				t.Fatal(err)
			}
			if len(v.Answers) != len(wire.Answers) {
				t.Fatalf("answers = %+v, want %d", v.Answers, len(wire.Answers))
			}
			for id, raw := range wire.Answers {
				var want ahptypes.ChatInputAnswer
				if err := json.Unmarshal(raw, &want); err != nil {
					t.Fatal(err)
				}
				if !reflect.DeepEqual(v.Answers[id], want) {
					t.Fatalf("typed answer %q = %#v, want %#v", id, v.Answers[id], want)
				}
			}
		})
	}
}

func TestQueueRemoveValidationAndTypedAction(t *testing.T) {
	cases := []struct {
		name, target, kind, code string
		want                     ahptypes.PendingMessageKind
	}{
		{"default queued kind", "queued", "", "", ahptypes.PendingMessageKindQueued},
		{"explicit queued", "queued", `,"kind":"queued"`, "", ahptypes.PendingMessageKindQueued},
		{"steering", "queued", `,"kind":"steering"`, "", ahptypes.PendingMessageKindSteering},
		{"unknown kind", "queued", `,"kind":"other"`, "conflict", ""},
		{"empty kind", "queued", `,"kind":""`, "conflict", ""},
		{"missing ID", "", "", "invalid_request", ""},
		{"unknown ID", "other", "", "conflict", ""},
		{"case sensitive ID", "QUEUED", "", "conflict", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b := newFakeBackend()
			s := testService(t, b, "one")
			validationChat(t, b, `"queuedMessages":[{"id":"unrelated"},{"id":"queued"`+tc.kind+`}]`)
			c := testCommand("queue.remove", `{}`)
			c.Target = tc.target
			a := validationAction(t, s, b, c, tc.code)
			if tc.code == "" {
				v, ok := a.Value.(*ahptypes.ChatPendingMessageRemovedAction)
				if !ok || v.Type != ahptypes.ActionTypeChatPendingMessageRemoved || v.Id != "queued" || v.Kind != tc.want {
					t.Fatalf("remove = %#v", a.Value)
				}
			}
		})
	}
}
