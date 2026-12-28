package model

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func TestResourceHandles(t *testing.T) {
	for _, uri := range []string{"ahp-session:/one", "ahp-session://provider/a-b", "ahp-session:/路径"} {
		got, err := URI(Handle(uri), "ahp-session")
		if err != nil || got != uri {
			t.Fatalf("round trip %q: %q %v", uri, got, err)
		}
	}
	for _, handle := range []string{"", "!", Handle("ahp-chat:/one"), Handle("ahp-session:/"), Handle("ahp-session:/one\n"), Handle("ahp-session:/\x00"), Handle("ahp-session:/" + strings.Repeat("x", 4096)), base64.RawURLEncoding.EncodeToString([]byte{'a', 0xff})} {
		if _, err := URI(handle, "ahp-session"); ErrorCode(err) != "invalid_request" {
			t.Fatalf("accepted invalid resource %q", handle)
		}
	}
}

func TestIDsAndPrivateOperationFields(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 100; i++ {
		id := NewID()
		if len(id) != 32 || seen[id] || !ValidHostID(id) {
			t.Fatal("invalid/random ID collision")
		}
		seen[id] = true
	}
	for _, id := range []string{"", "a/b", "a.b", "_bad", strings.Repeat("a", 65)} {
		if ValidHostID(id) {
			t.Fatal("accepted invalid host ID", id)
		}
	}
	data, err := json.Marshal(Operation{ID: "visible", Principal: "PRIVATE_PRINCIPAL", ClientID: "PRIVATE_CLIENT", ClientSeq: 21, Generation: 42})
	if err != nil || strings.Contains(string(data), "PRIVATE") || strings.Contains(string(data), "clientSeq") || strings.Contains(string(data), "generation") {
		t.Fatalf("private correlation leaked: %s %v", data, err)
	}
	if ErrorCode(fmt.Errorf("wrapped: %w", Err("conflict", "safe"))) != "conflict" {
		t.Fatal("wrapped typed error lost")
	}
}
