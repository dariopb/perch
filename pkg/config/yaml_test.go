package config

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/dariopb/perch/pkg/model"
)

// Give sources real extensions: format selection must not depend on fixture's
// extensionless name. fixture also explicitly chmods, independent of umask.
func yamlTestSource(t *testing.T, data, extension string, mode os.FileMode) string {
	t.Helper()
	p := fixture(t, data, mode)
	name := p + extension
	if err := os.Rename(p, name); err != nil {
		t.Fatal(err)
	}
	return name
}

func yamlTestRejected(t *testing.T, path string, env func(string) (string, bool), overrides map[string]any) {
	t.Helper()
	o, err := Load(path, env, overrides)
	if err == nil {
		t.Fatal("accepted invalid configuration")
	}
	if !reflect.DeepEqual(o, Options{}) {
		t.Error("failed Load returned partial options or credentials")
	}
	if strings.Contains(err.Error(), "sentinel") || strings.Contains(err.Error(), path) {
		t.Error("configuration error exposes input or source path")
	}
}

func TestYAMLLoadExactJSONKeys(t *testing.T) {
	const data = `# YAML keys deliberately use the JSON spelling, not Go or flag names.
listen: '127.0.0.1:7010'
basePath: /client//ui/
allowInsecureUpstream: true
allowInsecureListen: false
allowUnauthenticated: false
dialTimeout: 2s
requestTimeout: 4s
shutdownTimeout: 6s
logLevel: warn
logFormat: text
traceExporter: none
traceSampleRatio: 0.25
otelEndpoint: https://collector.example.org/v1/traces
settings:
  theme: dark
hosts:
  - id: local
    endpoint: ws://127.0.0.1:9000/path?model=x%2Fy
    label: Local host
    enabled: false
`
	for _, extension := range []string{".yaml", ".yml"} {
		t.Run(extension, func(t *testing.T) {
			p := yamlTestSource(t, data, extension, 0600)
			o, err := Load(p, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			if o.Listen != "127.0.0.1:7010" || o.BasePath != "/client/ui" || !o.AllowInsecureUpstream || o.AllowInsecureListen || o.AllowUnauthenticated || o.DialTimeout != 2*time.Second || o.RequestTimeout != 4*time.Second || o.ShutdownTimeout != 6*time.Second || o.LogLevel != "warn" || o.LogFormat != "text" || o.TraceExporter != "none" || o.TraceSampleRatio != 0.25 || o.OTelEndpoint != "https://collector.example.org/v1/traces" {
				t.Error("YAML scalar values were not loaded or normalized correctly")
			}
			if o.Settings != (model.Settings{Theme: "dark"}) {
				t.Error("YAML settings were not loaded as model.Settings")
			}
			if len(o.Hosts) != 1 {
				t.Fatal("expected one host")
			}
			h := o.Hosts[0]
			if h.ID != "local" || h.Label != "Local host" || h.Endpoint != "ws://127.0.0.1:9000/path?model=x%2Fy" || h.Enabled == nil || *h.Enabled {
				t.Error("host fields or explicit enabled=false were lost")
			}
		})
	}
}

func TestYAMLLoadPrecedence(t *testing.T) {
	p := yamlTestSource(t, "listen: '127.0.0.1:7000'\ndialTimeout: 2s\nrequestTimeout: 4s\nallowInsecureUpstream: true\n", ".yaml", 0600)
	env := lookup(map[string]string{
		"AHP_CLIENT_LISTEN": "127.0.0.1:7001", "AHP_CLIENT_DIAL_TIMEOUT": "3s",
		"AHP_CLIENT_ALLOW_INSECURE_UPSTREAM": "false",
	})
	o, err := Load(p, env, nil)
	if err != nil {
		t.Fatal(err)
	}
	if o.Listen != "127.0.0.1:7001" || o.DialTimeout != 3*time.Second || o.RequestTimeout != 4*time.Second || o.AllowInsecureUpstream {
		t.Error("environment did not override YAML while preserving other fields")
	}
	o, err = Load(p, env, map[string]any{"listen": "[::1]:7002", "dial-timeout": 5 * time.Second, "allow-insecure-upstream": true})
	if err != nil {
		t.Fatal(err)
	}
	if o.Listen != "[::1]:7002" || o.DialTimeout != 5*time.Second || o.RequestTimeout != 4*time.Second || !o.AllowInsecureUpstream {
		t.Error("explicit overrides did not take precedence")
	}
}

func TestYAMLAndJSONEnabledPointer(t *testing.T) {
	for _, extension := range []string{".yaml", ".json"} {
		for _, value := range []string{"missing", "false", "true"} {
			t.Run(extension+"/"+value, func(t *testing.T) {
				host := map[string]any{"id": "local", "endpoint": "ws://127.0.0.1:9000"}
				if value != "missing" {
					host["enabled"] = value == "true"
				}
				var data string
				if extension == ".json" {
					b, err := json.Marshal(map[string]any{"hosts": []any{host}})
					if err != nil {
						t.Fatal(err)
					}
					data = string(b)
				} else {
					data = "hosts:\n  - id: local\n    endpoint: ws://127.0.0.1:9000\n"
					if value != "missing" {
						data += "    enabled: " + value + "\n"
					}
				}
				o, err := Load(yamlTestSource(t, data, extension, 0600), nil, nil)
				if err != nil {
					t.Fatal(err)
				}
				if len(o.Hosts) != 1 {
					t.Fatal("expected one host")
				}
				got := o.Hosts[0].Enabled
				if value == "missing" {
					if got != nil {
						t.Error("missing enabled must remain nil")
					}
				} else if got == nil || *got != (value == "true") {
					t.Error("explicit enabled value was not preserved")
				}
			})
		}
	}
}

func TestYAMLAndJSONSettingsTheme(t *testing.T) {
	if Defaults().Settings != (model.Settings{Theme: "system"}) {
		t.Error("default settings theme must be system")
	}
	for _, extension := range []string{".yaml", ".json"} {
		for _, theme := range []string{"missing", "empty-settings", "system", "light", "dark"} {
			t.Run(extension+"/"+theme, func(t *testing.T) {
				data, want := "{}", "system"
				if theme == "empty-settings" {
					data = `{"settings":{}}`
				} else if theme != "missing" {
					data = fmt.Sprintf(`{"settings":{"theme":%q}}`, theme)
					want = theme
				}
				// JSON flow mappings are also YAML; both extensions remain compatible.
				o, err := Load(yamlTestSource(t, data, extension, 0600), nil, nil)
				if err != nil {
					t.Fatal(err)
				}
				if o.Settings != (model.Settings{Theme: want}) {
					t.Errorf("theme = %q, want %q", o.Settings.Theme, want)
				}
			})
		}
		for _, invalid := range []string{`""`, `"auto"`, `"Dark"`, `"SYSTEM"`, `" dark "`, `false`, `42`, `null`, `[]`, `{}`} {
			t.Run(extension+"/invalid-theme/"+invalid, func(t *testing.T) {
				p := yamlTestSource(t, `{"settings":{"theme":`+invalid+`}}`, extension, 0600)
				yamlTestRejected(t, p, nil, nil)
			})
		}
	}
}

func TestYAMLStrictRejections(t *testing.T) {
	cases := map[string]string{
		"empty": "", "only-comment": "# sentinel\n", "root-scalar": "sentinel\n", "root-sequence": "[]\n",
		"duplicate-root":             "logLevel: info\nlogLevel: warn\n",
		"duplicate-flow":             "{logLevel: info, logLevel: warn}",
		"duplicate-host":             "hosts: [{id: local, endpoint: 'wss://example.org', label: sentinel, label: local}]",
		"duplicate-settings":         "settings: {theme: light, theme: dark}",
		"anchor-only":                "logLevel: &level info\n",
		"alias":                      "logLevel: &level info\nlogFormat: *level\n",
		"recursive-alias":            "hosts: &hosts [*hosts]\n",
		"merge":                      "hosts: [{<<: &base {id: local}, endpoint: 'wss://example.org'}]",
		"explicit-string":            "logLevel: !!str info\n",
		"explicit-bool":              "allowInsecureListen: !!bool false\n",
		"explicit-map":               "!!map {logLevel: info}",
		"explicit-sequence":          "hosts: !!seq []",
		"explicit-custom":            "logLevel: !sentinel info",
		"explicit-key":               "!!str logLevel: info",
		"explicit-nonspecific":       "logLevel: ! info",
		"nonspecific-bom":            "\ufefflogLevel: ! info",
		"nonspecific-double-bom":     "\ufeff\ufefflogLevel: ! info",
		"nonspecific-double-bom-key": "\ufeff\ufeff! logLevel: info",
		"nonspecific-double-bom-map": "\ufeff\ufeff! {logLevel: info}",
		"nonspecific-unicode-column": "{basePath: /привет, logLevel: ! info}",
		"nonspecific-cr":             "basePath: /\rlogLevel: ! info",
		"nonspecific-crlf":           "basePath: /\r\nlogLevel: ! info",
		"nonspecific-nel":            "basePath: /\u0085logLevel: ! info",
		"nonspecific-ls":             "basePath: /\u2028logLevel: ! info",
		"nonspecific-ps":             "basePath: /\u2029logLevel: ! info",
		"nonspecific-key":            "! logLevel: info",
		"nonspecific-container":      "settings: ! {theme: system}",
		"root-null":                  "null", "root-tilde": "~",
		"null-string": "logLevel: null", "null-bool": "allowInsecureListen: ~",
		"implicit-null": "logLevel:\n", "null-hosts": "hosts: null",
		"null-host": "hosts: [null]", "null-host-id": "hosts: [{id: null, endpoint: 'wss://example.org'}]",
		"null-host-label": "hosts: [{id: local, endpoint: 'wss://example.org', label: ~}]",
		"null-token":      "hosts: [{id: local, endpoint: 'wss://example.org', token: null}]",
		"null-token-file": "hosts: [{id: local, endpoint: 'wss://example.org', tokenFile: null}]",
		"null-enabled":    "hosts: [{id: local, endpoint: 'wss://example.org', enabled: null}]",
		"null-settings":   "settings: null", "null-theme": "settings: {theme: null}",
		"second-document": "{}\n---\n{}\n", "empty-second-document": "{}\n---\n",
		"null-second-document": "{}\n---\nnull\n", "after-end-marker": "{}\n...\n{}\n",
		"unknown-root": "unknown-sentinel: sentinel", "go-field-name": "Listen: '127.0.0.1:8080'",
		"flag-name": "base-path: /", "lowercase-name": "basepath: /",
		"unknown-host":     "hosts: [{id: local, endpoint: 'wss://example.org', unknown-sentinel: sentinel}]",
		"host-go-name":     "hosts: [{ID: local, endpoint: 'wss://example.org'}]",
		"host-flag-name":   "hosts: [{id: local, endpoint: 'wss://example.org', token-file: sentinel}]",
		"unknown-settings": "settings: {theme: system, unknown-sentinel: sentinel}",
		"settings-case":    "settings: {Theme: dark}",
		"http-token":       "httpToken: sentinel", "config-path": "configPath: sentinel",
		"string-as-number": "logLevel: 123", "string-as-bool": "logLevel: true",
		"bool-as-string": "allowInsecureListen: 'false'", "bool-as-number": "allowInsecureListen: 0",
		"ratio-as-string": "traceSampleRatio: '0.5'", "ratio-as-bool": "traceSampleRatio: false",
		"duration-as-number": "dialTimeout: 10", "duration-as-bool": "dialTimeout: true",
		"hosts-as-map": "hosts: {}", "hosts-as-string": "hosts: '[]'",
		"host-as-string":          "hosts: [sentinel]",
		"host-id-as-number":       "hosts: [{id: 123, endpoint: 'wss://example.org'}]",
		"host-endpoint-as-bool":   "hosts: [{id: local, endpoint: false}]",
		"host-label-as-number":    "hosts: [{id: local, endpoint: 'wss://example.org', label: 123}]",
		"host-token-as-number":    "hosts: [{id: local, endpoint: 'wss://example.org', token: 123}]",
		"host-token-file-as-bool": "hosts: [{id: local, endpoint: 'wss://example.org', tokenFile: false}]",
		"enabled-as-string":       "hosts: [{id: local, endpoint: 'wss://example.org', enabled: 'false'}]",
		"enabled-as-number":       "hosts: [{id: local, endpoint: 'wss://example.org', enabled: 0}]",
		"settings-as-sequence":    "settings: []", "settings-as-string": "settings: sentinel",
		"non-string-key":    "? [sentinel]\n: info\n",
		"duplicate-host-id": "hosts: [{id: local, endpoint: 'wss://example.org'}, {id: local, endpoint: 'wss://example.net'}]",
		"excessive-depth":   "hosts: " + strings.Repeat("[", 65) + "{}" + strings.Repeat("]", 65),
	}
	for name, data := range cases {
		t.Run(name, func(t *testing.T) {
			p := yamlTestSource(t, data, ".yaml", 0600)
			yamlTestRejected(t, p, nil, nil)
		})
	}
}

func TestYAMLSizeLimit(t *testing.T) {
	// Pad an otherwise valid document with a comment, not an oversized scalar.
	const prefix = "logLevel: info\n#"
	for _, size := range []int{1 << 20, (1 << 20) + 1} {
		t.Run(fmt.Sprint(size), func(t *testing.T) {
			data := prefix + strings.Repeat("x", size-len(prefix)-1) + "\n"
			p := yamlTestSource(t, data, ".yaml", 0600)
			if size > 1<<20 {
				yamlTestRejected(t, p, nil, nil)
			} else if _, err := Load(p, nil, nil); err != nil {
				t.Fatalf("rejected valid YAML at the 1 MiB boundary: %v", err)
			}
		})
	}
}

const yamlInlineTokenSource = "hosts:\n  - id: local\n    endpoint: wss://example.org\n    label: Local\n    enabled: false\n    token: inline-secret-sentinel\n"

func TestYAMLInlineTokenFileSecurity(t *testing.T) {
	t.Run("private-owned-regular", func(t *testing.T) {
		p := yamlTestSource(t, yamlInlineTokenSource, ".yaml", 0600)
		o, err := Load(p, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		if len(o.Hosts) != 1 || o.Hosts[0].Token != "inline-secret-sentinel" {
			t.Error("private YAML inline token was not loaded")
		}
	})
	for _, mode := range []os.FileMode{0000, 0200, 0644, 0640, 0604, 0666, 0700} {
		t.Run(fmt.Sprintf("mode-%04o", mode), func(t *testing.T) {
			p := yamlTestSource(t, yamlInlineTokenSource, ".yaml", mode)
			yamlTestRejected(t, p, nil, nil)
			// Replacing hosts must not bypass source security checks.
			yamlTestRejected(t, p, nil, map[string]any{"host": []string{}})
		})
	}
	t.Run("symlink", func(t *testing.T) {
		p := yamlTestSource(t, yamlInlineTokenSource, ".yaml", 0600)
		link := filepath.Join(t.TempDir(), "link-sentinel.yaml")
		if err := os.Symlink(p, link); err != nil {
			t.Skipf("symlink unavailable: %v", err)
		}
		yamlTestRejected(t, link, nil, nil)
	})
	t.Run("non-regular-directory", func(t *testing.T) {
		p := filepath.Join(t.TempDir(), "directory-sentinel.yaml")
		if err := os.Mkdir(p, 0700); err != nil {
			t.Fatal(err)
		}
		yamlTestRejected(t, p, nil, nil)
	})
	t.Run("foreign-owner", func(t *testing.T) {
		if runtime.GOOS != "linux" {
			t.Skip("ownership policy is enforced on Linux")
		}
		p := yamlTestSource(t, yamlInlineTokenSource, ".yaml", 0600)
		uid := 1
		if os.Geteuid() == uid {
			uid = 2
		}
		if err := os.Chown(p, uid, -1); err != nil {
			t.Skipf("changing ownership requires privilege: %v", err)
		}
		yamlTestRejected(t, p, nil, nil)
	})
}

func TestYAMLTokenAndHostOverrides(t *testing.T) {
	p := yamlTestSource(t, yamlInlineTokenSource, ".yaml", 0600)
	tokenFile := fixture(t, "file-secret-sentinel\n", 0600)
	for _, source := range []string{"yaml", "environment", "override"} {
		t.Run("token-file/"+source, func(t *testing.T) {
			path := p
			var env func(string) (string, bool)
			var overrides map[string]any
			switch source {
			case "yaml":
				path = yamlTestSource(t, yamlInlineTokenSource+fmt.Sprintf("    tokenFile: %q\n", tokenFile), ".yaml", 0600)
			case "environment":
				b, err := json.Marshal([]string{"local=" + tokenFile})
				if err != nil {
					t.Fatal(err)
				}
				env = lookup(map[string]string{"AHP_CLIENT_HOST_TOKEN_FILE": string(b)})
			case "override":
				overrides = map[string]any{"host-token-file": []string{"local=" + tokenFile}}
			}
			o, err := Load(path, env, overrides)
			if err != nil {
				t.Fatal(err)
			}
			if len(o.Hosts) != 1 || o.Hosts[0].Token != "file-secret-sentinel" || o.Hosts[0].TokenFile != tokenFile {
				t.Error("tokenFile must replace the YAML inline token")
			}
		})
	}
	for _, source := range []string{"environment", "override", "empty-override"} {
		t.Run("replace-hosts/"+source, func(t *testing.T) {
			var env func(string) (string, bool)
			var overrides map[string]any
			switch source {
			case "environment":
				env = lookup(map[string]string{"AHP_CLIENT_HOST": `["local=wss://replacement.example.org"]`})
			case "override":
				overrides = map[string]any{"host": []string{"local=wss://replacement.example.org"}}
			case "empty-override":
				overrides = map[string]any{"host": []string{}}
			}
			o, err := Load(p, env, overrides)
			if err != nil {
				t.Fatal(err)
			}
			if source == "empty-override" {
				if len(o.Hosts) != 0 {
					t.Error("empty override did not clear hosts")
				}
				return
			}
			if len(o.Hosts) != 1 {
				t.Fatal("expected replacement host")
			}
			h := o.Hosts[0]
			// Reuse the same ID to catch accidental merging of secret fields.
			if h.ID != "local" || h.Endpoint != "wss://replacement.example.org" || h.Token != "" || h.TokenFile != "" || h.Label != "" || h.Enabled != nil {
				t.Error("host replacement retained lower-precedence fields or credentials")
			}
		})
	}
	t.Run("missing-token-file-does-not-fall-back", func(t *testing.T) {
		yamlTestRejected(t, p, nil, map[string]any{"host-token-file": []string{"local=" + filepath.Join(t.TempDir(), "missing-sentinel")}})
	})
}

func TestJSONStillRejectsInlineHostToken(t *testing.T) {
	p := yamlTestSource(t, `{"hosts":[{"id":"local","endpoint":"wss://example.org","token":"inline-secret-sentinel"}]}`, ".json", 0600)
	yamlTestRejected(t, p, nil, nil)
	yamlTestRejected(t, p, nil, map[string]any{"host": []string{}})
}

func TestYAMLLoadedOptionsJSONNeverIncludesSecretsOrConfigPath(t *testing.T) {
	httpTokenFile := fixture(t, "http-secret-sentinel\n", 0600)
	p := yamlTestSource(t, yamlInlineTokenSource+fmt.Sprintf("authTokenFile: %q\n", httpTokenFile), ".yaml", 0600)
	o, err := Load(p, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if o.HTTPToken != "http-secret-sentinel" || len(o.Hosts) != 1 || o.Hosts[0].Token != "inline-secret-sentinel" {
		t.Fatal("expected credentials loaded before testing serialization")
	}
	// Populate explicitly so an omitted/empty runtime path cannot hide a bad tag.
	o.ConfigPath = p
	// Test values and pointers so a custom marshaler cannot accidentally protect
	// only one representation. Inspect keys, not just secret substrings.
	for _, value := range []any{o, &o} {
		b, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		for _, secret := range []string{"inline-secret-sentinel", "http-secret-sentinel", p} {
			if strings.Contains(string(b), secret) {
				t.Error("JSON serialization exposed a secret or configuration path")
			}
		}
		var raw map[string]json.RawMessage
		if err := json.Unmarshal(b, &raw); err != nil {
			t.Fatal(err)
		}
		for key := range raw {
			if strings.EqualFold(key, "ConfigPath") || strings.EqualFold(key, "HTTPToken") {
				t.Error("JSON contains a private options field")
			}
		}
		var hosts []map[string]json.RawMessage
		if err := json.Unmarshal(raw["hosts"], &hosts); err != nil || len(hosts) != 1 {
			t.Fatal("serialized hosts missing or invalid")
		}
		for key := range hosts[0] {
			if strings.EqualFold(key, "token") {
				t.Error("JSON contains the host token field")
			}
		}
	}
}
