package persistence

import (
	"context"
	"encoding/json"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/dariopb/perch/pkg/config"
	"github.com/dariopb/perch/pkg/model"
	"go.yaml.in/yaml/v3"
)

// File owns a detached configuration and its adapters. Do not copy it after use.
// All fields are private so JSON serialization cannot expose credentials.
type File struct {
	mu          sync.RWMutex
	path        string
	initial     config.Options
	state       state
	fingerprint fingerprint
}

type record struct {
	host      model.Host
	secret    string
	tokenFile string
}

type state struct {
	hosts    map[string]record
	settings model.Settings
}

func failure() error { return model.Err("persistence_failed", "Could not save configuration") }
func invalid() error { return model.Err("invalid_request", "Invalid persistent configuration") }

// New constructs detached state from already loaded, validated options. path
// must be explicit and absolute. No directory or file is created by New.
func New(path string, initial config.Options) (*File, error) {
	if path == "" || !filepath.IsAbs(path) {
		return nil, failure()
	}
	path = filepath.Clean(path)
	fp, err := inspect(path)
	if err != nil {
		return nil, failure()
	}
	settings, err := normalizeSettings(initial.Settings)
	if err != nil {
		return nil, err
	}
	f := &File{path: path, initial: initial, fingerprint: fp,
		state: state{hosts: make(map[string]record), settings: settings}}
	// Host slice and Enabled pointers must not alias the caller's options.
	// Hosts are reconstructed explicitly on serialization, not from initial.
	f.initial.Hosts = nil
	f.initial.AuthToken = ""
	f.initial.HTTPToken = ""
	for _, h := range initial.Hosts {
		if !model.ValidHostID(h.ID) || !validSecret(h.Token) {
			return nil, invalid()
		}
		if _, exists := f.state.hosts[h.ID]; exists {
			return nil, invalid()
		}
		enabled := h.Enabled == nil || *h.Enabled
		f.state.hosts[h.ID] = record{host: model.Host{ID: h.ID, Label: h.Label,
			Endpoint: h.Endpoint, Enabled: enabled}, secret: h.Token, tokenFile: h.TokenFile}
	}
	return f, nil
}

// Registry returns a host registry and atomic host/credential store sharing File.
func (f *File) Registry() *RegistryAdapter { return &RegistryAdapter{file: f} }

// Secrets returns the credential adapter sharing File's transaction lock.
func (f *File) Secrets() *SecretAdapter { return &SecretAdapter{file: f} }

func normalizeSettings(s model.Settings) (model.Settings, error) {
	if s.Theme == "" {
		s.Theme = "system"
	}
	switch s.Theme {
	case "system", "light", "dark":
		return model.Settings{Theme: s.Theme}, nil
	default:
		return model.Settings{}, invalid()
	}
}

func validSecret(s string) bool {
	// YAML is Unicode text. Reject rather than emitting !!binary, which the
	// strict configuration loader deliberately does not accept.
	return utf8.ValidString(s) && len(s) <= 64<<10 && !strings.ContainsAny(s, "\x00\r\n")
}

// GetSettings returns only shared UI preferences, never user/session state.
func (f *File) GetSettings(ctx context.Context) (model.Settings, error) {
	if err := ctx.Err(); err != nil {
		return model.Settings{}, err
	}
	f.mu.RLock()
	defer f.mu.RUnlock()
	if err := ctx.Err(); err != nil {
		return model.Settings{}, err
	}
	return f.state.settings, nil
}

// PutSettings atomically persists the theme along with all other configuration.
func (f *File) PutSettings(ctx context.Context, settings model.Settings) error {
	s, err := normalizeSettings(settings)
	if err != nil {
		return err
	}
	return f.update(ctx, func(next *state) error { next.settings = s; return nil })
}

// Save writes the complete effective configuration, including initial hosts.
func (f *File) Save(ctx context.Context) error {
	return f.update(ctx, func(*state) error { return nil })
}

func (f *File) update(ctx context.Context, change func(*state) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	next := state{hosts: make(map[string]record, len(f.state.hosts)), settings: f.state.settings}
	for id, r := range f.state.hosts {
		next.hosts[id] = r
	}
	if err := change(&next); err != nil {
		return err
	}
	data, err := f.encode(next)
	if err != nil {
		return failure()
	}
	fp, err := f.commit(ctx, data)
	if err != nil {
		return err
	}
	f.fingerprint = fp
	f.state = next
	return nil
}

func ordered(s state) []record {
	out := make([]record, 0, len(s.hosts))
	for _, r := range s.hosts {
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].host.ID < out[j].host.ID })
	return out
}

// Start from JSON tags, not YAML's lowercased Go field names. Tokens excluded
// from config's JSON representation are injected as values only, never keys.
func (f *File) encode(s state) ([]byte, error) {
	data, err := json.Marshal(f.initial)
	if err != nil {
		return nil, failure()
	}
	var document map[string]any
	if err := json.Unmarshal(data, &document); err != nil {
		return nil, failure()
	}
	v := reflect.ValueOf(f.initial)
	t := v.Type()
	for i := 0; i < v.NumField(); i++ {
		if v.Field(i).Type() != reflect.TypeOf(time.Duration(0)) {
			continue
		}
		key := strings.Split(t.Field(i).Tag.Get("json"), ",")[0]
		if key != "" && key != "-" {
			document[key] = time.Duration(v.Field(i).Int()).String()
		}
	}
	hosts := make([]map[string]any, 0, len(s.hosts))
	for _, r := range ordered(s) {
		h := r.host
		entry := map[string]any{"id": h.ID, "label": h.Label, "endpoint": h.Endpoint, "enabled": h.Enabled}
		if r.tokenFile != "" {
			entry["tokenFile"] = r.tokenFile
		} else if r.secret != "" {
			entry["token"] = r.secret
		}
		hosts = append(hosts, entry)
	}
	document["hosts"] = hosts
	document["settings"] = map[string]any{"theme": s.settings.Theme}
	return yaml.Marshal(document)
}
