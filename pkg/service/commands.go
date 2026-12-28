package service

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/url"
	"path"
	"reflect"
	"strconv"
	"strings"
	"time"

	"github.com/dariopb/perch/pkg/model"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

// prepared contains only validated, typed protocol work. The operation owner
// performs requests/dispatches and applies title after a new session is ready.
type prepared struct {
	channel   string
	actions   []ahptypes.StateAction
	method    string
	params    any
	session   string
	target    string
	title     string
	change    *model.ChangeSelection
	inference *model.InferenceConfig
}

// prepare never dispatches mutations or manages operation/acknowledgement state.
func (s *Service) prepare(ctx context.Context, c model.Command) (prepared, error) {
	var p prepared
	if !model.ValidHostID(c.HostID) {
		return p, commandInvalid("Invalid host ID")
	}
	// Decode before any upstream read, including unsupported operations.
	var body any
	switch c.Kind {
	case "changeset.invoke":
		body = &model.ChangeSelection{}
	case "session.create":
		body = &model.CreateSession{}
	case "session.patch":
		body = &model.SessionPatch{}
	case "chat.message":
		body = &model.Message{}
	case "tool.confirm":
		// A pointer distinguishes an explicit rejection from a missing decision.
		body = &struct {
			Approved         *bool   `json:"approved"`
			TurnID           string  `json:"turnId"`
			SelectedOptionID *string `json:"selectedOptionId,omitempty"`
		}{}
	case "input.submit":
		body = &struct {
			Answers map[string]json.RawMessage `json:"answers"`
		}{}
	case "session.dispose", "turn.cancel", "turn.resume", "queue.remove":
		body = &struct{}{}
	case "queue.order":
		body = &struct {
			Order []string `json:"order"`
		}{}
	default:
		return p, model.Err("unsupported", "Unsupported command")
	}
	if err := commandDecode(c.Body, body); err != nil {
		return p, err
	}
	var attachments []ahptypes.MessageAttachment
	if message, ok := body.(*model.Message); ok {
		var fields map[string]json.RawMessage
		_ = json.Unmarshal(c.Body, &fields)
		if message.Model != nil {
			if err := commandDecode(fields["model"], message.Model); err != nil {
				return p, err
			}
		}
		if len(message.Attachments) > 0 {
			var rows []json.RawMessage
			if json.Unmarshal(fields["attachments"], &rows) != nil {
				return p, commandInvalid("Invalid attachments")
			}
			for i, row := range rows {
				if err := commandDecode(row, &message.Attachments[i]); err != nil {
					return p, err
				}
			}
		}
		var err error
		attachments, err = messageAttachments(message.Attachments)
		if err != nil {
			return p, err
		}
	}
	if patch, ok := body.(*model.SessionPatch); ok && patch.Inference != nil {
		var fields map[string]json.RawMessage
		_ = json.Unmarshal(c.Body, &fields)
		if err := commandDecode(fields["inference"], patch.Inference); err != nil {
			return p, err
		}
	}
	if c.Kind == "session.create" {
		if c.Session != "" || c.Chat != "" || c.Target != "" {
			return p, commandInvalid("Creation cannot target an existing resource")
		}
		in := body.(*model.CreateSession)
		root, err := s.opts.Backend.Root(ctx, c.HostID)
		if err != nil {
			return p, err
		}
		if root == nil || len(root.Agents) == 0 {
			return p, model.Err("unavailable", "No agent providers available")
		}
		provider := in.Provider
		if provider == nil {
			// Do not guess the host's default when capabilities are ambiguous.
			if len(root.Agents) != 1 {
				return p, commandInvalid("Provider is required")
			}
			v := root.Agents[0].Provider
			provider = &v
		}
		var agent *ahptypes.AgentInfo
		for i := range root.Agents {
			if root.Agents[i].Provider == *provider {
				agent = &root.Agents[i]
				break
			}
		}
		if agent == nil || *provider == "" {
			return p, commandInvalid("Unknown provider")
		}
		if len(in.WorkingDirectories) > 1 && (agent.Capabilities == nil || agent.Capabilities.MultipleWorkingDirectories == nil) {
			return p, model.Err("unsupported", "Provider does not support multiple working directories")
		}
		dirs := make([]ahptypes.URI, 0, len(in.WorkingDirectories))
		seen := make(map[string]bool)
		for _, dir := range in.WorkingDirectories {
			u, err := commandDirectory(dir)
			if err != nil {
				return p, err
			}
			if seen[u] {
				return p, commandInvalid("Duplicate working directory")
			}
			seen[u] = true
			dirs = append(dirs, ahptypes.URI(u))
		}
		resolve := model.ResolveConfig{Provider: provider, Config: in.Config}
		if len(dirs) > 0 {
			v := string(dirs[0])
			resolve.WorkingDirectory = &v
		}
		config, err := s.Resolve(ctx, c.HostID, resolve)
		if err != nil {
			return p, err
		}
		if config == nil {
			return p, model.Err("unavailable", "Configuration is unavailable")
		}
		// Validate user values (including readOnly), then resolved defaults and required keys.
		if err := commandConfig(config.Schema, in.Config, false, false); err != nil {
			return p, err
		}
		if err := commandConfig(config.Schema, config.Values, false, true); err != nil {
			return p, err
		}
		u := "ahp-session:/" + model.NewID()
		p.channel, p.target, p.session, p.title = u, u, model.Handle(u), in.Title
		p.method = "createSession"
		p.params = &ahptypes.CreateSessionParams{Channel: ahptypes.URI(u), Provider: provider, WorkingDirectories: dirs, Config: config.Values}
		return p, nil
	}

	sessionURI, err := model.URI(c.Session, "ahp-session")
	if err != nil {
		return p, err
	}
	session, err := s.Session(ctx, c.HostID, c.Session)
	if err != nil {
		return p, err
	}
	if session.URI != sessionURI || session.Handle != c.Session || session.HostID != c.HostID {
		return p, model.Err("not_found", "Session not found")
	}
	if session.Stale || session.Lifecycle != ahptypes.SessionLifecycleReady || !commandStatus(session.Status) {
		return p, model.Err("conflict", "Session is not ready")
	}
	if c.Kind == "changeset.invoke" {
		s.configMu.Lock()
		defer s.configMu.Unlock()
		return s.prepareChange(ctx, c, body.(*model.ChangeSelection))
	}
	p.channel = sessionURI
	if c.Kind == "session.patch" || c.Kind == "session.dispose" {
		if c.Chat != "" || c.Target != "" {
			return prepared{}, commandInvalid("Unexpected command target")
		}
		if c.Kind == "session.dispose" {
			p.method, p.target = "disposeSession", sessionURI
			p.params = &ahptypes.DisposeSessionParams{Channel: ahptypes.URI(sessionURI)}
			return p, nil
		}
		in := body.(*model.SessionPatch)
		if in.Inference != nil {
			if in.Title != nil || in.Archived != nil || in.Config != nil {
				return prepared{}, commandInvalid("Inference changes must be a separate patch")
			}
			if _, ok := s.opts.Backend.(InferenceBackend); !ok {
				return prepared{}, model.Err("unsupported", "Inference changes are unavailable")
			}
			if err := commandInference(session.ModelState, *in.Inference); err != nil {
				return prepared{}, err
			}
			p.inference = in.Inference
			return p, nil
		}
		if in.Title == nil && in.Archived == nil && len(in.Config) == 0 {
			return prepared{}, commandInvalid("Empty session patch")
		}
		if in.Config != nil {
			if session.Config == nil {
				return prepared{}, model.Err("unsupported", "Session configuration is unavailable")
			}
			if err := commandConfig(session.Config.Schema, in.Config, true, false); err != nil {
				return prepared{}, err
			}
		}
		if in.Title != nil {
			p.actions = append(p.actions, ahptypes.StateAction{Value: &ahptypes.SessionTitleChangedAction{Type: ahptypes.ActionTypeSessionTitleChanged, Title: *in.Title}})
		}
		if in.Archived != nil {
			p.actions = append(p.actions, ahptypes.StateAction{Value: &ahptypes.SessionIsArchivedChangedAction{Type: ahptypes.ActionTypeSessionIsArchivedChanged, IsArchived: *in.Archived}})
		}
		if len(in.Config) > 0 {
			p.actions = append(p.actions, ahptypes.StateAction{Value: &ahptypes.SessionConfigChangedAction{Type: ahptypes.ActionTypeSessionConfigChanged, Config: in.Config}})
		}
		return p, nil
	}

	chatURI, err := model.URI(c.Chat, "ahp-chat")
	if err != nil {
		return prepared{}, err
	}
	associated := false
	for _, chat := range session.Chats {
		if chat.URI == chatURI && chat.Handle == c.Chat {
			associated = true
			break
		}
	}
	if !associated {
		return prepared{}, model.Err("not_found", "Chat does not belong to session")
	}
	chat, err := s.Chat(ctx, c.HostID, c.Session, c.Chat)
	if err != nil {
		return prepared{}, err
	}
	if chat.HostID != c.HostID || chat.Session != c.Session || chat.URI != chatURI || chat.Handle != c.Chat {
		return prepared{}, model.Err("not_found", "Chat does not belong to session")
	}
	if chat.Stale {
		return prepared{}, model.Err("conflict", "Chat state is stale")
	}
	// The public chat DTO deliberately omits upstream status/interactivity.
	// Read authoritative action targets as well as those fields without bypassing
	// the public association/staleness checks above.
	state, err := s.opts.Backend.Chat(ctx, c.HostID, chatURI)
	if err != nil {
		return prepared{}, err
	}
	if state == nil || string(state.Resource) != chatURI || !commandStatus(state.Status) {
		return prepared{}, model.Err("conflict", "Chat is not ready")
	}
	if state.Interactivity != nil && *state.Interactivity != ahptypes.ChatInteractivityFull {
		return prepared{}, model.Err("unsupported", "Chat is not interactive")
	}
	if (state.ActiveTurn != nil) != state.Status.Has(ahptypes.SessionStatusInProgress) {
		return prepared{}, model.Err("conflict", "Chat state changed")
	}
	p.channel = chatURI
	conflict := func() (prepared, error) {
		return prepared{}, model.Err("conflict", "Command target is no longer actionable")
	}
	switch c.Kind {
	case "chat.message":
		if c.Target != "" {
			return prepared{}, commandInvalid("Unexpected message target")
		}
		in := body.(*model.Message)
		if strings.TrimSpace(in.Text) == "" && len(attachments) == 0 {
			return prepared{}, commandInvalid("Message text or an attachment is required")
		}
		selection, err := s.messageModel(ctx, c.HostID, session, in.Model)
		if err != nil {
			return prepared{}, err
		}
		if session.Provider == "copilot" && in.Mode == "steer" {
			return prepared{}, model.Err("unsupported", "This agent supports queued follow-ups, not steering")
		}
		msg := ahptypes.Message{Model: selection, Text: in.Text, Attachments: attachments, Origin: ahptypes.MessageOrigin{Kind: ahptypes.MessageKindUser}}
		id := model.NewID()
		p.target = id
		switch in.Mode {
		case "send":
			if state.ActiveTurn != nil {
				return conflict()
			}
			p.actions = []ahptypes.StateAction{{Value: &ahptypes.ChatTurnStartedAction{Type: ahptypes.ActionTypeChatTurnStarted, TurnId: id, StartedAt: time.Now().UTC().Format(time.RFC3339Nano), Message: msg}}}
		case "steer", "queue":
			if in.Mode == "steer" && state.ActiveTurn == nil {
				return conflict()
			}
			kind := ahptypes.PendingMessageKindQueued
			if in.Mode == "steer" {
				kind = ahptypes.PendingMessageKindSteering
			}
			p.actions = []ahptypes.StateAction{{Value: &ahptypes.ChatPendingMessageSetAction{Type: ahptypes.ActionTypeChatPendingMessageSet, Kind: kind, Id: id, Message: msg}}}
		default:
			return prepared{}, commandInvalid("Mode must be send, steer, or queue")
		}
	case "turn.cancel":
		if c.Target == "" || state.ActiveTurn == nil || state.ActiveTurn.Id != c.Target {
			return conflict()
		}
		p.actions = []ahptypes.StateAction{{Value: &ahptypes.ChatTurnCancelledAction{Type: ahptypes.ActionTypeChatTurnCancelled, TurnId: c.Target}}}
		p.target = c.Target
	case "turn.resume":
		if c.Target == "" || state.ActiveTurn != nil || len(state.Turns) == 0 {
			return conflict()
		}
		turn := state.Turns[len(state.Turns)-1]
		if turn.Id != c.Target || turn.State != ahptypes.TurnStateError || len(turn.ResponseParts) == 0 {
			return conflict()
		}
		part, ok := turn.ResponseParts[len(turn.ResponseParts)-1].Value.(*ahptypes.ErrorResponsePart)
		if !ok || part.Resumable == nil || !*part.Resumable {
			return conflict()
		}
		p.actions = []ahptypes.StateAction{{Value: &ahptypes.ChatTurnResumeAction{Type: ahptypes.ActionTypeChatTurnResume, TurnId: c.Target}}}
		p.target = c.Target
	case "tool.confirm":
		in := body.(*struct {
			Approved         *bool   `json:"approved"`
			TurnID           string  `json:"turnId"`
			SelectedOptionID *string `json:"selectedOptionId,omitempty"`
		})
		if in.Approved == nil || in.TurnID == "" || c.Target == "" {
			return prepared{}, commandInvalid("Decision, turn ID, and tool ID are required")
		}
		if state.ActiveTurn == nil || state.ActiveTurn.Id != in.TurnID {
			return conflict()
		}
		found := false
		for _, part := range state.ActiveTurn.ResponseParts {
			tool, ok := part.Value.(*ahptypes.ToolCallResponsePart)
			if !ok {
				continue
			}
			switch pending := tool.ToolCall.Value.(type) {
			case *ahptypes.ToolCallPendingConfirmationState:
				if pending.ToolCallId == c.Target {
					if in.SelectedOptionID != nil {
						valid := false
						for _, option := range pending.Options {
							if option.Id == *in.SelectedOptionID && option.Id != "" &&
								((option.Kind == ahptypes.ConfirmationOptionKindApprove && *in.Approved) ||
									(option.Kind == ahptypes.ConfirmationOptionKindDeny && !*in.Approved)) {
								valid = true
								break
							}
						}
						if !valid {
							return prepared{}, commandInvalid("Select an advertised confirmation option matching the decision")
						}
					}
					p.actions = []ahptypes.StateAction{{Value: &ahptypes.ChatToolCallConfirmedAction{Type: ahptypes.ActionTypeChatToolCallConfirmed, TurnId: in.TurnID, ToolCallId: c.Target, Approved: *in.Approved, SelectedOptionId: in.SelectedOptionID}}}
					found = true
				}
			case *ahptypes.ToolCallPendingResultConfirmationState:
				if pending.ToolCallId == c.Target {
					if in.SelectedOptionID != nil {
						return prepared{}, commandInvalid("Result confirmations do not support option selection")
					}
					p.actions = []ahptypes.StateAction{{Value: &ahptypes.ChatToolCallResultConfirmedAction{Type: ahptypes.ActionTypeChatToolCallResultConfirmed, TurnId: in.TurnID, ToolCallId: c.Target, Approved: *in.Approved}}}
					found = true
				}
			}
			if found {
				break
			}
		}
		if !found {
			return conflict()
		}
		p.target = c.Target
	case "input.submit":
		if c.Target == "" || state.ActiveTurn == nil {
			return conflict()
		}
		var request *ahptypes.ChatInputRequest
		for _, part := range state.ActiveTurn.ResponseParts {
			if input, ok := part.Value.(*ahptypes.InputRequestResponsePart); ok && input.Request.Id == c.Target && input.Response == nil {
				request = &input.Request
				break
			}
		}
		if request == nil {
			return conflict()
		}
		in := body.(*struct {
			Answers map[string]json.RawMessage `json:"answers"`
		})
		if in.Answers == nil {
			return prepared{}, commandInvalid("Answers are required")
		}
		answers, err := commandAnswers(*request, in.Answers)
		if err != nil {
			return prepared{}, err
		}
		// The SDK's omitempty drops an empty replacement and the host may
		// then submit synced drafts. Fail closed rather than change intent.
		if len(answers) == 0 {
			return prepared{}, model.Err("unsupported", "Empty answer replacement is not supported by the protocol client")
		}
		p.actions = []ahptypes.StateAction{{Value: &ahptypes.ChatInputCompletedAction{Type: ahptypes.ActionTypeChatInputCompleted, RequestId: c.Target, Response: ahptypes.ChatInputResponseKindAccept, Answers: answers}}}
		p.target = c.Target
	case "queue.order":
		if c.Target != "" {
			return prepared{}, commandInvalid("Unexpected queue ordering target")
		}
		in := body.(*struct {
			Order []string `json:"order"`
		})
		if in.Order == nil {
			return prepared{}, commandInvalid("Queue order is required")
		}
		seen := make(map[string]bool, len(in.Order))
		for _, id := range in.Order {
			if id == "" || seen[id] {
				return prepared{}, commandInvalid("Queue order contains an empty or duplicate ID")
			}
			seen[id] = true
		}
		// Require a complete permutation of the authoritative queued IDs. Steering
		// messages (including the separate steering slot) are never order targets.
		queued := make(map[string]bool)
		for _, pending := range state.QueuedMessages {
			if pending.Kind != nil && *pending.Kind != ahptypes.PendingMessageKindQueued {
				continue
			}
			if pending.Id == "" || queued[pending.Id] {
				return conflict()
			}
			queued[pending.Id] = true
		}
		if len(seen) != len(queued) {
			return conflict()
		}
		for id := range seen {
			if !queued[id] {
				return conflict()
			}
		}
		p.actions = []ahptypes.StateAction{{Value: &ahptypes.ChatQueuedMessagesReorderedAction{Type: ahptypes.ActionTypeChatQueuedMessagesReordered, Order: in.Order}}}
	case "queue.remove":
		if c.Target == "" {
			return prepared{}, commandInvalid("Queue ID is required")
		}
		found := false
		for _, pending := range state.QueuedMessages {
			if pending.Id != c.Target {
				continue
			}
			kind := ahptypes.PendingMessageKindQueued
			if pending.Kind != nil {
				kind = *pending.Kind
			}
			if kind != ahptypes.PendingMessageKindQueued && kind != ahptypes.PendingMessageKindSteering {
				return conflict()
			}
			p.actions = []ahptypes.StateAction{{Value: &ahptypes.ChatPendingMessageRemovedAction{Type: ahptypes.ActionTypeChatPendingMessageRemoved, Id: c.Target, Kind: kind}}}
			found = true
			break
		}
		if !found {
			return conflict()
		}
		p.target = c.Target
	}
	return p, nil
}

