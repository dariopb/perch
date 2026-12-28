package webui

import (
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"

	"github.com/dariopb/perch/pkg/model"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
	"golang.org/x/net/html"
)

func markdownPart(content string) ahptypes.ResponsePart {
	return ahptypes.ResponsePart{Value: &ahptypes.MarkdownResponsePart{Kind: "markdown", Id: "m", Content: content}}
}
func markdownChat(content string) model.Chat {
	return model.Chat{ActiveTurn: &ahptypes.ActiveTurn{Id: "active", ResponseParts: []ahptypes.ResponsePart{markdownPart(content)}}}
}

func TestMarkdownActuallyRenders(t *testing.T) {
	content := "# Heading\n\n**bold** *emphasis* ~~deleted~~ `inline`\n\n> quote\n\n- first\n- second\n\n```go\nfmt.Println(\"<script>\")\n```\n\n| A | B |\n|---|---|\n| a | b |\n\n[secure](https://example.com/path?q=a&b=c) [plain](http://example.com/)"
	got := RenderChat(markdownChat(content)).RenderedMarkdown["active:0"]
	for _, want := range []string{"<h1>Heading</h1>", "<strong>bold</strong>", "<em>emphasis</em>", "<del>deleted</del>", "<code>inline</code>", "<blockquote>", "<ul>", "<li>first</li>", `<pre><code class="language-go">`, "&lt;script&gt;", "<table>", "<th>A</th>", `href="https://example.com/path?q=a&amp;b=c"`, `href="http://example.com/"`, `rel="nofollow noreferrer noopener"`} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in actual markdown HTML: %s", want, got)
		}
	}
}

func TestMarkdownRejectsActiveContent(t *testing.T) {
	for _, content := range []string{
		`<script>alert(1)</script><img src="https://evil.test/tracker" onerror="alert(1)"><iframe src="https://evil.test/"></iframe>`,
		`<a href="javascript:alert(1)">raw link</a><style>body{background:url(https://evil.test)}</style>`,
		`![external](https://evil.test/track) ![relative](/track) ![data](data:image/svg+xml;base64,PHN2Zz4=)`,
		`[js](javascript:alert%281%29) [data](data:text/html,bad) [file](file:///tmp/a) [mail](mailto:a@example.com)`,
		`[relative](/track) [scheme-relative](//evil.test/track) [fragment](#anchor)`,
		"[encoded](java&#x73;cript:alert%281%29)\n\n<svg onload=alert(1)><use href=\"https://evil.test/a\"></use></svg>",
		"```html\n<img src=\"https://evil.test/track\" onerror=alert(1)>\n```",
	} {
		t.Run(content, func(t *testing.T) {
			got := RenderChat(markdownChat(content)).RenderedMarkdown["active:0"]
			z := html.NewTokenizer(strings.NewReader(got))
			for {
				typ := z.Next()
				if typ == html.ErrorToken {
					if z.Err() != io.EOF {
						t.Fatal(z.Err())
					}
					break
				}
				if typ != html.StartTagToken && typ != html.SelfClosingTagToken {
					continue
				}
				token := z.Token()
				switch token.Data {
				case "p", "pre", "code", "a":
				default:
					t.Fatalf("unexpected active/raw element %s in %s", token.Data, got)
				}
				for _, attr := range token.Attr {
					if token.Data == "code" && attr.Key == "class" && attr.Val == "language-html" {
						continue
					}
					// GFM may autolink a URL left as text inside removed raw
					// tags. This is safe only as an explicit HTTP(S) link.
					if token.Data == "a" && ((attr.Key == "href" && (strings.HasPrefix(attr.Val, "https://") || strings.HasPrefix(attr.Val, "http://"))) || (attr.Key == "rel" && attr.Val == "nofollow noreferrer noopener") || (attr.Key == "target" && attr.Val == "_blank")) {
						continue
					}
					t.Fatalf("unexpected attribute %+v in %s", attr, got)
				}
			}
		})
	}
}

func TestMarkdownMapBoundsAndActivePrecedence(t *testing.T) {
	chat := markdownChat("**active**")
	for i := 0; i < markdownRecentTurns+10; i++ {
		chat.Turns = append(chat.Turns, ahptypes.Turn{Id: fmt.Sprint(i), ResponseParts: []ahptypes.ResponsePart{markdownPart("old")}})
	}
	chat.Turns[len(chat.Turns)-1].Id = "active"
	got := RenderChat(chat)
	if len(got.RenderedMarkdown) != markdownRecentTurns || got.RenderedMarkdown["active:0"] != "<p><strong>active</strong></p>\n" {
		t.Fatalf("wrong bounded/active enrichment: %+v", got.RenderedMarkdown)
	}
	if _, ok := got.RenderedMarkdown["0:0"]; ok {
		t.Fatal("rendered old history")
	}
	if len(got.Turns) != len(chat.Turns) {
		t.Fatal("truncated frozen chat data")
	}
	chat.ActiveTurn.ResponseParts = []ahptypes.ResponsePart{{Value: &ahptypes.ReasoningResponsePart{Kind: "reasoning", Content: "private"}}, markdownPart("**second**")}
	got = RenderChat(chat)
	if _, ok := got.RenderedMarkdown["active:0"]; ok {
		t.Fatal("rendered non-markdown")
	}
	if !strings.Contains(got.RenderedMarkdown["active:1"], "<strong>second</strong>") {
		t.Fatal("key is not actual part index")
	}

	chat = markdownChat(strings.Repeat("x", markdownMaxBytes+1))
	if len(RenderChat(chat).RenderedMarkdown) != 0 {
		t.Fatal("rendered oversized content")
	}
	chat = markdownChat("")
	chat.ActiveTurn.ResponseParts = make([]ahptypes.ResponsePart, markdownMaxParts+1)
	for i := range chat.ActiveTurn.ResponseParts {
		chat.ActiveTurn.ResponseParts[i] = markdownPart("x")
	}
	if len(RenderChat(chat).RenderedMarkdown) != markdownMaxParts {
		t.Fatal("unbounded entry map")
	}
}

func TestConcurrentMarkdownRendering(t *testing.T) {
	chat := markdownChat("**bold** [link](https://example.com/) ![tracker](https://evil.test/)\n\n```go\nx < y\n```")
	want := RenderChat(chat).RenderedMarkdown["active:0"]
	var wg sync.WaitGroup
	for i := 0; i < 24; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 10; j++ {
				if got := RenderChat(chat).RenderedMarkdown["active:0"]; got != want {
					t.Errorf("concurrent render changed: %s", got)
				}
			}
		}()
	}
	wg.Wait()
}
