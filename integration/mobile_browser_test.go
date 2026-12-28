package integration

// Opt-in real Firefox mobile-width regression, with no live AHP transport:
// AHP_CLIENT_BROWSER_E2E=1 go test ./integration -run '^TestBrowserMobileChatLayout$' -count=1 -v -timeout 4m
import (
	"context"
	"fmt"
	"net"
	"net/http/httptest"
	"os"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/dariopb/perch/pkg/httpserver"
	"github.com/dariopb/perch/pkg/model"
	"github.com/dariopb/perch/pkg/service"
	"github.com/labstack/echo/v4"
)

func TestBrowserMobileChatLayout(t *testing.T) {
	if os.Getenv("AHP_CLIENT_BROWSER_E2E") != "1" {
		t.Skip("requires AHP_CLIENT_BROWSER_E2E=1, Firefox and geckodriver; no live AHP host")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	// Extend a detached official-SDK fixture, never the shared fixture or a live
	// backend. Unique IDs and long paragraphs exercise actual browser scrolling.
	state := browserClone(browserModelState())
	seed := browserClone(state.Chat.Turns[0])
	for i := 0; i < 32; i++ {
		turn := browserClone(seed)
		turn.Id = fmt.Sprintf("mobile-history-%d", i)
		turn.Message.Text = fmt.Sprintf("Mobile historical question %d\n\n", i) + strings.Repeat("Long fixture paragraph wraps naturally at narrow mobile widths. ", 12)
		state.Chat.Turns = append(state.Chat.Turns, turn)
	}
	backend := &browserBackend{state: state}
	original := browserClone(state)
	svc, err := service.New(service.Options{Backend: backend, AllowInsecureUpstream: true, RequestTimeout: 10 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := svc.Shutdown(ctx); err != nil {
			t.Error(err)
		}
	})
	e := echo.New()
	trace := &browserHTTPTrace{}
	e.Use(trace.middleware)
	token := model.NewID()
	if err := httpserver.Register(e.Group("/client"), svc, httpserver.Options{Token: token, Heartbeat: time.Second}); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp4", "0.0.0.0:0")
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewUnstartedServer(e)
	_ = server.Listener.Close()
	server.Listener = listener
	server.Start()
	t.Cleanup(server.Close)
	address, lan := browserLANAddress(t)
	origin := "http://" + net.JoinHostPort(address, fmt.Sprint(listener.Addr().(*net.TCPAddr).Port))
	d := startBrowser(t, ctx)
	d.command("POST", "/window/rect", map[string]int{"width": 390, "height": 844}, nil)
	d.command("POST", "/url", map[string]string{"url": origin + "/client/"}, nil)
	t.Logf("actual Firefox viewport/window: %v; LAN HTTP origin: %s", d.script(`return {innerWidth, innerHeight, outerWidth, outerHeight, devicePixelRatio};`), origin)
	check := func(label, script string, args ...any) {
		t.Helper()
		if d.script(script, args...) != true {
			t.Fatalf("%s; geometry/state: %v", label, d.script(`return {viewport:[innerWidth,innerHeight], scroll:[scrollX,scrollY], active:document.activeElement?.id, nodes:Object.fromEntries(['timeline','turns','sidebar','sidebar-toggle','composer','session-title','chat-title','queue-panel','status-panel'].map(id=>{const e=document.getElementById(id); if(!e)return [id,null];const r=e.getBoundingClientRect(),s=getComputedStyle(e);return [id,{tag:e.tagName,hidden:e.hidden,inert:e.inert,display:s.display,position:s.position,rect:[r.x,r.y,r.width,r.height],scroll:[e.scrollTop,e.scrollHeight,e.clientHeight]}]}))};`))
		}
	}
	check("mobile breakpoint reached", `return innerWidth <= 768;`)
	d.script(`window.__mobileE2E={errors:[],notices:[],csp:[]};
	window.addEventListener('error',e=>__mobileE2E.errors.push(String(e.message||e.type)));
	window.addEventListener('unhandledrejection',e=>__mobileE2E.errors.push(String(e.reason)));
	document.addEventListener('securitypolicyviolation',e=>__mobileE2E.csp.push(e.violatedDirective));
	const n=document.getElementById('notice');__mobileE2E.notices.push(n.textContent);
	new MutationObserver(()=>__mobileE2E.notices.push(n.textContent)).observe(n,{subtree:true,childList:true,characterData:true});`)
	if lan {
		check("insecure LAN crypto fallback", `return !isSecureContext && typeof crypto.randomUUID==='undefined' && typeof crypto.getRandomValues==='function';`)
	}
	d.wait("login", `!document.getElementById('login').hidden`)
	d.script(`const e=document.getElementById('login-token');e.value=arguments[0];e.dispatchEvent(new Event('input',{bubbles:true}));`, token)
	d.click("#login-form button")
	d.wait("mobile workspace", `!document.getElementById('workspace').hidden && !!document.getElementById('sidebar-toggle') && !!document.getElementById('turns')`)
	closed := `document.getElementById('sidebar-toggle').getAttribute('aria-expanded')==='false'`
	opened := `document.getElementById('sidebar-toggle').getAttribute('aria-expanded')==='true'`
	d.wait("drawer initially closed", closed)
	check("closed drawer cannot take focus", `const s=document.getElementById('sidebar'),a=document.getElementById('add-host');a.focus();return !s.contains(document.activeElement) && (s.inert || getComputedStyle(s).display==='none' || s.hidden);`)
	d.click("#sidebar-toggle")
	d.wait("drawer open", opened)
	check("drawer makes main inert", `return document.getElementById('timeline').inert && document.getElementById('sidebar').contains(document.activeElement);`)
	d.click("#add-host")
	d.wait("native register-host dialog", `document.getElementById('dialog').open && document.getElementById('dialog-title').textContent==='Register host'`)
	d.script(`const inputs=document.querySelectorAll('#dialog-fields input');['webtest','Mobile fixture host','ws://example.invalid/ahp'].forEach((v,i)=>{inputs[i].value=v;inputs[i].dispatchEvent(new Event('input',{bubbles:true}));});`)
	d.click("#dialog-submit")
	d.wait("connected fixture catalog", `!document.getElementById('dialog').open && document.getElementById('host-status').textContent==='connected — session_count: 1 — catalog fresh' && document.querySelector('#sessions button')?.textContent===arguments[0]`, browserTitle)
	d.wait("screenshot-inspired host overview", `document.getElementById('hosts-summary').textContent==='1 saved · 1 connected' && document.querySelector('.host-card .host-state').textContent==='Connected' && document.querySelector('.host-card .transport-tag').textContent==='Not encrypted' && document.querySelector('.host-card .catalog-meta').textContent==='1 session'`)
	check("compact understated host card and borderless session links", `const card=document.querySelector('.host-card'),label=card.querySelector('.host-label'),endpoint=card.querySelector('.host-endpoint'),button=card.querySelector('.host-session'),heading=document.getElementById('hosts-heading'),session=document.querySelector('#sessions button'),style=getComputedStyle(card);return parseFloat(getComputedStyle(heading).fontSize)===24 && parseFloat(getComputedStyle(label).fontSize)===14 && card.getBoundingClientRect().height<=140 && style.backgroundColor==='rgba(0, 0, 0, 0)' && endpoint.textContent==='example.invalid' && !card.textContent.includes('ws://') && !button.disabled && button.getBoundingClientRect().height>=30 && button.getBoundingClientRect().height<=32 && parseFloat(getComputedStyle(button).borderTopWidth)===0 && parseFloat(getComputedStyle(session).borderTopWidth)===0 && getComputedStyle(session).backgroundColor==='rgba(0, 0, 0, 0)' && !document.getElementById('host-advanced').open && !document.getElementById('settings-panel').open;`)
	check("host drawer and cards never overflow horizontally", `const s=document.getElementById('sidebar');return s.scrollWidth<=s.clientWidth+1 && Array.from(s.querySelectorAll('.host-card,.host-group,.add-host')).every(e=>{const r=e.getBoundingClientRect(),p=s.getBoundingClientRect();return r.width>0 && r.left>=p.left && r.right<=p.right+1;});`)
	// Select the reference's dark theme through the actual Settings disclosure.
	// Verify the light alternative too; do not rely on the test machine's OS theme.
	d.click("#settings-panel > summary")
	d.script(`const theme=document.getElementById('theme');theme.value='light';theme.dispatchEvent(new Event('change',{bubbles:true}));`)
	d.wait("light theme readable surface", `getComputedStyle(document.documentElement).getPropertyValue('--bg-canvas').trim()==='#ffffff' && !document.getElementById('theme').disabled`)
	d.script(`const theme=document.getElementById('theme');theme.value='dark';theme.dispatchEvent(new Event('change',{bubbles:true}));`)
	d.wait("reference dark palette", `getComputedStyle(document.documentElement).getPropertyValue('--bg-canvas').trim()==='#0d1117' && !document.getElementById('theme').disabled`)
	d.click("#settings-panel > summary")
	d.script(`document.getElementById('sidebar').scrollTop=0;`)
	d.screenshot("mobile-hosts")
	d.click("#sessions button")
	ready := `document.getElementById('session-title').textContent===arguments[0] && document.getElementById('chat-title').textContent.includes('Fixture chat') && document.querySelector('#sessions button[aria-pressed="true"]') && document.getElementById('chats').value && !document.getElementById('patch-session').disabled && !document.getElementById('completions').disabled && !document.getElementById('session-status').textContent.includes('stale') && document.getElementById('turns').innerText.includes(arguments[1]) && document.getElementById('turns').innerText.includes(arguments[2])`
	d.wait("selected fixture snapshots", ready, browserTitle, browserQuestion, browserAnswer)
	d.wait("session selection auto closes drawer", closed)
	t.Logf("composer control geometry: %v", d.script(`return ['session-model','session-reasoning','mode','send','attach-file','advanced-panel'].map(id=>{const e=document.getElementById(id),r=(id==='advanced-panel'?e.querySelector('summary'):e).getBoundingClientRect();return {id,height:r.height,bottom:r.bottom,width:r.width,parentWidth:e.parentElement.getBoundingClientRect().width,spanMax:e.querySelector('span:last-child')?getComputedStyle(e.querySelector('span:last-child')).maxWidth:''};});`))
	check("compact composer controls align at their bottom edges", `const select=document.getElementById('mode').getBoundingClientRect(),button=document.getElementById('send').getBoundingClientRect(),summary=document.querySelector('#advanced-panel > summary').getBoundingClientRect();return Math.abs(select.bottom-button.bottom)<1 && Math.abs(select.height-button.height)<1 && select.height>=30 && select.height<=31 && summary.height<=27;`)
	selectedChat := d.script(`return document.getElementById('chats').value;`)
	check("main fills viewport without header strip or horizontal overflow", `const m=document.getElementById('timeline'),r=m.getBoundingClientRect(),b=document.getElementById('sidebar-toggle').getBoundingClientRect();return m.tagName==='MAIN' && Math.abs(r.left)<2 && Math.abs(r.top)<2 && Math.abs(r.width-innerWidth)<2 && Math.abs(r.height-innerHeight)<2 && b.width>=44 && b.height>=44 && document.documentElement.scrollWidth<=innerWidth+1 && document.body.scrollWidth<=innerWidth+1 && m.scrollWidth<=m.clientWidth+1;`)
	check("ordered turns and normal-flow composer/titles/status", `const m=document.getElementById('timeline'),turns=document.getElementById('turns'),c=document.getElementById('composer'),status=document.getElementById('status-panel');const flow=e=>e && !['fixed','sticky','absolute'].includes(getComputedStyle(e).position);return turns.children.length===33 && Array.from(turns.children).every((e,i)=>e.querySelector('.user-message')?.textContent.startsWith(i===0 ? 'Immutable fixture question' : 'Mobile historical question '+(i-1)+'\n')) && flow(turns) && getComputedStyle(turns).overflowY!=='auto' && m.contains(turns) && m.contains(c) && m.contains(status) && ['composer','session-title','chat-title','status-panel'].every(id=>flow(document.getElementById(id))) && Array.from(m.querySelectorAll('.chat-header,.chat-toolbar')).every(flow) && status.tagName==='DETAILS' && status.getBoundingClientRect().bottom<=c.getBoundingClientRect().bottom+1;`)
	check("empty pending queue hidden", `const p=document.getElementById('queue-panel');return p.tagName==='DETAILS' && p.hidden && p.getBoundingClientRect().height===0;`)
	d.script(`document.getElementById('timeline').scrollTop=0;`)
	d.screenshot("mobile-chat")
	check("titles and first content visible at top", `const m=document.getElementById('timeline'),v=e=>{const r=e.getBoundingClientRect();return r.width>0&&r.height>0&&r.top>=0&&r.bottom<=innerHeight;};return ['session-title','chat-title'].every(id=>v(document.getElementById(id))) && document.getElementById('turns').getBoundingClientRect().top<innerHeight && m.scrollHeight>m.clientHeight+1000;`)
	d.script(`document.getElementById('timeline').scrollTop=600;const e=document.getElementById('draft');e.value=arguments[0];e.dispatchEvent(new Event('input',{bubbles:true}));`, browserDraft)
	d.wait("main actually scrolls and latest button appears", `document.getElementById('timeline').scrollTop>=599 && !document.getElementById('latest').hidden`)
	check("body/root do not scroll", `window.scrollTo(0,500);return scrollY===0 && document.scrollingElement.scrollHeight<=innerHeight+1 && document.body.getBoundingClientRect().top===0;`)
	const preserve = `return document.getElementById('draft').value===arguments[0] && document.getElementById('chats').value===arguments[1] && Math.abs(document.getElementById('timeline').scrollTop-arguments[2])<2;`
	scroll := d.script(`return document.getElementById('timeline').scrollTop;`)
	key := func(value string) {
		d.command("POST", "/actions", map[string]any{"actions": []any{map[string]any{"type": "key", "id": "mobile-keyboard", "actions": []any{map[string]string{"type": "keyDown", "value": value}, map[string]string{"type": "keyUp", "value": value}}}}}, nil)
	}
	for _, method := range []string{"backdrop", "close", "Escape"} {
		d.click("#sidebar-toggle")
		d.wait("drawer opened for "+method, opened)
		check("main inert and drawer focus", `return document.getElementById('timeline').inert && document.getElementById('sidebar').contains(document.activeElement);`)
		// Real WebDriver keyboard navigation, not synthetic key events.
		for i := 0; i < 24; i++ {
			key("\ue004")
			check("Tab focus remains inside drawer", `return document.getElementById('sidebar').contains(document.activeElement);`)
		}
		check("drawer preserves scope and scroll", preserve, browserDraft, selectedChat, scroll)
		switch method {
		case "backdrop":
			// WebDriver's default center can be covered by the drawer; click the
			// exposed far-right backdrop with a real pointer action.
			x := d.script(`return innerWidth-5;`)
			d.command("POST", "/actions", map[string]any{"actions": []any{map[string]any{"type": "pointer", "id": "mobile-pointer", "parameters": map[string]string{"pointerType": "mouse"}, "actions": []any{map[string]any{"type": "pointerMove", "duration": 0, "x": x, "y": 400, "origin": "viewport"}, map[string]any{"type": "pointerDown", "button": 0}, map[string]any{"type": "pointerUp", "button": 0}}}}}, nil)
		case "close":
			d.click("#sidebar-close")
		case "Escape":
			key("\ue00c")
		}
		d.wait("drawer closed by "+method, closed)
		check("close restores main and menu focus", `return !document.getElementById('timeline').inert && document.activeElement===document.getElementById('sidebar-toggle');`)
		check("close preserves private draft, chat and scroll", preserve, browserDraft, selectedChat, scroll)
	}
	d.click("#latest")
	d.wait("jump to bottom", `document.getElementById('timeline').scrollHeight-document.getElementById('timeline').scrollTop-document.getElementById('timeline').clientHeight<2 && document.getElementById('latest').hidden`)
	check("composer visible at bottom", `const r=document.getElementById('composer').getBoundingClientRect();return r.width>0 && r.top>=0 && r.bottom<=innerHeight+1;`)
	d.click("#sidebar-toggle")
	d.wait("drawer for disconnect", opened)
	d.click("#host-advanced > summary")
	d.click("#disconnect")
	d.wait("disconnected selected controls", `document.getElementById('host-status').textContent==='disconnected — session_count: 1 — catalog stale' && document.getElementById('notice').textContent===document.getElementById('host-status').textContent && document.getElementById('send').disabled && document.getElementById('patch-session').disabled && document.getElementById('completions').disabled && document.getElementById('session-status').textContent.includes('stale')`)
	check("disconnect retains draft and selected chat", `return document.getElementById('draft').value===arguments[0] && document.getElementById('chats').value===arguments[1] && !!document.querySelector('#sessions button[aria-pressed="true"]');`, browserDraft, selectedChat)
	d.click("#connect")
	d.wait("reconnect authoritative status", `document.getElementById('host-status').textContent==='connected — session_count: 1 — catalog fresh' && document.getElementById('notice').textContent===document.getElementById('host-status').textContent`)
	d.wait("reconnect selected controls", ready, browserTitle, browserQuestion, browserAnswer)
	d.wait("reconnect private draft retained", `document.getElementById('draft').value===arguments[0] && document.getElementById('chats').value===arguments[1] && !document.getElementById('send').disabled`, browserDraft, selectedChat)
	d.click("#sidebar-close")
	d.wait("reconnected drawer closed", closed)
	if d.script(`return __mobileE2E.errors.length===0 && __mobileE2E.csp.length===0 && !__mobileE2E.notices.some(n=>n.includes('Request accepted; awaiting authoritative state.') || /randomUUID|UUID.*error/i.test(n));`) != true {
		t.Fatalf("runtime/CSP/notice regression: %v", d.script(`return __mobileE2E;`))
	}
	backend.mu.Lock()
	if backend.connects != 2 || backend.disconnects != 1 || backend.generation != 2 || backend.sessions < 2 || backend.chats < 2 || len(backend.unexpected) != 0 || !reflect.DeepEqual(original, backend.state) {
		t.Errorf("backend contract: connects=%d disconnects=%d generation=%d sessions=%d chats=%d unexpected=%v immutable=%v", backend.connects, backend.disconnects, backend.generation, backend.sessions, backend.chats, backend.unexpected, reflect.DeepEqual(original, backend.state))
	}
	backend.mu.Unlock()
	trace.mu.Lock()
	observations := append([]browserHTTPObservation(nil), trace.requests...)
	trace.mu.Unlock()
	seen := map[string]bool{}
	uuid := regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
	for _, r := range observations {
		if r.privateDraft {
			t.Error("private draft transmitted over HTTP")
		}
		if r.method == "GET" {
			if r.path == "/client/" && r.status == 200 && strings.Contains(r.csp, "script-src 'self'") && !strings.Contains(r.csp, "unsafe-inline") {
				seen["CSP shell"] = true
			}
			continue
		}
		expected := map[string]int{"/client/api/v1/login": 200, "/client/api/v1/hosts": 201, "/client/api/v1/hosts/webtest/disconnect": 204, "/client/api/v1/hosts/webtest/connect": 204, "/client/api/v1/settings": 200}
		status, allowed := expected[r.path]
		method := "POST"
		if r.path == "/client/api/v1/settings" {
			method = "PUT"
		}
		if !allowed || r.method != method || r.status != status {
			t.Errorf("unexpected mutation/status: %s %s %d", r.method, r.path, r.status)
		}
		if r.origin != origin || r.authorization {
			t.Errorf("LAN cookie authentication violated: %s", r.path)
		}
		if !strings.HasSuffix(r.path, "/login") && (!r.cookie || !r.csrf || r.method == "POST" && !uuid.MatchString(r.idempotency)) {
			t.Errorf("missing cookie/CSRF/UUID: %s", r.path)
		}
		seen[r.path] = true
	}
	for _, path := range []string{"CSP shell", "/client/api/v1/login", "/client/api/v1/hosts", "/client/api/v1/hosts/webtest/disconnect", "/client/api/v1/hosts/webtest/connect", "/client/api/v1/settings"} {
		if !seen[path] {
			t.Errorf("missing actual HTTP observation: %s", path)
		}
	}
	t.Log("verified mobile geometry, real scrolling/jump, native dialog, drawer keyboard/pointer controls, private draft retention and immutable fake backend; no prompts submitted")
	t.Log("LIMITATIONS: desktop Firefox at mobile CSS viewport, not touch-device/virtual-keyboard emulation; no injected streaming update; runtime/CSP instrumentation starts after navigation, as in existing driver")
}
