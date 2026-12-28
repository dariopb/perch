// Package config loads reusable server options without CLI or process-global setup.
package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strconv"
	"strings"
	"time"

	"github.com/dariopb/perch/pkg/model"
)

// Host describes an upstream connection. Token is accepted only from private YAML
// or TokenFile, and is never included in JSON.
type Host struct {
	ID        string `json:"id"`
	Endpoint  string `json:"endpoint"`
	TokenFile string `json:"tokenFile,omitempty"`
	Label     string `json:"label,omitempty"`
	Token     string `json:"-"`
	Enabled   *bool  `json:"enabled,omitempty"`
}

// Options contains validated server configuration. Durations in configuration
// files are strings such as "10s". HTTPToken and Host.Token must not be logged.
type Options struct {
	ConfigPath            string         `json:"-"`
	Settings              model.Settings `json:"settings"`
	Listen                string         `json:"listen"`
	BasePath              string         `json:"basePath"`
	StateDir              string         `json:"stateDir,omitempty"`
	AuthTokenFile         string         `json:"authTokenFile,omitempty"`
	AuthToken             string         `json:"-" yaml:"-"`
	TLSCert               string         `json:"tlsCert,omitempty"`
	TLSKey                string         `json:"tlsKey,omitempty"`
	AllowInsecureUpstream bool           `json:"allowInsecureUpstream"`
	AllowInsecureListen   bool           `json:"allowInsecureListen"`
	AllowUnauthenticated  bool           `json:"allowUnauthenticated"`
	DialTimeout           time.Duration  `json:"dialTimeout"`
	RequestTimeout        time.Duration  `json:"requestTimeout"`
	ShutdownTimeout       time.Duration  `json:"shutdownTimeout"`
	LogLevel              string         `json:"logLevel"`
	LogFormat             string         `json:"logFormat"`
	TraceExporter         string         `json:"traceExporter"`
	TraceSampleRatio      float64        `json:"traceSampleRatio"`
	OTelEndpoint          string         `json:"otelEndpoint,omitempty"`
	Hosts                 []Host         `json:"hosts"`
	HTTPToken             string         `json:"-"`
}

// Defaults returns memory-only, loopback-only options with telemetry disabled.
func Defaults() Options {
	return Options{
		Listen: "127.0.0.1:8080", BasePath: "/", DialTimeout: 10 * time.Second,
		RequestTimeout: 30 * time.Second, ShutdownTimeout: 10 * time.Second,
		LogLevel: "info", LogFormat: "json", TraceExporter: "none", TraceSampleRatio: 1,
		Settings: model.Settings{Theme: "system"},
	}
}