func commandInvalid(message string) error { return model.Err("invalid_request", message) }

func commandStatus(status ahptypes.SessionStatus) bool {
	activity := status &^ (ahptypes.SessionStatusIsRead | ahptypes.SessionStatusIsArchived)
	return activity == ahptypes.SessionStatusIdle || activity == ahptypes.SessionStatusError || activity == ahptypes.SessionStatusInProgress || activity == ahptypes.SessionStatusInputNeeded
}

// commandDecode rejects null at any depth, duplicate members, non-object DTOs,
// unknown members (case-sensitive), and trailing data. Token validation also
// covers RawMessage fields, which encoding/json otherwise leaves unchecked.
func commandDecode(raw json.RawMessage, dst any) error {
	if len(raw) == 0 || len(raw) > 1<<20 {
		return commandInvalid("JSON body is required and must not exceed 1 MiB")
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	if err := commandTokens(d, 0); err != nil {
		return err
	}
	if _, err := d.Token(); err != io.EOF {
		return commandInvalid("Trailing JSON data")
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return commandInvalid("JSON body must be an object")
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return commandInvalid("Invalid JSON body")
	}
	t := reflect.TypeOf(dst).Elem()
	allowed := make(map[string]bool)
	for i := 0; i < t.NumField(); i++ {
		name := strings.Split(t.Field(i).Tag.Get("json"), ",")[0]
		if name != "" && name != "-" {
			allowed[name] = true
		}
	}
	for name := range fields {
		if !allowed[name] {
			return commandInvalid("Unknown JSON field")
		}
	}
	d = json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if err := d.Decode(dst); err != nil {
		return commandInvalid("Invalid JSON body")
	}
	return nil
}

func commandTokens(d *json.Decoder, depth int) error {
	if depth > 128 {
		return commandInvalid("JSON nesting is too deep")
	}
	token, err := d.Token()
	if err != nil || token == nil {
		return commandInvalid("Invalid or null JSON value")
	}
	delim, ok := token.(json.Delim)
	if !ok {
		return nil
	}
	switch delim {
	case '{':
		seen := make(map[string]bool)
		for d.More() {
			key, err := d.Token()
			if err != nil {
				return commandInvalid("Invalid JSON object")
			}
			name, ok := key.(string)
			if !ok || seen[name] {
				return commandInvalid("Duplicate JSON field")
			}
			seen[name] = true
			if err := commandTokens(d, depth+1); err != nil {
				return err
			}
		}
	case '[':
		for d.More() {
			if err := commandTokens(d, depth+1); err != nil {
				return err
			}
		}
	default:
		return commandInvalid("Invalid JSON value")
	}
	end, err := d.Token()
	if err != nil || (delim == '{' && end != json.Delim('}')) || (delim == '[' && end != json.Delim(']')) {
		return commandInvalid("Invalid JSON value")
	}
	return nil
}

// Directories refer to the upstream host, never the local filesystem. Absolute
// POSIX paths, Windows drive paths, and UNC paths are converted to file URIs;
// explicit hierarchical URI schemes are preserved. Backend.Root does not
// expose initialize.pathStyle, so relative/drive-relative paths are rejected.
func commandDirectory(dir string) (string, error) {
	if dir == "" || strings.TrimSpace(dir) != dir || strings.ContainsAny(dir, "\x00\r\n") {
		return "", commandInvalid("Invalid working directory")
	}
	if len(dir) >= 3 && ((dir[0] >= 'A' && dir[0] <= 'Z') || (dir[0] >= 'a' && dir[0] <= 'z')) && dir[1] == ':' && (dir[2] == '\\' || dir[2] == '/') {
		drive := strings.ToUpper(dir[:1]) + ":"
		tail := path.Clean("/" + strings.ReplaceAll(dir[3:], "\\", "/"))
		return (&url.URL{Scheme: "file", Path: "/" + drive + tail}).String(), nil
	}
	if strings.HasPrefix(dir, "\\\\") {
		parts := strings.SplitN(strings.ReplaceAll(dir[2:], "\\", "/"), "/", 3)
		if len(parts) < 2 || parts[0] == "" || parts[1] == "" || parts[1] == "." || parts[1] == ".." || strings.ContainsAny(parts[0], " ?#@:%[]") {
			return "", commandInvalid("Invalid UNC working directory")
		}
		tail := "/"
		if len(parts) == 3 {
			tail = path.Clean("/" + parts[2])
		}
		return (&url.URL{Scheme: "file", Host: parts[0], Path: "/" + parts[1] + tail}).String(), nil
	}
	if strings.Contains(dir, "\\") {
		return "", commandInvalid("Invalid working directory")
	}
	if strings.HasPrefix(dir, "/") {
		return (&url.URL{Scheme: "file", Path: path.Clean(dir)}).String(), nil
	}
	u, err := url.Parse(dir)
	if err != nil || u.Scheme == "" || u.Opaque != "" || !strings.HasPrefix(u.Path, "/") || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", commandInvalid("Working directory must be an absolute path or URI")
	}
	if strings.ContainsAny(u.Path, "\x00\r\n\\") {
		return "", commandInvalid("Invalid working directory")
	}
	// Identify file URI roots before cleaning: traversal may clean the tail,
	// but must never remove the drive or UNC share itself.
	u.RawPath = ""
	switch {
	case u.Scheme == "file" && u.Host == "" && len(u.Path) >= 3 && u.Path[2] == ':' && (len(u.Path) == 3 || u.Path[3] == '/') && ((u.Path[1] >= 'a' && u.Path[1] <= 'z') || (u.Path[1] >= 'A' && u.Path[1] <= 'Z')):
		u.Path = "/" + strings.ToUpper(u.Path[1:2]) + ":" + path.Clean("/"+u.Path[3:])
	case u.Scheme == "file" && u.Host != "":
		parts := strings.SplitN(u.Path[1:], "/", 2)
		if parts[0] == "" || parts[0] == "." || parts[0] == ".." {
			return "", commandInvalid("Invalid UNC working directory")
		}
		tail := "/"
		if len(parts) == 2 {
			tail = path.Clean("/" + parts[1])
		}
		u.Path = "/" + parts[0] + tail
	default:
		u.Path = path.Clean(u.Path)
	}
	return u.String(), nil
}

