package state_test

import (
	"errors"
	"testing"

	"github.com/dariopb/perch/pkg/state"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

func TestDeleteResource(t *testing.T) {
	var s state.Store
	s.Delete(chatURI) // zero value and missing resource are safe
	install(t, &s, chatURI, 20, chatJSON)
	install(t, &s, sessionURI, 10, `{"title":"Session","chats":[],"lifecycle":"ready","status":0}`)
	if _, _, err := s.SetCatalog([]ahptypes.SessionSummary{{Resource: sessionURI, Title: "Session"}}); err != nil {
		t.Fatal(err)
	}
	s.Delete(chatURI)
	s.Delete(chatURI)
	if _, _, err := s.Snapshot(chatURI); !errors.Is(err, state.ErrNotFound) {
		t.Fatalf("deleted snapshot: %v", err)
	}
	if _, err := s.Chat(chatURI); !errors.Is(err, state.ErrNotFound) {
		t.Fatalf("deleted typed state: %v", err)
	}
	if _, _, err := s.Apply(action(t, chatURI, 21, `{"type":"chat/activityChanged","activity":"Late"}`)); !errors.Is(err, state.ErrNotFound) {
		t.Fatalf("action on deleted snapshot: %v", err)
	}
	if _, err := s.Session(sessionURI); err != nil {
		t.Fatalf("unrelated session lost: %v", err)
	}
	if catalog, err := s.Catalog(); err != nil || len(catalog) != 1 || catalog[0].Resource != sessionURI {
		t.Fatalf("catalog changed: %+v, %v", catalog, err)
	}
	if _, revision, err := s.Replace(chatURI, snapshot(t, chatURI, 0, chatJSON)); err != nil || revision != 1 {
		t.Fatalf("fresh replacement: revision %d, %v", revision, err)
	}
	// Retirement also cleared the old checkpoint.
	_, revision := apply(t, &s, chatURI, 1, `{"type":"chat/activityChanged","activity":"Fresh"}`)
	if revision != 2 {
		t.Fatalf("old checkpoint retained: revision %d", revision)
	}
}
