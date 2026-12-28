package ahpclient

import (
	"context"
	"encoding/json"
	"reflect"

	"github.com/dariopb/perch/pkg/model"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

type requestTicket struct {
	result <-chan result
	done   <-chan struct{}
}

type requestCompletion struct {
	method  string
	session string
	result  chan result
	value   []byte
	err     error
}

// Only the actor retires resources and schedules refreshes. Completions are
// delivered to their original connection's queue, never to a new generation.
func (h *host) commitRequest(c requestCompletion) {
	h.pendingRequests--
	if c.err == nil {
		if c.method == "disposeSession" {
			h.retireSession(c.session)
		}
		if c.method == "createSession" || c.method == "disposeSession" {
			select {
			case h.refresh <- struct{}{}:
			default:
			}
		}
	}
	c.result <- result{value: c.value, err: c.err}
}

type requestType struct {
	params reflect.Type
	result reflect.Type
}

func types[P, R any]() requestType { return requestType{reflect.TypeFor[P](), reflect.TypeFor[R]()} }

// This is a typed SDK boundary, not a public arbitrary-RPC forwarding API.
var requestTypes = map[string]requestType{
	"resourceList":             types[ahptypes.ResourceListParams, ahptypes.ResourceListResult](),
	"resourceResolve":          types[ahptypes.ResourceResolveParams, ahptypes.ResourceResolveResult](),
	"invokeChangesetOperation": types[ahptypes.InvokeChangesetOperationParams, ahptypes.InvokeChangesetOperationResult](),
	"createSession":            types[ahptypes.CreateSessionParams, struct{}](),
	"disposeSession":           types[ahptypes.DisposeSessionParams, struct{}](),
	"resolveSessionConfig":     types[ahptypes.ResolveSessionConfigParams, ahptypes.ResolveSessionConfigResult](),
	"listSessions":             types[ahptypes.ListSessionsParams, ahptypes.ListSessionsResult](),
	"completions":              types[ahptypes.CompletionsParams, ahptypes.CompletionsResult](),
	"sessionConfigCompletions": types[ahptypes.SessionConfigCompletionsParams, ahptypes.SessionConfigCompletionsResult](),
	"fetchTurns":               types[ahptypes.FetchTurnsParams, ahptypes.FetchTurnsResult](),
	"authenticate":             types[ahptypes.AuthenticateParams, ahptypes.AuthenticateResult](),
	"resourceRead":             types[ahptypes.ResourceReadParams, ahptypes.ResourceReadResult](),
}

func (b *Backend) Request(ctx context.Context, id, method string, params, out any) error {
	spec, ok := requestTypes[method]
	if !ok {
		return model.Err("unsupported", "Unsupported upstream request")
	}
	typ := reflect.TypeOf(params)
	if typ == reflect.PointerTo(spec.params) {
		if reflect.ValueOf(params).IsNil() {
			return model.Err("invalid_request", "Missing request parameters")
		}
	} else if typ != spec.params {
		return model.Err("invalid_request", "Incorrect typed request parameters")
	}
	if out != nil && (reflect.TypeOf(out) != reflect.PointerTo(spec.result) || reflect.ValueOf(out).IsNil()) {
		return model.Err("invalid_request", "Incorrect typed request result")
	}
	// Detached parameters and result storage avoid caller timeout races. Never
	// let background SDK decoding write directly into caller-owned memory.
	raw, err := json.Marshal(params)
	if err != nil {
		return model.Err("invalid_request", "Invalid request parameters")
	}
	owned := reflect.New(spec.params).Interface()
	if json.Unmarshal(raw, owned) != nil {
		return model.Err("invalid_request", "Invalid request parameters")
	}
	value, err := b.invoke(ctx, id, func(h *host) (any, error) {
		if h.pendingRequests >= 64 {
			return nil, model.Err("resource_limit", "Upstream request limit reached")
		}
		resultCh := make(chan result, 1)
		client, completions := h.client, h.completions
		c, cancel := context.WithTimeout(h.ctx, h.b.opts.RequestTimeout)
		c, span := h.b.obs.Start(c, "ahp."+method, h.config.ID)
		completion := requestCompletion{method: method, result: resultCh}
		if method == "disposeSession" {
			completion.session = owned.(*ahptypes.DisposeSessionParams).Channel
		}
		h.pendingRequests++
		h.b.wg.Add(1)
		go func() {
			defer h.b.wg.Done()
			defer cancel()
			defer span.End()
			response := reflect.New(spec.result).Interface()
			completion.err = client.Request(c, method, owned, response)
			if completion.err == nil {
				completion.value, completion.err = json.Marshal(response)
			}
			select {
			case completions <- completion:
			case <-client.Done():
			case <-h.ctx.Done():
			}
		}()
		return requestTicket{result: resultCh, done: client.Done()}, nil
	})
	if err != nil {
		return err
	}
	ticket := value.(requestTicket)
	var completed result
	select {
	case completed = <-ticket.result:
	case <-ticket.done:
		return unavailable()
	case <-ctx.Done():
		return safeError(ctx.Err())
	}
	if completed.err != nil {
		return safeError(completed.err)
	}
	if out != nil && json.Unmarshal(completed.value.([]byte), out) != nil {
		return model.Err("upstream_error", "Invalid upstream response")
	}
	return nil
}