func commandConfig(schema ahptypes.SessionConfigSchema, values map[string]json.RawMessage, mutable, resolved bool) error {
	if schema.Type != "object" {
		return model.Err("unsupported", "Unsupported configuration schema")
	}
	for key, raw := range values {
		property, ok := schema.Properties[key]
		if !ok {
			return commandInvalid("Unknown configuration property")
		}
		if !resolved && property.ReadOnly != nil && *property.ReadOnly {
			return commandInvalid("Configuration property is read-only")
		}
		if mutable && (property.SessionMutable == nil || !*property.SessionMutable) {
			return model.Err("unsupported", "Configuration property is not session-mutable")
		}
		p := ahptypes.ConfigPropertySchema{Type: property.Type, Enum: property.Enum, Items: property.Items, MinItems: property.MinItems, MaxItems: property.MaxItems, Properties: property.Properties, Required: property.Required, AdditionalProperties: property.AdditionalProperties}
		if property.EnumDynamic != nil && *property.EnumDynamic {
			p.Enum = nil
		}
		var value any
		d := json.NewDecoder(bytes.NewReader(raw))
		d.UseNumber()
		if err := commandTokens(d, 0); err != nil {
			return err
		}
		if _, err := d.Token(); err != io.EOF {
			return commandInvalid("Invalid configuration value")
		}
		d = json.NewDecoder(bytes.NewReader(raw))
		d.UseNumber()
		if err := d.Decode(&value); err != nil {
			return commandInvalid("Invalid configuration value")
		}
		if err := commandConfigValue(p, value, 0); err != nil {
			return err
		}
	}
	if resolved {
		for _, key := range schema.Required {
			if _, ok := values[key]; !ok {
				return commandInvalid("Required configuration property is missing")
			}
		}
	}
	return nil
}

