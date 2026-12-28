package httpserver

import (
	"context"
	"encoding/base64"
	"mime"
	"strconv"
	"strings"
	"unicode"

	"github.com/dariopb/perch/pkg/model"
	"github.com/labstack/echo/v4"
)

func (s *server) attachmentContent(binary bool) echo.HandlerFunc {
	return func(c echo.Context) error {
		access := scope(c, "session.read")
		access.Chat, access.Target = "", ""
		if !s.allowed(c, access) {
			return s.fail(c, "forbidden")
		}
		index, err := strconv.Atoi(c.Param("attachment"))
		if err != nil || index < 0 || index >= 256 {
			return model.Err("invalid_request", "Invalid attachment index")
		}
		reader, ok := s.svc.(interface {
			AttachmentContent(context.Context, string, string, string, string, int) (model.ToolContent, error)
		})
		if !ok {
			return model.Err("unsupported", "Attachment loading is unavailable")
		}
		value, err := reader.AttachmentContent(c.Request().Context(), c.Param("host"), c.Param("session"), c.Param("chat"), c.Param("turn"), index)
		if err != nil {
			return err
		}
		if len(value.Data) > base64.StdEncoding.EncodedLen(4<<20) {
			return model.Err("limit_exceeded", "Attachment exceeds preview limit")
		}
		if !binary {
			return c.JSON(200, value)
		}
		data, err := base64.StdEncoding.Strict().DecodeString(value.Data)
		if err != nil || len(data) > 4<<20 {
			return model.Err("upstream_error", "Invalid attachment data")
		}
		contentType, _, err := mime.ParseMediaType(value.ContentType)
		if err != nil {
			contentType = "application/octet-stream"
		}
		disposition := "attachment"
		switch contentType {
		case "image/png", "image/jpeg", "image/gif", "image/webp", "application/pdf":
			disposition = "inline"
		default:
			if strings.HasPrefix(contentType, "text/") || contentType == "application/json" || contentType == "application/xml" || contentType == "application/yaml" {
				contentType = "text/plain; charset=utf-8"
				disposition = "inline"
			} else {
				contentType = "application/octet-stream"
			}
		}
		if c.QueryParam("download") == "1" {
			disposition = "attachment"
		}
		name := strings.Map(func(r rune) rune {
			if unicode.IsControl(r) || r == '/' || r == '\\' {
				return '_'
			}
			return r
		}, value.Label)
		runes := []rune(name)
		if len(runes) > 180 {
			name = string(runes[:180])
		}
		if name == "" {
			name = "attachment"
		}
		c.Response().Header().Set("Content-Disposition", mime.FormatMediaType(disposition, map[string]string{"filename": name}))
		return c.Blob(200, contentType, data)
	}
}
