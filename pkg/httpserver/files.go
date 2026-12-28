package httpserver

import (
	"context"
	"mime"
	"strings"
	"unicode"

	"github.com/dariopb/perch/pkg/model"
	"github.com/labstack/echo/v4"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

type filesReader interface {
	Files(context.Context, string, string, model.FileSelection) ([]ahptypes.DirectoryEntry, error)
	FilesDownload(context.Context, string, string, model.FileSelection) ([]byte, string, error)
	Changes(context.Context, string, string, model.ChangeSelection) (model.ChangesView, error)
	ChangeContent(context.Context, string, string, model.ChangeSelection) (model.ToolContent, error)
}

func (s *server) sessionFiles(kind string) echo.HandlerFunc {
	return func(c echo.Context) error {
		if kind == "file-content" {
			var in model.FileSelection
			if err := s.decode(c, &in, false); err != nil {
				return err
			}
			reader, ok := s.svc.(interface {
				FileContent(context.Context, string, string, model.FileSelection) (model.ToolContent, error)
			})
			if !ok {
				return model.Err("unsupported", "File opening unavailable")
			}
			v, err := reader.FileContent(c.Request().Context(), c.Param("host"), c.Param("session"), in)
			return writeJSON(c, 200, v, err)
		}
		reader, ok := s.svc.(filesReader)
		if !ok {
			return model.Err("unsupported", "Files and changes unavailable")
		}
		ctx, host, session := c.Request().Context(), c.Param("host"), c.Param("session")
		if kind == "list" || kind == "download" {
			var in model.FileSelection
			if err := s.decode(c, &in, false); err != nil {
				return err
			}
			if kind == "list" {
				v, err := reader.Files(ctx, host, session, in)
				return writeJSON(c, 200, v, err)
			}
			data, name, err := reader.FilesDownload(ctx, host, session, in)
			if err != nil {
				return err
			}
			name = strings.Map(func(r rune) rune {
				if unicode.IsControl(r) || r == '/' || r == '\\' {
					return '_'
				}
				return r
			}, name)
			runes := []rune(name)
			if len(runes) > 180 {
				name = string(runes[:180])
			}
			c.Response().Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": name}))
			contentType := "application/octet-stream"
			if len(in.Paths) > 1 {
				contentType = "application/zip"
			}
			return c.Blob(200, contentType, data)
		}
		var in model.ChangeSelection
		if err := s.decode(c, &in, false); err != nil {
			return err
		}
		if kind == "changes" {
			v, err := reader.Changes(ctx, host, session, in)
			return writeJSON(c, 200, v, err)
		}
		v, err := reader.ChangeContent(ctx, host, session, in)
		return writeJSON(c, 200, v, err)
	}
}