func commandConfigValue(p ahptypes.ConfigPropertySchema, value any, depth int) error {
	bad := func() error { return commandInvalid("Configuration value does not match schema") }
	if depth > 128 || value == nil {
		return bad()
	}
	if len(p.Enum) > 0 {
		found := false
		for _, raw := range p.Enum {
			var v any
			d := json.NewDecoder(bytes.NewReader(raw))
			d.UseNumber()
			if d.Decode(&v) == nil && commandJSONEqual(v, value) {
				found = true
				break
			}
		}
		if !found {
			return bad()
		}
	}
	switch p.Type {
	case "string":
		if _, ok := value.(string); !ok {
			return bad()
		}
	case "boolean":
		if _, ok := value.(bool); !ok {
			return bad()
		}
	case "number", "integer":
		n, ok := value.(json.Number)
		if !ok {
			return bad()
		}
		_, exponent, ok := commandNumber(n)
		if !ok || (p.Type == "integer" && exponent < 0) {
			return bad()
		}
	case "array":
		v, ok := value.([]any)
		if !ok {
			return bad()
		}
		if p.MinItems != nil && int64(len(v)) < *p.MinItems || p.MaxItems != nil && int64(len(v)) > *p.MaxItems {
			return bad()
		}
		if p.Items != nil {
			for _, item := range v {
				if err := commandConfigValue(*p.Items, item, depth+1); err != nil {
					return err
				}
			}
		}
	case "object":
		v, ok := value.(map[string]any)
		if !ok {
			return bad()
		}
		for _, key := range p.Required {
			if _, ok := v[key]; !ok {
				return bad()
			}
		}
		for key, item := range v {
			property, ok := p.Properties[key]
			if !ok {
				if p.AdditionalProperties == nil {
					return bad()
				}
				property = *p.AdditionalProperties
			}
			if err := commandConfigValue(property, item, depth+1); err != nil {
				return err
			}
		}
	default:
		return model.Err("unsupported", "Unsupported configuration property type")
	}
	return nil
}

