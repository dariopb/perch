package httpserver

import (
	"context"
	"encoding/base64"
	"mime"
	"strings"
	"testing"

	"github.com/dariopb/perch/pkg/model"
	"github.com/labstack/echo/v4"
)

type attachmentAPI struct {
	*fakeAPI
	reads   int
	content model.ToolContent
}

func (f *attachmentAPI) AttachmentContent(_ context.Context, host, session, chat, turn string, index int) (model.ToolContent, error) {
	if host != "h" || session != f.session.Handle || chat != f.chat.Handle || turn != "turn" || index != 0 {
		return model.ToolContent{}, model.Err("not_found", "Attachment not found")
	}
	f.reads++
	return f.content, nil
}
func TestAttachmentRoutesAuthorizeAndChooseSafeFileHandlers(t *testing.T) {
	f := &attachmentAPI{fakeAPI: newFake(), content: model.ToolContent{Type: "embeddedResource", Label: "notes #%.txt", ContentType: "text/plain", Data: base64.StdEncoding.EncodeToString([]byte("actual file bytes"))}}
	defer f.hub.Close()
	e := echo.New()
	if err := RegisterAPI(e.Group("/mount"), f, Options{Token: "bootstrap-secret"}); err != nil {
		t.Fatal(err)
	}
	path := "/mount/api/v1/hosts/h/sessions/" + f.session.Handle + "/chats/" + f.chat.Handle + "/turns/turn/attachments/0"
	requireStatus(t, request(e, "GET", path, "", nil), 401)
	if f.reads != 0 {
		t.Fatal("unauthenticated file read")
	}
	for _, suffix := range []string{"", "/file"} {
		requireStatus(t, request(e, "GET", path+suffix, "", bearer), 200)
	}
	for _, tc := range []struct{ mime, query, kind, served string }{{"application/pdf", "", "inline", "application/pdf"}, {"image/png", "", "inline", "image/png"}, {"text/html", "", "inline", "text/plain; charset=utf-8"}, {"image/svg+xml", "", "attachment", "application/octet-stream"}, {"application/vnd.openxmlformats-officedocument.wordprocessingml.document", "", "attachment", "application/octet-stream"}, {"application/pdf", "?download=1", "attachment", "application/pdf"}} {
		f.content.ContentType = tc.mime
		res := request(e, "GET", path+"/file"+tc.query, "", bearer)
		requireStatus(t, res, 200)
		kind, fields, err := mime.ParseMediaType(res.Header().Get("Content-Disposition"))
		if err != nil || kind != tc.kind || fields["filename"] != f.content.Label || res.Header().Get("Content-Type") != tc.served || res.Header().Get("Cache-Control") != "no-store" || res.Header().Get("X-Content-Type-Options") != "nosniff" || res.Body.String() != "actual file bytes" {
			t.Fatal("unsafe or incorrect native file handler")
		}
	}
	denied := echo.New()
	if err := RegisterAPI(denied.Group("/mount"), f, Options{Token: "bootstrap-secret", Authorizer: policy(func(r Resource) bool { return r.Action != "session.read" })}); err != nil {
		t.Fatal(err)
	}
	before := f.reads
	requireStatus(t, request(denied, "GET", path+"/file", "", bearer), 403)
	if f.reads != before {
		t.Fatal("session denial bypassed for attachment")
	}
	f.content.Label = "bad\r\n/header.txt"
	res := request(e, "GET", path+"/file", "", bearer)
	if strings.ContainsAny(res.Header().Get("Content-Disposition"), "\r\n") {
		t.Fatal("filename header injection")
	}
}
