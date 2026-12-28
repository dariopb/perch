package httpserver

import (
	"context"
	"encoding/json"
	"mime"
	"strings"
	"testing"

	"github.com/dariopb/perch/pkg/model"
	"github.com/labstack/echo/v4"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

type filesAPI struct {
	*fakeAPI
	reads int
}

func (f *filesAPI) Files(_ context.Context, host, session string, _ model.FileSelection) ([]ahptypes.DirectoryEntry, error) {
	f.reads++
	return []ahptypes.DirectoryEntry{{Name: "fixture.txt", Type: "file"}}, nil
}
func (f *filesAPI) FileContent(_ context.Context, host, session string, in model.FileSelection) (model.ToolContent, error) {
	f.reads++
	return model.ToolContent{Label: in.Path, ContentType: "text/plain", Data: "Zml4dHVyZQ=="}, nil
}
func (f *filesAPI) FilesDownload(_ context.Context, host, session string, _ model.FileSelection) ([]byte, string, error) {
	f.reads++
	return []byte("fixture"), "bad\r\n/path.txt", nil
}
func (f *filesAPI) Changes(_ context.Context, host, session string, _ model.ChangeSelection) (model.ChangesView, error) {
	f.reads++
	return model.ChangesView{Revision: "fixture", State: ahptypes.ChangesetState{Status: ahptypes.ChangesetStatusReady}}, nil
}
func (f *filesAPI) ChangeContent(_ context.Context, host, session string, _ model.ChangeSelection) (model.ToolContent, error) {
	f.reads++
	return model.ToolContent{}, nil
}
func TestFilesChangesRoutesAuthCSRFScopedWritesAndSafeDownloads(t *testing.T) {
	f := &filesAPI{fakeAPI: newFake()}
	defer f.hub.Close()
	e := echo.New()
	if err := RegisterAPI(e.Group("/mount"), f, Options{Token: "bootstrap-secret"}); err != nil {
		t.Fatal(err)
	}
	base := "/mount/api/v1/hosts/h/sessions/" + f.session.Handle
	for _, suffix := range []string{"/files/content", "/files/list", "/files/download", "/changes", "/changes/content", "/changes/invoke"} {
		requireStatus(t, request(e, "POST", base+suffix, `{}`, nil), 401)
	}
	if f.reads != 0 {
		t.Fatal("unauthenticated reads")
	}
	login := request(e, "POST", "/mount/api/v1/login", `{"token":"bootstrap-secret"}`, map[string]string{"Origin": "http://localhost"})
	requireStatus(t, login, 200)
	var auth map[string]string
	_ = json.Unmarshal(login.Body.Bytes(), &auth)
	cookie := login.Result().Cookies()[0]
	h := map[string]string{"Cookie": cookie.Name + "=" + cookie.Value, "Origin": "http://localhost"}
	requireStatus(t, request(e, "POST", base+"/files/download", `{"paths":["fixture.txt"]}`, h), 403)
	if f.reads != 0 {
		t.Fatal("CSRF bypass")
	}
	requireStatus(t, request(e, "POST", base+"/files/content", `{"path":"fixture.txt"}`, h), 403)
	h["X-CSRF-Token"] = auth["csrfToken"]
	res := request(e, "POST", base+"/files/download", `{"paths":["fixture.txt"]}`, h)
	requireStatus(t, res, 200)
	kind, fields, err := mime.ParseMediaType(res.Header().Get("Content-Disposition"))
	if err != nil || kind != "attachment" || strings.ContainsAny(fields["filename"], "\r\n/\\") || res.Header().Get("Content-Type") != "application/octet-stream" || res.Header().Get("Cache-Control") != "no-store" || res.Header().Get("X-Content-Type-Options") != "nosniff" || res.Body.String() != "fixture" {
		t.Fatal("unsafe file download")
	}
	for _, suffix := range []string{"/files/content", "/files/list", "/changes", "/changes/content"} {
		requireStatus(t, request(e, "POST", base+suffix, `{}`, h), 200)
	}
	body := `{"changeset":0,"file":"fixture-file","revision":"fixture","operation":"reject","confirmed":true}`
	h["Idempotency-Key"] = "fixture-once"
	requireStatus(t, request(e, "POST", base+"/changes/invoke", body, h), 202)
	if f.command.Kind != "changeset.invoke" || f.command.Session != f.session.Handle || f.command.Chat != "" || f.command.Target != "" || f.command.IdempotencyKey != "fixture-once" {
		t.Fatal("unscoped change command")
	}
	denied := echo.New()
	if err := RegisterAPI(denied.Group("/mount"), f, Options{Token: "bootstrap-secret", Authorizer: policy(func(r Resource) bool { return r.Action != "session.read" })}); err != nil {
		t.Fatal(err)
	}
	before := f.reads
	for _, suffix := range []string{"/files/content", "/files/list", "/files/download", "/changes", "/changes/content", "/changes/invoke"} {
		requireStatus(t, request(denied, "POST", base+suffix, body, bearer), 403)
	}
	if before != f.reads {
		t.Fatal("session authorization bypass")
	}
	requireStatus(t, request(e, "POST", base+"/files/list", `{"uri":"file:///etc/passwd"}`, bearer), 400)
}