func commandJSONEqual(a, b any) bool {
	if n, ok := a.(json.Number); ok {
		m, ok := b.(json.Number)
		if !ok {
			return false
		}
		x, xe, ok := commandNumber(n)
		y, ye, good := commandNumber(m)
		return ok && good && x == y && xe == ye
	}
	switch a := a.(type) {
	case []any:
		b, ok := b.([]any)
		if !ok || len(a) != len(b) {
			return false
		}
		for i := range a {
			if !commandJSONEqual(a[i], b[i]) {
				return false
			}
		}
		return true
	case map[string]any:
		b, ok := b.(map[string]any)
		if !ok || len(a) != len(b) {
			return false
		}
		for k, v := range a {
			w, ok := b[k]
			if !ok || !commandJSONEqual(v, w) {
				return false
			}
		}
		return true
	default:
		return reflect.DeepEqual(a, b)
	}
}

// commandNumber normalizes a decimal without expanding its exponent. This
// avoids allocating enormous integers for short inputs such as 1e1000000000.
// The returned coefficient has no leading/trailing zeros; exponent >= 0
// therefore means the number is integral. Input has already been JSON-decoded.
func commandNumber(n json.Number) (string, int64, bool) {
	text := string(n)
	negative := strings.HasPrefix(text, "-")
	if negative {
		text = text[1:]
	}
	var exponent int64
	if i := strings.IndexAny(text, "eE"); i >= 0 {
		var err error
		exponent, err = strconv.ParseInt(text[i+1:], 10, 32)
		if err != nil {
			return "", 0, false
		}
		text = text[:i]
	}
	if i := strings.IndexByte(text, '.'); i >= 0 {
		exponent -= int64(len(text) - i - 1)
		text = text[:i] + text[i+1:]
	}
	text = strings.TrimLeft(text, "0")
	if text == "" {
		return "0", 0, true
	}
	trimmed := strings.TrimRight(text, "0")
	exponent += int64(len(text) - len(trimmed))
	if negative {
		trimmed = "-" + trimmed
	}
	return trimmed, exponent, true
}

