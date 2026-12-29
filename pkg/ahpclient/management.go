package ahpclient

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/dariopb/perch/pkg/model"
)

// This is the documented perch management API, not an arbitrary HTTP proxy.
// Derive its origin ONLY from the configured /ahp-bridge upstream, never from
// metadata or browser input. No redirects, cookies, proxies or token query URLs.
var managementHTTP = &http.Client{
	Transport:     &http.Transport{Proxy: nil, MaxIdleConns: 64, IdleConnTimeout: 30 * time.Second, ResponseHeaderTimeout: 10 * time.Second},
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

func (b *Backend) managementTarget(id, session string) (*host, string, error) {
	if _, err := model.URI(model.Handle(session), "ahp-session"); err != nil {
		return nil, "", err
	}
	b.mu.Lock()
	h := b.hosts[id]
	b.mu.Unlock()
	if h == nil {
		return nil, "", model.Err("host_unavailable", "Host is unavailable")
	}
	u, err := url.Parse(h.config.Endpoint)
	if err != nil || u.User != nil || u.Path != "/ahp-bridge" || u.RawPath != "" || (u.Scheme != "ws" && u.Scheme != "wss") {
		return nil, "", model.Err("unsupported", "No supported management endpoint")
	}
	if u.Scheme == "wss" {
		u.Scheme = "https"
	} else {
		u.Scheme = "http"
	}
	// url.PathEscape keeps a session ID a single segment, including slashes.
	u.Path = "/api/sessions/" + strings.TrimPrefix(session, "ahp-session:/") + "/config"
	u.RawPath = "/api/sessions/" + url.PathEscape(strings.TrimPrefix(session, "ahp-session:/")) + "/config"
	u.RawQuery = ""
	u.ForceQuery = false
	u.Fragment = ""
	return h, u.String(), nil
}

func (b *Backend) managementRequest(ctx context.Context, h *host, target, method string, body []byte) (*http.Response, error) {
	if h.ctx.Err() != nil {
		return nil, model.Err("host_unavailable", "Host changed")
	}
	ctx, cancel := context.WithTimeout(ctx, b.opts.RequestTimeout)
	stop := context.AfterFunc(h.ctx, cancel)
	defer func() { stop(); cancel() }()
	req, err := http.NewRequestWithContext(ctx, method, target, bytes.NewReader(body))
	if err != nil {
		return nil, model.Err("unsupported", "Invalid management endpoint")
	}
	if h.token != "" {
		req.Header.Set("Authorization", "Bearer "+h.token)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := managementHTTP.Do(req)
	if err != nil {
		return nil, model.Err("timeout", "Configuration outcome is unknown; reconcile session state before retrying")
	}
	// Read under the request deadline. Never log upstream bodies or raw errors.
	data, readErr := io.ReadAll(io.LimitReader(res.Body, (1<<20)+1))
	res.Body.Close()
	if readErr != nil || len(data) > 1<<20 {
		return nil, model.Err("timeout", "Configuration response could not be confirmed; reconcile before retrying")
	}
	res.Body = io.NopCloser(bytes.NewReader(data))
	return res, nil
}

// InferenceSupported detects the actual HTTP route with a READ ONLY request.
// Echo returns 405 + Allow: PATCH,PUT for an existing configuration route. A
// missing route, auth failure or redirect is never interpreted as write support.
func (b *Backend) InferenceSupported(ctx context.Context, id, session string) (bool, error) {
	h, target, err := b.managementTarget(id, session)
	if err != nil {
		if model.ErrorCode(err) == "unsupported" {
			return false, nil
		}
		return false, err
	}
	return b.inferenceSupported(ctx, h, target)
}

func (b *Backend) inferenceSupported(ctx context.Context, h *host, target string) (bool, error) {
	h.managementMu.Lock()
	defer h.managementMu.Unlock()
	if !h.managementChecked.IsZero() && time.Since(h.managementChecked) < 10*time.Second {
		return h.managementSupported, nil
	}
	res, err := b.managementRequest(ctx, h, target, http.MethodGet, nil)
	if err != nil {
		return false, err
	}
	defer res.Body.Close()
	supported := false
	if res.StatusCode == http.StatusMethodNotAllowed {
		for _, method := range strings.Split(res.Header.Get("Allow"), ",") {
			if strings.TrimSpace(method) == http.MethodPatch {
				supported = true
			}
		}
	}
	h.managementChecked = time.Now()
	h.managementSupported = supported
	return supported, nil
}

// ConfigureInference commits one typed patch once. It is never retried. The
// operation layer records ambiguous delivery as unknown, not as success/failure.
func (b *Backend) ConfigureInference(ctx context.Context, id, session string, patch model.InferenceConfig) error {
	if patch.Model == nil && patch.Reasoning == nil && patch.Permissions == nil {
		return model.Err("invalid_request", "Empty inference patch")
	}
	if patch.Permissions != nil && (patch.Model != nil || patch.Reasoning != nil) {
		return model.Err("invalid_request", "Permissions must be changed separately")
	}
	h, target, err := b.managementTarget(id, session)
	if err != nil {
		return err
	}
	supported, err := b.inferenceSupported(ctx, h, target)
	if err != nil {
		return err
	}
	if !supported {
		return model.Err("unsupported", "Host does not support session inference changes")
	}
	data, err := json.Marshal(patch)
	if err != nil {
		return model.Err("invalid_request", "Invalid inference patch")
	}
	res, err := b.managementRequest(ctx, h, target, http.MethodPatch, data)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	switch res.StatusCode {
	case http.StatusOK:
		var state struct {
			Model *struct {
				ID string `json:"id"`
			} `json:"model"`
			Reasoning   *string `json:"reasoning"`
			Permissions *string `json:"permissions"`
		}
		decoder := json.NewDecoder(res.Body)
		if decoder.Decode(&state) == nil && decoder.Decode(new(any)) == io.EOF {
			if patch.Permissions != nil {
				if state.Permissions != nil && *patch.Permissions == *state.Permissions {
					return nil
				}
				return model.Err("timeout", "Host response did not confirm permissions; reconcile before retrying")
			}
			if state.Model == nil || state.Model.ID == "" {
				return model.Err("timeout", "Host response did not confirm configuration; reconcile before retrying")
			}
			modelOK := patch.Model == nil || *patch.Model == state.Model.ID
			reasonOK := patch.Reasoning == nil || state.Reasoning != nil && (*patch.Reasoning == *state.Reasoning || *patch.Reasoning == "off" && *state.Reasoning == "")
			if modelOK && reasonOK {
				return nil
			}
		}
		return model.Err("timeout", "Host response did not confirm configuration; reconcile before retrying")
	case http.StatusBadRequest:
		return model.Err("invalid_request", "Host rejected session configuration")
	case http.StatusConflict:
		return model.Err("conflict", "Session must be idle and unchanged before applying configuration")
	case http.StatusUnauthorized, http.StatusForbidden:
		return model.Err("forbidden", "Host does not permit configuration changes")
	case http.StatusNotFound, http.StatusNotImplemented, http.StatusMethodNotAllowed:
		return model.Err("unsupported", "Host configuration endpoint is unavailable")
	default:
		return model.Err("timeout", "Host could not confirm configuration; reconcile before retrying")
	}
}
