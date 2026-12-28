package config

import (
	"encoding/json"
	"math"
	"reflect"
	"strings"
	"testing"
	"time"
)

func lookup(values map[string]string) func(string) (string, bool) {
	return func(key string) (string, bool) { v, ok := values[key]; return v, ok }
}

func TestTokenFilesValidatedByLoad(t *testing.T) {
	bad := fixture(t, "secret-sentinel", 0644)
	for _, flags := range []map[string]any{
		{"auth-token-file": bad},
		{"host": []string{"a=wss://example.org"}, "host-token-file": []string{"a=" + bad}},
	} {
		o, err := Load("", nil, flags)
		if err == nil || o.HTTPToken != "" || len(o.Hosts) != 0 {
			t.Fatal("invalid token file accepted or partial credentials returned")
		}
		if strings.Contains(err.Error(), bad) {
			t.Fatal("path exposed")
		}
	}
}

func TestDefaultsAndPrecedence(t *testing.T) {
	o, err := Load("", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(o, Defaults()) {
		t.Fatalf("unexpected defaults: %+v", o)
	}
	file := fixture(t, `{"listen":"127.0.0.1:7000","basePath":"/client//ui/","dialTimeout":"2s","requestTimeout":"4s","logLevel":"warn","traceSampleRatio":0.2,"allowInsecureUpstream":true}`, 0600)
	env := lookup(map[string]string{"AHP_CLIENT_LISTEN": "127.0.0.1:7001", "AHP_CLIENT_DIAL_TIMEOUT": "3s", "AHP_CLIENT_TRACE_SAMPLE_RATIO": "0.4", "AHP_CLIENT_ALLOW_INSECURE_UPSTREAM": "false"})
	o, err = Load(file, env, map[string]any{"listen": "[::1]:7002", "dial-timeout": 5 * time.Second, "trace-sample-ratio": 0.6, "allow-insecure-upstream": false})
	if err != nil {
		t.Fatal(err)
	}
	if o.Listen != "[::1]:7002" || o.DialTimeout != 5*time.Second || o.RequestTimeout != 4*time.Second || o.ShutdownTimeout != 10*time.Second || o.LogLevel != "warn" || o.TraceSampleRatio != 0.6 || o.AllowInsecureUpstream || o.BasePath != "/client/ui" {
		t.Fatalf("precedence failed: %+v", o)
	}
	o, err = Load(file, env, nil)
	if err != nil || o.Listen != "127.0.0.1:7001" || o.DialTimeout != 3*time.Second || o.AllowInsecureUpstream || o.TraceSampleRatio != 0.4 {
		t.Fatalf("env precedence: %+v, %v", o, err)
	}
}

func TestStrictJSON(t *testing.T) {
	for _, data := range []string{
		`{"unknown-sentinel":"secret-sentinel"}`, `{} {}`, `{} true`, `{} garbage`, `null`, `[]`,
		`{"Listen":"127.0.0.1:8080"}`, `{"listen":null}`, `{"dialTimeout":100}`, `{"hosts":null}`,
		`{"allowInsecureListen":"true"}`, `{"traceSampleRatio":"0.5"}`,
		`{"hosts":[null]}`, `{"hosts":[{"id":"a","endpoint":"wss://example.org","token":"secret-sentinel"}]}`,
		`{"hosts":[{"id":"a","endpoint":"wss://example.org","unexpected":true}]}`,
		`{"httpToken":"secret-sentinel"}`, `{"hosts":[{"id":"a","endpoint":null}]}`,
		`{"listen":"0.0.0.0:8080","listen":"127.0.0.1:8080"}`,
		`{"hosts":[{"id":"a","endpoint":"wss://example.org?token=secret-sentinel","endpoint":"wss://example.org"}]}`,
	} {
		t.Run(data, func(t *testing.T) {
			p := fixture(t, data, 0600)
			o, err := Load(p, nil, nil)
			if err == nil {
				t.Fatal("accepted invalid JSON")
			}
			if o.HTTPToken != "" || len(o.Hosts) != 0 || strings.Contains(err.Error(), "sentinel") || strings.Contains(err.Error(), p) {
				t.Fatal("error or result exposes input")
			}
		})
	}
	p := fixture(t, "{}\n \t", 0600)
	if _, err := Load(p, nil, nil); err != nil {
		t.Fatal(err)
	}
	p = fixture(t, strings.Repeat(" ", (1<<20)+1), 0600)
	if _, err := Load(p, nil, nil); err == nil {
		t.Fatal("accepted oversized config")
	}
	if _, err := Load("/missing/private-sentinel-file", nil, nil); err == nil || strings.Contains(err.Error(), "sentinel") {
		t.Fatal("missing file error not sanitized")
	}
}

func TestHostsAndTokenPrecedence(t *testing.T) {
	first := fixture(t, "first-token\n", 0600)
	second := fixture(t, "second-token\r\n", 0400)
	third := fixture(t, "third-token", 0600)
	data, _ := json.Marshal(map[string]any{"hosts": []Host{{ID: "a", Endpoint: "wss://example.org/path?model=x%2Fy", TokenFile: first, Label: "Example"}}, "authTokenFile": first})
	p := fixture(t, string(data), 0600)
	o, err := Load(p, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if o.HTTPToken != "first-token" || o.Hosts[0].Token != "first-token" || o.Hosts[0].Label != "Example" || o.Hosts[0].Endpoint != "wss://example.org/path?model=x%2Fy" {
		t.Fatal("config hosts/token files not loaded")
	}
	array, _ := json.Marshal([]string{"a=" + second})
	env := lookup(map[string]string{"AHP_CLIENT_HOST_TOKEN_FILE": string(array)})
	o, err = Load(p, env, map[string]any{"host-token-file": []string{"a=" + third}, "auth-token-file": second})
	if err != nil || o.Hosts[0].Token != "third-token" || o.HTTPToken != "second-token" {
		t.Fatalf("token precedence: %v", err)
	}
	o, err = Load(p, env, nil)
	if err != nil || o.Hosts[0].Token != "second-token" {
		t.Fatalf("env token: %v", err)
	}
	o, err = Load(p, lookup(map[string]string{"AHP_CLIENT_HOST": `["b=ws://localhost:9000"]`}), map[string]any{"host": []string{"c=wss://example.net"}, "host-token-file": []string{"c=" + third}})
	if err != nil || len(o.Hosts) != 1 || o.Hosts[0].ID != "c" || o.Hosts[0].Token != "third-token" {
		t.Fatalf("host replacement: %v", err)
	}
	serialized, err := json.Marshal(o)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(serialized), "third-token") || strings.Contains(string(serialized), "first-token") {
		t.Fatal("serialized secret")
	}
	o, err = Load(p, lookup(map[string]string{"AHP_CLIENT_HOST": `[]`}), nil)
	if err != nil || len(o.Hosts) != 0 {
		t.Fatalf("clear hosts: %v", err)
	}
}

func TestHostDuplicatesAndReferences(t *testing.T) {
	for _, flags := range []map[string]any{
		{"host": []string{"a=wss://example.org", "a=wss://example.net"}},
		{"host": []string{"a=wss://example.org", "a=wss://example.org"}},
		{"host": []string{"bad.id=wss://example.org"}}, {"host": []string{"=wss://example.org"}},
		{"host": []string{"a="}}, {"host": []string{"a"}}, {"host": "not JSON"},
		{"host-token-file": []string{"missing=/secret-sentinel"}},
		{"host": []string{"a=wss://example.org"}, "host-token-file": []string{"a=/one", "a=/two"}},
	} {
		if _, err := Load("", nil, flags); err == nil {
			t.Fatalf("accepted %#v", flags)
		}
	}
	p := fixture(t, `{"hosts":[{"id":"a","endpoint":"wss://example.org"},{"id":"a","endpoint":"wss://example.net"}]}`, 0600)
	if _, err := Load(p, nil, map[string]any{"host": []string{}}); err == nil {
		t.Fatal("accepted duplicates in overridden source")
	}
	if _, err := Load("", lookup(map[string]string{"AHP_CLIENT_HOST": `["a=wss://example.org","a=wss://example.net"]`}), nil); err == nil {
		t.Fatal("accepted env duplicates")
	}
}

func TestURLValidation(t *testing.T) {
	valid := []string{"ws://127.0.0.1:9000", "ws://[::1]:9000/path", "ws://localhost/", "wss://example.org/path?model=x%2Fy&option=1", "wss://10.0.0.1:443/path", "wss://[2001:db8::1]/"}
	for _, endpoint := range valid {
		o, err := Load("", nil, map[string]any{"host": []string{"a=" + endpoint}})
		if err != nil {
			t.Errorf("rejected %s: %v", endpoint, err)
		} else if o.Hosts[0].Endpoint != endpoint {
			t.Error("changed non-secret URL")
		}
	}
	invalid := []string{
		"http://example.org", "ws:///path", "ws:opaque", "ws://", "wss://user:secret-sentinel@example.org",
		"wss://example.org?token=secret-sentinel", "wss://example.org?TKN=secret-sentinel", "wss://example.org?access%5Ftoken=secret-sentinel",
		"wss://example.org?api-key=secret-sentinel", "wss://example.org?authorization=secret-sentinel", "wss://example.org#secret-sentinel",
		"wss://example.org?token", "wss://example.org?x=%zz", "wss://example.org:99999", "wss://example.org:",
		"wss://example.org:0", "wss://example.org:abc", "ws://::1:9000/", "wss://[not-an-ip]/", "wss://example.org/ bad", "wss://example.org\n",
		"ws://10.0.0.1:9000", "ws://192.168.1.1:9000", "ws://example.org:9000",
	}
	for _, endpoint := range invalid {
		_, err := Load("", nil, map[string]any{"host": []string{"a=" + endpoint}})
		if err == nil {
			t.Errorf("accepted %q", endpoint)
		} else if strings.Contains(err.Error(), "secret-sentinel") || strings.Contains(err.Error(), endpoint) {
			t.Error("URL error leaked input")
		}
	}
	if _, err := Load("", nil, map[string]any{"host": []string{"a=ws://10.0.0.1:9000"}, "allow-insecure-upstream": true}); err != nil {
		t.Fatal(err)
	}
	// Credentials must be rejected on ingestion even if the host list is overridden.
	p := fixture(t, `{"hosts":[{"id":"a","endpoint":"wss://example.org?tkn=secret-sentinel"}]}`, 0600)
	if _, err := Load(p, nil, map[string]any{"host": []string{}}); err == nil {
		t.Fatal("accepted credential-bearing overridden config")
	}
	if _, err := Load("", lookup(map[string]string{"AHP_CLIENT_HOST": `["a=wss://user:secret-sentinel@example.org"]`}), map[string]any{"host": []string{}}); err == nil {
		t.Fatal("accepted credential-bearing overridden env")
	}
}

func TestListeners(t *testing.T) {
	token := fixture(t, "http-token", 0600)
	for _, address := range []string{"127.0.0.1:8080", "127.9.8.7:0", "[::1]:8080", "localhost:8080"} {
		if _, err := Load("", nil, map[string]any{"listen": address}); err != nil {
			t.Errorf("loopback %q: %v", address, err)
		}
	}
	for _, address := range []string{":8080", "0.0.0.0:8080", "[::]:8080", "10.0.0.1:8080"} {
		for _, overrides := range []map[string]any{
			{"listen": address}, {"listen": address, "allow-unauthenticated": true, "allow-insecure-listen": true},
			{"listen": address, "auth-token-file": token},
		} {
			if _, err := Load("", nil, overrides); err == nil {
				t.Errorf("accepted insecure public listen: %#v", overrides)
			}
		}
		if _, err := Load("", nil, map[string]any{"listen": address, "auth-token-file": token, "allow-insecure-listen": true}); err != nil {
			t.Errorf("explicit plaintext: %v", err)
		}
	}
	for _, address := range []string{"localhost", "127.0.0.1:http", "127.0.0.1:65536", "127.0.0.1:-1", "example.org:8080", "[::1%lo]:8080", "http://127.0.0.1:8080"} {
		if _, err := Load("", nil, map[string]any{"listen": address, "allow-unauthenticated": true}); err == nil {
			t.Errorf("accepted bad listener %q", address)
		}
	}
}

func TestBadScalarOptions(t *testing.T) {
	for _, flags := range []map[string]any{
		{"state-dir": "/secret-sentinel"}, {"tls-cert": "/secret-sentinel"}, {"tls-key": "/secret-sentinel"},
		{"tls-cert": "/secret-sentinel", "tls-key": "/secret-sentinel"},
		{"dial-timeout": "0s"}, {"request-timeout": -time.Second}, {"shutdown-timeout": "not-a-duration"},
		{"log-level": "trace"}, {"log-format": "yaml"}, {"trace-exporter": "automatic"},
		{"trace-sample-ratio": math.NaN()}, {"trace-sample-ratio": math.Inf(1)}, {"trace-sample-ratio": -0.1}, {"trace-sample-ratio": 1.1},
		{"otel-endpoint": "https://user:secret-sentinel@example.org"}, {"otel-endpoint": "ws://example.org"},
		{"base-path": "relative"}, {"base-path": "/../x"}, {"base-path": "/a/./b"}, {"base-path": "/a?secret-sentinel"}, {"base-path": "/a%2fb"},
		{"unknown-sentinel": "secret-sentinel"}, {"allow-insecure-upstream": "not-bool"}, {"listen": 1},
	} {
		o, err := Load("", nil, flags)
		if err == nil {
			t.Fatalf("accepted bad flags: %#v", flags)
		}
		if strings.Contains(err.Error(), "sentinel") || !reflect.DeepEqual(o, Options{}) {
			t.Fatal("unsanitized error or nonzero failed options")
		}
	}
}

func TestOTelFallback(t *testing.T) {
	generic := lookup(map[string]string{"OTEL_EXPORTER_OTLP_ENDPOINT": "https://collector.example.org/base/"})
	fromGeneric, err := Load("", generic, map[string]any{"trace-exporter": "otlp"})
	if err != nil || fromGeneric.OTelEndpoint != "https://collector.example.org/base/v1/traces" {
		t.Fatalf("generic OTLP base URL not normalized: %v", err)
	}
	env := lookup(map[string]string{"OTEL_EXPORTER_OTLP_ENDPOINT": "https://collector.example.org", "OTEL_EXPORTER_OTLP_TRACES_ENDPOINT": "https://traces.example.org/v1/traces"})
	o, err := Load("", env, nil)
	if err != nil || o.TraceExporter != "none" || o.OTelEndpoint != "" {
		t.Fatal("telemetry enabled implicitly")
	}
	o, err = Load("", env, map[string]any{"trace-exporter": "otlp"})
	if err != nil || o.OTelEndpoint != "https://traces.example.org/v1/traces" {
		t.Fatalf("OTel fallback failed: %v", err)
	}
	o, err = Load("", env, map[string]any{"trace-exporter": "otlp", "otel-endpoint": "https://explicit.example.org"})
	if err != nil || o.OTelEndpoint != "https://explicit.example.org" {
		t.Fatal("fallback overrides explicit flag")
	}
	o, err = Load("", env, map[string]any{"trace-exporter": "otlp", "otel-endpoint": ""})
	if err != nil || o.OTelEndpoint != "" {
		t.Fatal("fallback overrides explicit empty flag")
	}
}

func TestValidateTransactional(t *testing.T) {
	o := Defaults()
	o.HTTPToken = "old-secret"
	o.Hosts = []Host{{ID: "a", Endpoint: "wss://example.org", Token: "old-secret"}, {ID: "b", Endpoint: "bad"}}
	before := o
	before.Hosts = append([]Host(nil), o.Hosts...)
	if err := Validate(&o); err == nil {
		t.Fatal("accepted bad endpoint")
	}
	if !reflect.DeepEqual(o, before) {
		t.Fatal("failed validation mutated options")
	}
	o.Hosts = o.Hosts[:1]
	if err := Validate(&o); err != nil {
		t.Fatal(err)
	}
	if o.HTTPToken != "" || o.Hosts[0].Token != "old-secret" {
		t.Fatal("HTTP token must be file-only; validated host token must be preserved")
	}
	if err := Validate(nil); err == nil {
		t.Fatal("nil options accepted")
	}
}