// Decode generated answer unions through strict concrete wire DTOs: generated
// UnmarshalJSON methods alone intentionally tolerate unknown protocol members.
func commandAnswer(raw json.RawMessage) (ahptypes.ChatInputAnswer, error) {
	var wire struct {
		State          ahptypes.ChatInputAnswerState `json:"state"`
		Value          json.RawMessage               `json:"value"`
		FreeformValues []string                      `json:"freeformValues,omitempty"`
	}
	if err := commandDecode(raw, &wire); err != nil {
		return ahptypes.ChatInputAnswer{}, err
	}
	if wire.State == ahptypes.ChatInputAnswerStateSkipped {
		if len(wire.Value) != 0 {
			return ahptypes.ChatInputAnswer{}, commandInvalid("Skipped answer cannot contain a value")
		}
		return ahptypes.ChatInputAnswer{Value: &ahptypes.ChatInputSkipped{State: wire.State, FreeformValues: wire.FreeformValues}}, nil
	}
	if wire.State != ahptypes.ChatInputAnswerStateSubmitted || wire.FreeformValues != nil {
		return ahptypes.ChatInputAnswer{}, commandInvalid("Invalid answer state")
	}
	var discriminator struct {
		Kind ahptypes.ChatInputAnswerValueKind `json:"kind"`
	}
	if json.Unmarshal(wire.Value, &discriminator) != nil {
		return ahptypes.ChatInputAnswer{}, commandInvalid("Answer value is required")
	}
	var value ahptypes.ChatInputAnswerValue
	var dst any
	switch discriminator.Kind {
	case ahptypes.ChatInputAnswerValueKindText:
		v := &ahptypes.ChatInputTextAnswerValue{}
		dst, value.Value = v, v
	case ahptypes.ChatInputAnswerValueKindNumber:
		v := &ahptypes.ChatInputNumberAnswerValue{}
		dst, value.Value = v, v
	case ahptypes.ChatInputAnswerValueKindBoolean:
		v := &ahptypes.ChatInputBooleanAnswerValue{}
		dst, value.Value = v, v
	case ahptypes.ChatInputAnswerValueKindSelected:
		v := &ahptypes.ChatInputSelectedAnswerValue{}
		dst, value.Value = v, v
	case ahptypes.ChatInputAnswerValueKindSelectedMany:
		v := &ahptypes.ChatInputSelectedManyAnswerValue{}
		dst, value.Value = v, v
	default:
		return ahptypes.ChatInputAnswer{}, commandInvalid("Unknown answer value kind")
	}
	if err := commandDecode(wire.Value, dst); err != nil {
		return ahptypes.ChatInputAnswer{}, err
	}
	var fields map[string]json.RawMessage
	_ = json.Unmarshal(wire.Value, &fields)
	if _, ok := fields["value"]; !ok {
		return ahptypes.ChatInputAnswer{}, commandInvalid("Answer value is required")
	}
	return ahptypes.ChatInputAnswer{Value: &ahptypes.ChatInputAnswered{State: wire.State, Value: value}}, nil
}

