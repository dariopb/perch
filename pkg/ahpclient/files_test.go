package ahpclient

import (
	"context"
	"github.com/dariopb/perch/pkg/service"
	"reflect"
	"testing"

	"github.com/microsoft/agent-host-protocol/clients/go/ahp"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

func TestChangesetLazySubscriptionTypedStateAndRetirement(t *testing.T) {
	f := newFakeTransport("files", 0)
	b := testBackend(t, func(context.Context, string) (ahp.Transport, error) { return f, nil })
	log := newUpdateLog()
	connectTestHost(t, b, "files", log.emit)
	uri := "ahp-changeset:/fixture"
	v, err := b.Changeset(testContext(t), "files", uri)
	if err != nil || v.Status != ahptypes.ChangesetStatusReady {
		t.Fatal("changeset read failed", err)
	}
	if _, err = b.Changeset(testContext(t), "files", uri); err != nil || f.count("subscribe", uri) != 1 {
		t.Fatal("changeset subscription was not deduplicated")
	}
	log.wait(t, func(u service.Update) bool { return u.Kind == "changeset" && u.URI == uri })
	h, _ := resourceHost(t, nil)
	cacheResource(t, h, testSessionURI, ahptypes.SnapshotState{Session: &ahptypes.SessionState{Changesets: []ahptypes.Changeset{{UriTemplate: uri}}}})
	cacheResource(t, h, uri, ahptypes.SnapshotState{Changeset: &ahptypes.ChangesetState{Status: ahptypes.ChangesetStatusReady}})
	h.retireSession(testSessionURI)
	assertRetired(t, h, uri, testSessionURI)
	for method, want := range map[string]reflect.Type{"resourceList": reflect.TypeFor[ahptypes.ResourceListResult](), "resourceResolve": reflect.TypeFor[ahptypes.ResourceResolveResult](), "invokeChangesetOperation": reflect.TypeFor[ahptypes.InvokeChangesetOperationResult]()} {
		if requestTypes[method].result != want {
			t.Fatal("missing typed request result")
		}
	}
}