// Load applies defaults < YAML/legacy JSON file < environment < explicit overrides, then
// validates and reads token files. An empty path skips the file; nil env skips
// environment lookup. Overrides contain only explicitly supplied flag values,
// keyed by flag kebab-case name (without --). See doc.go for list semantics.
// On any error the returned Options is zero, including all loaded secrets.
func Load(path string, env func(string) (string, bool), overrides map[string]any) (Options, error) {
	o := Defaults()
	fields := optionFields(&o)
	tokenFiles := map[string]string{}
	if path != "" {
		data, tokens, err := readConfiguration(path)
		if err != nil {
			return Options{}, err
		}
		var raw map[string]json.RawMessage
		if err := decodeStrict(data, &raw); err != nil || raw == nil {
			return Options{}, errors.New("config: invalid configuration document")
		}
		// Match JSON field names exactly; do not accept encoding/json's case folding.
		jsonNames := map[string]string{}
		t := reflect.TypeOf(o)
		for i := 0; i < t.NumField(); i++ {
			name := strings.Split(t.Field(i).Tag.Get("json"), ",")[0]
			if name != "-" && name != "hosts" && name != "settings" {
				jsonNames[name] = kebab(t.Field(i).Name)
			}
		}
		for name, value := range raw {
			if name == "settings" {
				if err := decodeSettings(value, &o.Settings); err != nil {
					return Options{}, err
				}
				continue
			}
			if name == "hosts" {
				if err := decodeHosts(value, &o.Hosts); err != nil {
					return Options{}, err
				}
				continue
			}
			key, ok := jsonNames[name]
			if !ok {
				return Options{}, errors.New("config: unknown configuration field")
			}
			var v any
			if err := decodeStrict(value, &v); err != nil || v == nil {
				return Options{}, bad(key)
			}
			// JSON has strict scalar types; string coercion is reserved for
			// environment variables, not configuration files.
			switch fields[key].(type) {
			case *bool:
				if _, ok := v.(bool); !ok {
					return Options{}, bad(key)
				}
			case *float64:
				if _, ok := v.(float64); !ok {
					return Options{}, bad(key)
				}
			}
			if err := set(fields[key], v, key); err != nil {
				return Options{}, err
			}
		}
		// YAML tokens travel separately through the same strict JSON pipeline.
		for i := range o.Hosts {
			o.Hosts[i].Token = tokens[o.Hosts[i].ID]
		}
	}
	if env != nil {
		var direct, file bool
		for key, field := range fields {
			if v, ok := env("AHP_CLIENT_" + strings.ToUpper(strings.ReplaceAll(key, "-", "_"))); ok {
				switch key {
				case "auth-token":
					if v == "" {
						return Options{}, bad(key)
					}
					direct = true
				case "auth-token-file":
					file = true
				}
				if err := set(field, v, key); err != nil {
					return Options{}, err
				}
			}
		}
		selectAuthSource(&o, direct, file)
		for _, key := range []string{"host", "host-token-file"} {
			if v, ok := env("AHP_CLIENT_" + strings.ToUpper(strings.ReplaceAll(key, "-", "_"))); ok {
				if err := setList(&o, tokenFiles, key, v); err != nil {
					return Options{}, err
				}
			}
		}
	}
	for key, v := range overrides {
		if key == "host" || key == "host-token-file" {
			if err := setList(&o, tokenFiles, key, v); err != nil {
				return Options{}, err
			}
			continue
		}
		field, ok := fields[key]
		if !ok {
			return Options{}, errors.New("config: unknown override")
		}
		if err := set(field, v, key); err != nil {
			return Options{}, err
		}
		if key == "auth-token" && o.AuthToken == "" {
			return Options{}, bad(key)
		}
	}
	_, direct := overrides["auth-token"]
	_, file := overrides["auth-token-file"]
	selectAuthSource(&o, direct, file)
	if env != nil {
		// Check after overrides so an explicit exporter flag also enables fallback.
		_, explicitEnv := env("AHP_CLIENT_OTEL_ENDPOINT")
		_, explicitFlag := overrides["otel-endpoint"]
		if o.TraceExporter == "otlp" && o.OTelEndpoint == "" && !explicitEnv && !explicitFlag {
			if v, ok := env("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT"); ok {
				o.OTelEndpoint = v
			} else if v, ok := env("OTEL_EXPORTER_OTLP_ENDPOINT"); ok && v != "" {
				// Standard generic OTLP endpoints are base URLs. The signal-
				// specific endpoint above, and explicit config, are full URLs.
				u, err := safeURL(v)
				if err != nil {
					return Options{}, bad("otel-endpoint")
				}
				u.Path = strings.TrimRight(u.Path, "/") + "/v1/traces"
				u.RawPath = ""
				o.OTelEndpoint = u.String()
			}
		}
	}
	for id, file := range tokenFiles {
		found := false
		for i := range o.Hosts {
			if o.Hosts[i].ID == id {
				o.Hosts[i].TokenFile = file
				found = true
			}
		}
		if !found {
			return Options{}, errors.New("config: host-token-file references an unknown host")
		}
	}
	if err := Validate(&o); err != nil {
		return Options{}, err
	}
	return o, nil
}

func optionFields(o *Options) map[string]any {
	return map[string]any{
		"listen": &o.Listen, "base-path": &o.BasePath, "state-dir": &o.StateDir,
		"auth-token": &o.AuthToken, "auth-token-file": &o.AuthTokenFile, "tls-cert": &o.TLSCert, "tls-key": &o.TLSKey,
		"allow-insecure-upstream": &o.AllowInsecureUpstream, "allow-insecure-listen": &o.AllowInsecureListen,
		"allow-unauthenticated": &o.AllowUnauthenticated,
		"dial-timeout":          &o.DialTimeout, "request-timeout": &o.RequestTimeout, "shutdown-timeout": &o.ShutdownTimeout,
		"log-level": &o.LogLevel, "log-format": &o.LogFormat, "trace-exporter": &o.TraceExporter,
		"trace-sample-ratio": &o.TraceSampleRatio, "otel-endpoint": &o.OTelEndpoint,
	}
}

func selectAuthSource(o *Options, direct, file bool) {
	if direct && !file {
		o.AuthTokenFile = ""
	} else if file && !direct {
		o.AuthToken = ""
	}
}

func kebab(name string) string {
	// OTel is the one acronym not naturally handled by this conversion.
	if name == "OTelEndpoint" {
		return "otel-endpoint"
	}
	if name == "TLSCert" {
		return "tls-cert"
	}
	if name == "TLSKey" {
		return "tls-key"
	}
	var b strings.Builder
	for i, c := range name {
		if c >= 'A' && c <= 'Z' {
			if i > 0 {
				b.WriteByte('-')
			}
			c += 'a' - 'A'
		}
		b.WriteRune(c)
	}
	return b.String()
}

func bad(key string) error { return fmt.Errorf("config: invalid %s", key) }