func commandAnswers(request ahptypes.ChatInputRequest, raw map[string]json.RawMessage) (map[string]ahptypes.ChatInputAnswer, error) {
	// An explicit final replacement must satisfy all required questions; do not
	// accidentally submit invisible stale draft answers.
	questions := make(map[string]ahptypes.ChatInputQuestion)
	for _, q := range request.Questions {
		id, _, err := commandQuestion(q)
		if err != nil {
			return nil, err
		}
		if id == "" {
			return nil, commandInvalid("Invalid input question")
		}
		if _, exists := questions[id]; exists {
			return nil, commandInvalid("Duplicate input question ID")
		}
		questions[id] = q
	}
	answers := make(map[string]ahptypes.ChatInputAnswer, len(raw))
	for id, data := range raw {
		q, ok := questions[id]
		if !ok {
			return nil, commandInvalid("Unknown input question ID")
		}
		a, err := commandAnswer(data)
		if err != nil {
			return nil, err
		}
		if err := commandValidateAnswer(q, a); err != nil {
			return nil, err
		}
		answers[id] = a
	}
	for id, q := range questions {
		_, required, _ := commandQuestion(q)
		if required {
			if _, ok := answers[id]; !ok {
				return nil, commandInvalid("Required input answer is missing")
			}
		}
	}
	return answers, nil
}

