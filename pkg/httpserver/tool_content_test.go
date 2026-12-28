package httpserver

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/dariopb/perch/pkg/model"
	"github.com/labstack/echo/v4"
)

type contentAPI struct {
	*fakeAPI
	reads int
}

func (f *contentAPI) ToolContent(_ context.Context, host, session, chat, turn, tool string, index int) (model.ToolContent, error) {
	f.reads++
	if host != "h" || session != f.session.Handle || chat != f.chat.Handle || turn != "turn" || tool != "tool" || index != 2 {
		return model.ToolContent{}, fmt.Errorf("invalid test scope")
	}
	return model.ToolContent{Type: "embeddedResource", ContentType: "text/plain", Data: "aGVsbG8="}, nil
}

func TestToolContentRouteChecksAuthScopeAndIndex(t *testing.T) {
	f := &contentAPI{fakeAPI: newFake()}
	defer f.hub.Close()
	// Use the interface registration path: ToolContent is an optional extension
	// for embedders, not permission to forward browser-supplied resource URIs.
	e := mountTest(t, f.fakeAPI, Options{Token: "secret"})
	base := "/mount/api/v1/hosts/h/sessions/" + f.session.Handle + "/chats/" + f.chat.Handle + "/turns/turn/tools/tool/content/"
	// A plain API lacking the extension must fail visibly without a panic.
	res := request(e, "GET", base+"2", "", map[string]string{"Authorization": "Bearer secret"})
	if res.Code != 422 {
		t.Fatalf("missing adapter: %d %s", res.Code, res.Body.String())
	}
	group := echo.New()
	if err := RegisterAPI(group.Group("/mount"), f, Options{Token: "secret"}); err != nil {
		t.Fatal(err)
	}
	res = request(group, "GET", base+"2", "", nil)
	if res.Code != 401 || f.reads != 0 {
		t.Fatal("unauthenticated result read")
	}
	for _, index := range []string{"-1", "256", "not-an-index"} {
		res = request(group, "GET", base+index, "", map[string]string{"Authorization": "Bearer secret"})
		if res.Code != 400 || f.reads != 0 {
			t.Fatal("invalid index reached service")
		}
	}
	res = request(group, "GET", base+"2", "", map[string]string{"Authorization": "Bearer secret"})
	if res.Code != 200 || f.reads != 1 || !strings.Contains(res.Body.String(), `"data":"aGVsbG8="`) || res.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("content response: %d %s", res.Code, res.Body.String())
	}
	if !strings.Contains(res.Header().Get("Content-Security-Policy"), "media-src data:") {
		t.Fatal("inline audio policy missing")
	}
}