func set(dst, v any, key string) error {
	switch p := dst.(type) {
	case *string:
		s, ok := v.(string)
		if !ok {
			return bad(key)
		}
		if key == "otel-endpoint" && s != "" {
			if _, err := safeURL(s); err != nil {
				return bad(key)
			}
		}
		*p = s
	case *bool:
		switch x := v.(type) {
		case bool:
			*p = x
		case string:
			b, err := strconv.ParseBool(x)
			if err != nil {
				return bad(key)
			}
			*p = b
		default:
			return bad(key)
		}
	case *time.Duration:
		switch x := v.(type) {
		case time.Duration:
			*p = x
		case string:
			d, err := time.ParseDuration(x)
			if err != nil {
				return bad(key)
			}
			*p = d
		default:
			return bad(key)
		}
	case *float64:
		switch x := v.(type) {
		case float64:
			*p = x
		case float32:
			*p = float64(x)
		case int:
			*p = float64(x)
		case string:
			n, err := strconv.ParseFloat(x, 64)
			if err != nil {
				return bad(key)
			}
			*p = n
		default:
			return bad(key)
		}
	default:
		return bad(key)
	}
	return nil
}

func decodeStrict(data []byte, dst any) error {
	// Duplicate keys could otherwise hide credentials in a discarded value.
	check := json.NewDecoder(bytes.NewReader(data))
	if err := checkJSONValue(check, 0); err != nil {
		return err
	}
	if _, err := check.Token(); err != io.EOF {
		return errors.New("trailing JSON")
	}
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if err := d.Decode(dst); err != nil {
		return err
	}
	if err := d.Decode(new(any)); err != io.EOF {
		return errors.New("trailing JSON")
	}
	return nil
}

func checkJSONValue(d *json.Decoder, depth int) error {
	if depth > 64 {
		return errors.New("JSON nesting limit exceeded")
	}
	token, err := d.Token()
	if err != nil {
		return err
	}
	delim, container := token.(json.Delim)
	if !container {
		return nil
	}
	if delim != '{' && delim != '[' {
		return errors.New("invalid JSON delimiter")
	}
	seen := map[string]bool{}
	for d.More() {
		if delim == '{' {
			t, err := d.Token()
			if err != nil {
				return err
			}
			key, ok := t.(string)
			if !ok || seen[key] {
				return errors.New("duplicate JSON field")
			}
			seen[key] = true
		}
		if err := checkJSONValue(d, depth+1); err != nil {
			return err
		}
	}
	_, err = d.Token()
	return err
}

func decodeHosts(data []byte, dst *[]Host) error {
	var rows []map[string]json.RawMessage
	if err := decodeStrict(data, &rows); err != nil || rows == nil {
		return bad("hosts")
	}
	hosts := make([]Host, 0, len(rows))
	seen := map[string]bool{}
	for _, row := range rows {
		if row == nil {
			return bad("hosts")
		}
		h := Host{}
		for name, raw := range row {
			var p *string
			switch name {
			case "id":
				p = &h.ID
			case "endpoint":
				p = &h.Endpoint
			case "tokenFile":
				p = &h.TokenFile
			case "label":
				p = &h.Label
			case "enabled":
				var value any
				if err := decodeStrict(raw, &value); err != nil {
					return bad("hosts")
				}
				b, ok := value.(bool)
				if !ok {
					return bad("hosts")
				}
				h.Enabled = &b
				continue
			default:
				return errors.New("config: unknown host configuration field")
			}
			var v any
			if err := decodeStrict(raw, &v); err != nil {
				return bad("hosts")
			}
			s, ok := v.(string)
			if !ok {
				return bad("hosts")
			}
			*p = s
		}
		if !model.ValidHostID(h.ID) {
			return errors.New("config: invalid host ID")
		}
		if seen[h.ID] {
			return errors.New("config: duplicate host ID")
		}
		seen[h.ID] = true
		if _, err := safeURL(h.Endpoint); err != nil {
			return errors.New("config: invalid host endpoint")
		}
		hosts = append(hosts, h)
	}
	*dst = hosts
	return nil
}

func setList(o *Options, tokens map[string]string, key string, v any) error {
	var entries []string
	switch x := v.(type) {
	case []string:
		entries = x
	case string:
		if err := decodeStrict([]byte(x), &entries); err != nil || entries == nil {
			return bad(key)
		}
	default:
		return bad(key)
	}
	seen := map[string]bool{}
	hosts := make([]Host, 0, len(entries))
	for _, entry := range entries {
		id, value, ok := strings.Cut(entry, "=")
		if !ok || !model.ValidHostID(id) || value == "" {
			return bad(key)
		}
		if key == "host" {
			if _, err := safeURL(value); err != nil {
				return errors.New("config: invalid host endpoint")
			}
		}
		if seen[id] {
			return errors.New("config: duplicate host ID")
		}
		seen[id] = true
		if key == "host" {
			hosts = append(hosts, Host{ID: id, Endpoint: value})
		} else {
			tokens[id] = value
		}
	}
	if key == "host" {
		o.Hosts = hosts
	}
	return nil
}