func commandQuestion(q ahptypes.ChatInputQuestion) (string, bool, error) {
	var id string
	var required *bool
	switch v := q.Value.(type) {
	case *ahptypes.ChatInputTextQuestion:
		id, required = v.Id, v.Required
	case *ahptypes.ChatInputNumberQuestion:
		id, required = v.Id, v.Required
	case *ahptypes.ChatInputBooleanQuestion:
		id, required = v.Id, v.Required
	case *ahptypes.ChatInputSingleSelectQuestion:
		id, required = v.Id, v.Required
	case *ahptypes.ChatInputMultiSelectQuestion:
		id, required = v.Id, v.Required
	default:
		return "", false, model.Err("unsupported", "Unsupported input question")
	}
	return id, required != nil && *required, nil
}

func commandValidateAnswer(q ahptypes.ChatInputQuestion, a ahptypes.ChatInputAnswer) error {
	bad := func() error { return commandInvalid("Answer does not match input question") }
	_, required, err := commandQuestion(q)
	if err != nil {
		return err
	}
	if _, skipped := a.Value.(*ahptypes.ChatInputSkipped); skipped {
		if required {
			return bad()
		}
		return nil
	}
	answered, ok := a.Value.(*ahptypes.ChatInputAnswered)
	if !ok {
		return bad()
	}
	switch question := q.Value.(type) {
	case *ahptypes.ChatInputTextQuestion:
		v, ok := answered.Value.Value.(*ahptypes.ChatInputTextAnswerValue)
		if !ok {
			return bad()
		}
		n := int64(len([]rune(v.Value)))
		if required && n == 0 || question.Min != nil && n < *question.Min || question.Max != nil && n > *question.Max {
			return bad()
		}
	case *ahptypes.ChatInputNumberQuestion:
		v, ok := answered.Value.Value.(*ahptypes.ChatInputNumberAnswerValue)
		if !ok {
			return bad()
		}
		if question.Min != nil && v.Value < *question.Min || question.Max != nil && v.Value > *question.Max {
			return bad()
		}
	case *ahptypes.ChatInputBooleanQuestion:
		if _, ok := answered.Value.Value.(*ahptypes.ChatInputBooleanAnswerValue); !ok {
			return bad()
		}
	case *ahptypes.ChatInputSingleSelectQuestion:
		v, ok := answered.Value.Value.(*ahptypes.ChatInputSelectedAnswerValue)
		if !ok {
			return bad()
		}
		if err := commandSelections(question.Options, []string{v.Value}, v.FreeformValues, question.AllowFreeformInput); err != nil {
			return err
		}
	case *ahptypes.ChatInputMultiSelectQuestion:
		v, ok := answered.Value.Value.(*ahptypes.ChatInputSelectedManyAnswerValue)
		if !ok {
			return bad()
		}
		n := int64(len(v.Value) + len(v.FreeformValues))
		if required && n == 0 || question.Min != nil && n < *question.Min || question.Max != nil && n > *question.Max {
			return bad()
		}
		if err := commandSelections(question.Options, v.Value, v.FreeformValues, question.AllowFreeformInput); err != nil {
			return err
		}
	default:
		return bad()
	}
	return nil
}

func commandSelections(options []ahptypes.ChatInputOption, selected, freeform []string, allow *bool) error {
	if len(freeform) > 0 && (allow == nil || !*allow) {
		return commandInvalid("Freeform input is not supported")
	}
	seen := make(map[string]bool)
	for _, id := range selected {
		// Single-select freeform answers can use an empty selection ID.
		if id == "" && len(freeform) > 0 {
			continue
		}
		found := false
		for _, option := range options {
			if option.Id == id {
				found = true
				break
			}
		}
		if !found || seen[id] {
			return commandInvalid("Invalid selected option ID")
		}
		seen[id] = true
	}
	for _, text := range freeform {
		if strings.TrimSpace(text) == "" {
			return commandInvalid("Empty freeform answer")
		}
	}
	return nil
}
