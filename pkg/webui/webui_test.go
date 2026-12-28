package webui

import (
	"bytes"
	"errors"
	"io/fs"
	"regexp"
	"strings"
	"sync"
	"testing"
)

func TestShellBasePaths(t *testing.T) {
	for _, tc := range []struct{ input, prefix string }{{"", "/"}, {"/", "/"}, {"/bridge/ahp", "/bridge/ahp/"}, {"/bridge/ahp/", "/bridge/ahp/"}, {"/a%20b", "/a%20b/"}} {
		t.Run(tc.input, func(t *testing.T) {
			var out bytes.Buffer
			if err := Shell(&out, tc.input); err != nil {
				t.Fatal(err)
			}
			html := out.String()
			for _, suffix := range []string{"assets/css/app.css", "assets/js/app.js"} {
				if !strings.Contains(html, tc.prefix+suffix) {
					t.Fatalf("missing mounted asset %s", suffix)
				}
			}
			if !strings.Contains(html, `content="`+tc.prefix+`"`) {
				t.Fatal("missing canonical base metadata")
			}
			if strings.Contains(html, "#ZgotmplZ") {
				t.Fatal("template rejected asset URL")
			}
			if strings.Contains(html, `id="help-panel"`) {
				t.Fatal("removed help section is still present")
			}
			re := regexp.MustCompile(`(?:src|href)="([^"]+)"`)
			for _, match := range re.FindAllStringSubmatch(html, -1) {
				relative := strings.TrimPrefix(match[1], tc.prefix+"assets/")
				if _, err := fs.ReadFile(Assets(), relative); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}
func TestRejectInvalidBaseBeforeWriting(t *testing.T) {
	for _, base := range []string{"relative", "//evil.test", "/../escape", "/a/./b", "/a//b", "/a?query", "/a#fragment", "/a\\b", "/%2e%2e", "/a%2fb", "/%00", "/%zz", "/a\n"} {
		var out bytes.Buffer
		if err := Shell(&out, base); err == nil {
			t.Errorf("accepted %q", base)
		}
		if out.Len() != 0 {
			t.Errorf("wrote invalid base %q", base)
		}
	}
}

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, errors.New("write failed") }
func TestShellWriteFailure(t *testing.T) {
	if err := Shell(failingWriter{}, "/"); err == nil {
		t.Fatal("ignored write error")
	}
}
func TestAssetsAndSecurityPolicy(t *testing.T) {
	for _, file := range []string{"css/app.css", "js/app.js", "js/core.js", "js/timeline.js", "js/navigation.js", "js/hosts.js"} {
		data, err := fs.ReadFile(Assets(), file)
		if err != nil {
			t.Fatal(err)
		}
		if len(data) == 0 {
			t.Fatal("empty asset")
		}
		if strings.HasSuffix(file, ".js") {
			if file != "js/timeline.js" && strings.Contains(string(data), "innerHTML") {
				t.Errorf("HTML insertion outside sanitized timeline in %s", file)
			}
			for _, unsafe := range []string{"insertAdjacentHTML", "localStorage", "sessionStorage", "BroadcastChannel", "eval("} {
				if strings.Contains(string(data), unsafe) {
					t.Errorf("unsafe/persistent construct %s in %s", unsafe, file)
				}
			}
		}
	}
	timeline, err := fs.ReadFile(Assets(), "js/timeline.js")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(timeline), ".innerHTML") != 1 || !strings.Contains(string(timeline), "if (node.markdownHTML !== html) node.body.innerHTML = html;") {
		t.Fatal("HTML insertion must be confined to stable sanitized markdown")
	}
	if _, err := fs.ReadFile(Assets(), "../templates/shell.html"); err == nil {
		t.Fatal("asset traversal allowed")
	}
	var out bytes.Buffer
	if err := Shell(&out, "/"); err != nil {
		t.Fatal(err)
	}
	html := out.String()
	if strings.Contains(html, "<style") || strings.Contains(html, "onclick=") || strings.Contains(html, "https://") {
		t.Fatal("inline or remote content in shell")
	}
	if strings.Count(html, "<script") != 1 || !strings.Contains(html, `type="module" src="/assets/js/app.js"`) {
		t.Fatal("script is not an external local module")
	}
}
func TestConcurrentShell(t *testing.T) {
	var wg sync.WaitGroup
	for i := 0; i < 30; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var out bytes.Buffer
			if err := Shell(&out, "/mount"); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
}
