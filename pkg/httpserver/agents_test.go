package httpserver

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/dariopb/perch/pkg/model"
	"github.com/labstack/echo/v4"
)

type agentsAPI struct {
	*fakeAPI
	reads int
}

func (f *agentsAPI) Agents(_ context.Context, host string) (model.AgentCatalog, error) {
	f.reads++
	if host != "h" {
		return model.AgentCatalog{}, model.Err("not_found", "")
	}
	return model.AgentCatalog{HostID: host, Generation: 1, Agents: []model.HostAgent{{Provider: "zot", Name: "Zot", MultipleWorkingDirectories: true}, {Provider: "copilot", Name: "GitHub Copilot"}}}, nil
}
func TestAgentCatalogueAuthorizationAndPerTurnMessageDTO(t *testing.T) {
	f := &agentsAPI{fakeAPI: newFake()}
	defer f.hub.Close()
	e := echo.New()
	if err := RegisterAPI(e.Group("/mount"), f, Options{Token: "bootstrap-secret"}); err != nil {
		t.Fatal(err)
	}
	path := "/mount/api/v1/hosts/h/agents"
	requireStatus(t, request(e, "GET", path, "", nil), 401)
	if f.reads != 0 {
		t.Fatal("unauthenticated discovery")
	}
	res := request(e, "GET", path, "", bearer)
	requireStatus(t, res, 200)
	var catalog model.AgentCatalog
	_ = json.Unmarshal(res.Body.Bytes(), &catalog)
	if len(catalog.Agents) != 2 || catalog.HostID != "h" || res.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("invalid agent catalogue")
	}
	denied := echo.New()
	if err := RegisterAPI(denied.Group("/mount"), f, Options{Token: "bootstrap-secret", Authorizer: policy(func(r Resource) bool { return r.Action != "host.read" })}); err != nil {
		t.Fatal(err)
	}
	before := f.reads
	requireStatus(t, request(denied, "GET", path, "", bearer), 403)
	if f.reads != before {
		t.Fatal("agent discovery bypassed authorization")
	}
	message := "/mount/api/v1/hosts/h/sessions/" + f.session.Handle + "/chats/" + f.chat.Handle + "/messages"
	requireStatus(t, request(e, "POST", message, `{"text":"fixture","mode":"send","model":{"id":"cp-two"}}`, bearer), 202)
	var body model.Message
	if json.Unmarshal(f.command.Body, &body) != nil || body.Model == nil || body.Model.ID != "cp-two" {
		t.Fatal("turn model lost at HTTP boundary")
	}
}
