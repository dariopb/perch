package httpserver

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"

	"github.com/dariopb/perch/pkg/model"
	"github.com/labstack/echo/v4"
)

type historyAPI struct {
	*fakeAPI
	reads int
}

func (f *historyAPI) FetchTurns(_ context.Context, host, session, chat, cursor string) (model.Chat, error) {
	if host != "h" || session != f.session.Handle || chat != f.chat.Handle || cursor != "PRIVATE_CURSOR_SENTINEL" {
		return model.Chat{}, model.Err("invalid_request", "Invalid history request")
	}
	f.reads++
	f.chat.TurnsNextCursor = nil
	f.chat.Revision++
	return f.chat, nil
}
func TestHistoryRouteUsesReadAuthorizationAndDoesNotLogCursor(t *testing.T) {
	f := &historyAPI{fakeAPI: newFake()}
	defer f.hub.Close()
	var logs bytes.Buffer
	e := echo.New()
	if err := RegisterAPI(e.Group("/mount"), f, Options{Token: "bootstrap-secret", Logger: slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})), Authorizer: policy(func(r Resource) bool { return r.Action != "chat.message" })}); err != nil {
		t.Fatal(err)
	}
	path := "/mount/api/v1/hosts/h/sessions/" + f.session.Handle + "/chats/" + f.chat.Handle + "/history"
	body := `{"cursor":"PRIVATE_CURSOR_SENTINEL"}`
	cursor := "PRIVATE_CURSOR_SENTINEL"
	f.chat.TurnsNextCursor = &cursor
	initial := request(e, "GET", strings.TrimSuffix(path, "/history"), "", bearer)
	requireStatus(t, initial, 200)
	if !strings.Contains(initial.Body.String(), `"turnsNextCursor":"PRIVATE_CURSOR_SENTINEL"`) {
		t.Fatal("chat cursor was not exposed")
	}
	requireStatus(t, request(e, "POST", path, body, nil), 401)
	for _, body := range []string{`{"cursor":4}`, `{"cursor":"value","uri":"injected"}`, `[]`} {
		requireStatus(t, request(e, "POST", path, body, bearer), 400)
	}
	if f.reads != 0 {
		t.Fatal("unauthorized or malformed history fetch reached adapter")
	}
	res := request(e, "POST", path, body, bearer)
	requireStatus(t, res, 200)
	if f.reads != 1 || strings.Contains(res.Body.String(), `"operation"`) {
		t.Fatal("history was routed as a mutation operation")
	}
	if strings.Contains(logs.String(), "PRIVATE_CURSOR_SENTINEL") {
		t.Fatal("opaque cursor leaked into logs")
	}
	denied := echo.New()
	if err := RegisterAPI(denied.Group("/mount"), f, Options{Token: "bootstrap-secret", Authorizer: policy(func(r Resource) bool { return r.Action != "session.read" })}); err != nil {
		t.Fatal(err)
	}
	requireStatus(t, request(denied, "POST", path, body, bearer), 403)
	if f.reads != 1 {
		t.Fatal("session history authorization bypassed")
	}
}
