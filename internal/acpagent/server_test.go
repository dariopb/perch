package acpagent

import "testing"

func TestParseEndpointInlineToken(t *testing.T) {
	endpoint := "wss://perch.example/ahp-bridge"
	upstream, token, err := parseEndpoint(endpoint + "?tkn=sample%2Btoken")
	if err != nil || upstream != endpoint || token != "sample+token" {
		t.Fatalf("unexpected endpoint/token: %q, %q (%v)", upstream, token, err)
	}
	for _, query := range []string{"?tkn=", "?tkn=one&tkn=two", "?tkn=sample&other=value", "?tkn=%zz"} {
		if _, _, err := parseEndpoint(endpoint + query); err == nil {
			t.Errorf("invalid query accepted: %q", query)
		}
	}
}
