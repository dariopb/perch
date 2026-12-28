package webui

import (
	"bytes"
	"regexp"
	"strconv"

	"github.com/dariopb/perch/pkg/model"
	"github.com/microcosm-cc/bluemonday"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/extension"
)

// RenderedChat is a browser projection, not a change to the protocol model.
// Only this server-produced map is eligible for HTML insertion in the UI.
type RenderedChat struct {
	model.Chat
	RenderedMarkdown map[string]string `json:"renderedMarkdown"`
}

const (
	markdownRecentTurns = 100
	markdownMaxParts    = 2048
	markdownMaxBytes    = 1 << 20
)

// RenderChat enriches recent and active state directly; it never fetches history
// or retains a cache across chats. Old/oversized parts use the UI's text fallback.
// Parser and sanitizer are local to this call: no mutable global policy or
// parser state is shared by concurrent HTTP snapshots and SSE streams.
func RenderChat(chat model.Chat) RenderedChat {
	out := RenderedChat{Chat: chat, RenderedMarkdown: make(map[string]string)}
	md := goldmark.New(goldmark.WithExtensions(extension.GFM)) // raw HTML disabled
	policy := bluemonday.NewPolicy()
	policy.AllowElements("p", "br", "hr", "h1", "h2", "h3", "h4", "h5", "h6", "blockquote", "strong", "em", "del", "ul", "ol", "li", "pre", "code", "table", "thead", "tbody", "tr", "th", "td")
	policy.AllowAttrs("class").Matching(regexp.MustCompile(`^language-[a-zA-Z0-9_+-]+$`)).OnElements("code")
	policy.AllowAttrs("start").Matching(regexp.MustCompile(`^[0-9]+$`)).OnElements("ol")
	policy.AllowAttrs("href").OnElements("a")
	policy.AllowURLSchemes("http", "https")
	policy.AllowRelativeURLs(false)
	policy.RequireParseableURLs(true)
	policy.RequireNoFollowOnLinks(true)
	policy.RequireNoReferrerOnLinks(true)
	// In bluemonday v1.0.27 target=_blank also enforces rel=noopener.
	policy.AddTargetBlankToFullyQualifiedLinks(true)
	remaining := markdownMaxBytes
	render := func(id string, parts []ahptypes.ResponsePart) {
		for i, part := range parts {
			v, ok := part.Value.(*ahptypes.MarkdownResponsePart)
			if !ok || v == nil || v.Kind != "markdown" || len(out.RenderedMarkdown) >= markdownMaxParts || len(v.Content) > remaining {
				continue
			}
			var html bytes.Buffer
			if err := md.Convert([]byte(v.Content), &html); err != nil {
				continue
			}
			remaining -= len(v.Content)
			out.RenderedMarkdown[id+":"+strconv.Itoa(i)] = policy.Sanitize(html.String())
		}
	}
	// Active state takes precedence over a duplicate completed turn, just as in
	// the keyed browser timeline. Reserve the render budget for it first.
	if chat.ActiveTurn != nil {
		render(chat.ActiveTurn.Id, chat.ActiveTurn.ResponseParts)
	}
	start := len(chat.Turns) - markdownRecentTurns
	if start < 0 {
		start = 0
	}
	for i := len(chat.Turns) - 1; i >= start; i-- {
		turn := chat.Turns[i]
		if chat.ActiveTurn == nil || turn.Id != chat.ActiveTurn.Id {
			render(turn.Id, turn.ResponseParts)
		}
	}
	return out
}
