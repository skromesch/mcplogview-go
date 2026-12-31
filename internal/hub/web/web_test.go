package web

import (
	"errors"
	"html"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/skromesch/mcplogview-go/internal/hub/lang"
	"github.com/skromesch/mcplogview-go/internal/hub/oidc"
	"github.com/skromesch/mcplogview-go/internal/hub/oidctest"
	"github.com/skromesch/mcplogview-go/internal/hub/project"
	"github.com/skromesch/mcplogview-go/internal/hub/settings"
	"github.com/skromesch/mcplogview-go/internal/hub/store"
)

const (
	adminName = "root"
	adminPass = "correct horse battery"
	siteURL   = "https://logs.example"
)

type claims = map[string]any

type testLog struct {
	mu   sync.Mutex
	text strings.Builder
}

func (l *testLog) Info(m string) { l.mu.Lock(); defer l.mu.Unlock(); l.text.WriteString(m + "\n") }
func (l *testLog) Error(m string, err error) {
	l.Info(m + " | " + err.Error())
}
func (l *testLog) Close() {}
func (l *testLog) reset() { l.mu.Lock(); defer l.mu.Unlock(); l.text.Reset() }
func (l *testLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.text.String()
}

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) add(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

// site is a hub with a local admin and the providers acme and globex.
type site struct {
	*Handler
	st           *store.Store
	log          *testLog
	clk          *clock
	acme, globex *oidctest.Provider
	gitRoot      string // of the repositories of privateGit
}

func newSite(t *testing.T, change ...func(*settings.Settings)) *site {
	t.Helper()
	s := &site{log: &testLog{}, clk: &clock{t: time.Date(2026, 1, 10, 12, 0, 0, 0, time.UTC)}, acme: oidctest.New(t), globex: oidctest.New(t)}
	s.acme.Now, s.globex.Now = s.clk.now, s.clk.now
	set := settings.Settings{DataDir: t.TempDir(), PublicURL: siteURL, AdminUser: adminName, AdminPassword: adminPass,
		Providers: []settings.Provider{s.acme.Settings("acme", "generic"), s.globex.Settings("globex", "generic")}}
	for _, c := range change {
		c(&set)
	}
	var err error
	if s.st, err = store.Open(filepath.Join(set.DataDir, "hub.db"), s.clk.now); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.st.Close() })
	m := project.NewManager(set.DataDir, s.st, s.log)
	t.Cleanup(m.Close)
	c := oidc.New(set.Providers, set.PublicURL)
	c.Now, c.Log = s.clk.now, s.log
	s.Handler = New(Deps{Settings: set, Store: s.st, Manager: m, OIDC: c, Log: s.log, Now: s.clk.now})
	return s
}

// restart serves the same store with changed settings.
func (s *site) restart(change func(*settings.Settings)) *site {
	n := *s
	d := s.d
	d.Settings.Providers = slices.Clone(d.Settings.Providers)
	change(&d.Settings)
	n.log = &testLog{}
	d.Log = n.log
	d.OIDC = oidc.New(d.Settings.Providers, d.Settings.PublicURL)
	d.OIDC.Now, d.OIDC.Log = s.clk.now, n.log
	n.Handler = New(d)
	return &n
}

// browser keeps cookies like a browser, by name and path.
type browser struct {
	t       *testing.T
	h       http.Handler
	addr    string
	cookies map[string]*http.Cookie
	header  http.Header
}

func (s *site) browser(t *testing.T) *browser {
	return &browser{t: t, h: s.Handler, addr: "192.0.2.1:1000", cookies: map[string]*http.Cookie{languageCookie: {Name: languageCookie, Value: "hu", Path: "/"}}, header: http.Header{}}
}

func (b *browser) do(method, target string, form url.Values) *httptest.ResponseRecorder {
	b.t.Helper()
	r := httptest.NewRequest(method, target, strings.NewReader(form.Encode()))
	if form != nil {
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	for k, v := range b.header {
		r.Header[k] = v
	}
	r.RemoteAddr = b.addr
	for _, c := range b.cookies {
		if strings.HasPrefix(r.URL.Path, c.Path) {
			r.AddCookie(&http.Cookie{Name: c.Name, Value: c.Value})
		}
	}
	w := httptest.NewRecorder()
	b.h.ServeHTTP(w, r)
	for _, c := range w.Result().Cookies() {
		if c.MaxAge < 0 {
			delete(b.cookies, c.Name)
		} else {
			b.cookies[c.Name] = c
		}
	}
	checkHeaders(b.t, target, w)
	noMarks(b.t, target, w.Body.String())
	return w
}

// noMarks finds texts of the package lang whose language was not picked.
func noMarks(t *testing.T, where, text string) {
	t.Helper()
	if strings.ContainsAny(text, lang.T("", "")) {
		t.Errorf("%s: a text has both languages: %q", where, text)
	}
}

func (b *browser) get(target string) *httptest.ResponseRecorder {
	b.t.Helper()
	return b.do("GET", target, nil)
}

func (b *browser) session() string {
	if c := b.cookies["hub_session"]; c != nil {
		return c.Value
	}
	return ""
}

func checkHeaders(t *testing.T, target string, w *httptest.ResponseRecorder) {
	t.Helper()
	cache := "no-store"
	if strings.HasPrefix(target, "/static/") && w.Code < 400 {
		cache = w.Header().Get("Cache-Control") // see TestStaticFiles
	}
	for k, v := range map[string]string{
		"Content-Security-Policy": "default-src 'self'; frame-ancestors 'none'; form-action 'self'",
		"X-Content-Type-Options":  "nosniff", "Referrer-Policy": "no-referrer", "Cache-Control": cache,
	} {
		if got := w.Header().Get(k); got != v {
			t.Errorf("%s: %s = %q", target, k, got)
		}
	}
}

func code(t *testing.T, w *httptest.ResponseRecorder, want int) {
	t.Helper()
	if w.Code != want {
		t.Fatalf("status %d, want %d; Location %q; body %s", w.Code, want, w.Header().Get("Location"), w.Body)
	}
}

func redirect(t *testing.T, w *httptest.ResponseRecorder, to string) {
	t.Helper()
	code(t, w, http.StatusSeeOther)
	if got := w.Header().Get("Location"); got != to {
		t.Fatalf("redirected to %q, want %q", got, to)
	}
}

func has(t *testing.T, w *httptest.ResponseRecorder, texts ...string) {
	t.Helper()
	for _, s := range texts {
		if !strings.Contains(html.UnescapeString(w.Body.String()), s) {
			t.Errorf("the page lacks %q: %s", s, w.Body)
		}
	}
}

var csrfField = regexp.MustCompile(`name="csrf" value="([^"]+)"`)

func csrfOf(t *testing.T, w *httptest.ResponseRecorder) string {
	t.Helper()
	m := csrfField.FindStringSubmatch(w.Body.String())
	if m == nil {
		t.Fatalf("no csrf field: %s", w.Body)
	}
	return html.UnescapeString(m[1])
}

func (s *site) audit(t *testing.T) []store.AuditRow {
	t.Helper()
	rows, _, err := s.st.AuditLog("", 500, 0)
	if err != nil {
		t.Fatal(err)
	}
	return rows
}

func TestRouteTable(t *testing.T) {
	s := newSite(t)
	if len(s.routes) == 0 {
		t.Fatal("no routes")
	}
	var public []string
	for _, r := range s.routes {
		if r.handler == nil || r.level < levelPublic || r.level > levelSystem {
			t.Errorf("%s %s: level %d", r.method, r.pattern, r.level)
		}
		if r.level == levelPublic {
			public = append(public, r.method+" "+r.pattern)
			continue
		}
		method := r.method
		w := s.browser(t).do(method, strings.ReplaceAll(r.pattern, "{$}", ""), nil)
		if method == "GET" && w.Code != http.StatusSeeOther || method != "GET" && w.Code != http.StatusUnauthorized {
			t.Errorf("%s %s without a session: %d", method, r.pattern, w.Code)
		}
	}
	// Every addition here needs a reason why it has no check.
	if want := []string{"GET /healthz", "GET /static/{file...}", "GET /login", "POST /login", "POST /language",
		"GET /auth/{provider}/start", "GET /auth/{provider}/callback", " /"}; !slices.Equal(public, want) {
		t.Errorf("public routes %q, want %q", public, want)
	}
}

func TestOrigin(t *testing.T) {
	s := newSite(t)
	for origin, want := range map[string]int{"": 303, "null": 303, siteURL: 303, "https://evil.test": 403,
		"http://logs.example": 403, "https://logs.example:444": 403, "https://logs.example.evil.test": 403} {
		b := s.browser(t)
		b.adminLogin(adminPass)
		token := csrfOf(t, b.get("/"))
		if origin != "" {
			b.header.Set("Origin", origin)
		}
		if w := b.do("POST", "/logout", url.Values{"csrf": {token}}); w.Code != want {
			t.Errorf("logout from %q: %d, want %d", origin, w.Code, want)
		}
		b.cookies = map[string]*http.Cookie{}
		if w := b.localLogin(adminName, adminPass, ""); w.Code != want {
			t.Errorf("login from %q: %d, want %d", origin, w.Code, want)
		}
	}
}

func TestRouteWithoutLevelPanics(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("a route without an access level was accepted")
		}
	}()
	(&Handler{}).guard(route{method: "GET", pattern: "/x", handler: func(http.ResponseWriter, *http.Request) {}})
}

func TestPublicPages(t *testing.T) {
	s := newSite(t)
	b := s.browser(t)
	if w := b.get("/healthz"); w.Code != 200 || w.Body.String() != "ok" {
		t.Errorf("healthz: %d %q", w.Code, w.Body)
	}
	w := b.get("/login")
	code(t, w, 200)
	has(t, w, `lang="hu"`, `href="/auth/acme/start"`, `href="/auth/globex/start"`, `name="password"`)
	checkPage(t, "/login", w)
	if body := w.Body.String(); regexp.MustCompile(`https?://`).MatchString(body) {
		t.Errorf("external content: %s", body)
	}
	css := b.get("/static/app.css")
	if css.Code != 200 || !strings.HasPrefix(css.Header().Get("Content-Type"), "text/css") {
		t.Errorf("css: %d %s", css.Code, css.Header())
	}
	want := b.get("/nothing").Body.String()
	for _, p := range []string{"/p/shop/mcp", "/static/", "/auth/acme", "/auth/unknown/start", "/auth/unknown/callback?code=1&state=2", "/login/x"} {
		if w := b.get(p); w.Code != 404 || w.Body.String() != want {
			t.Errorf("%s: %d", p, w.Code)
		}
	}
	code(t, b.do("DELETE", "/login", nil), 404)
	code(t, b.do("POST", "/nothing", nil), 404)
}

func TestInvalidSession(t *testing.T) {
	s := newSite(t)
	b := s.browser(t)
	redirect(t, b.get("/"), "/login")
	b.adminLogin(adminPass)
	code(t, b.get("/"), 200)
	s.clk.add(12*time.Hour + time.Second)
	redirect(t, b.get("/?a=b&c=d"), "/login?next=%2F%3Fa%3Db%26c%3Dd")
	b = s.browser(t)
	b.adminLogin(adminPass)
	s.clk.add(13 * time.Hour)
	code(t, b.do("POST", "/logout", url.Values{}), 401)
}

func TestCSRF(t *testing.T) {
	s := newSite(t)
	b := s.browser(t)
	b.adminLogin(adminPass)
	token := csrfOf(t, b.get("/"))
	code(t, b.do("POST", "/logout", url.Values{}), 403)
	code(t, b.do("POST", "/logout", url.Values{"csrf": {"x"}}), 403)
	code(t, b.do("POST", "/logout?csrf="+url.QueryEscape(token), url.Values{}), 403)
	code(t, b.do("POST", "/logout", url.Values{"csrf": {token}, "x": {strings.Repeat("a", 2<<20)}}), 413)
	b.header.Set("Sec-Fetch-Site", "cross-site")
	code(t, b.do("POST", "/logout", url.Values{"csrf": {token}}), 403)
	b.header.Set("Sec-Fetch-Site", "same-origin")
	code(t, b.get("/"), 200)

	id := b.session()
	redirect(t, b.do("POST", "/logout", url.Values{"csrf": {token}}), "/login")
	if b.session() != "" {
		t.Error("the cookie stayed")
	}
	if _, _, err := s.st.Session(id); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("the session stayed: %v", err)
	}

	// Scripts of later pages send the value in a header.
	b = s.browser(t)
	b.adminLogin(adminPass)
	b.header.Set("X-CSRF-Token", csrfOf(t, b.get("/")))
	redirect(t, b.do("POST", "/logout", nil), "/login")
}

func TestStoreFailure(t *testing.T) {
	s := newSite(t)
	b := s.browser(t)
	b.adminLogin(adminPass)
	s.st.Close()
	w := b.get("/")
	code(t, w, 500)
	if strings.Contains(w.Body.String(), "sql") || strings.Contains(w.Body.String(), "database") {
		t.Errorf("internal error on the page: %s", w.Body)
	}
	if !strings.Contains(s.log.String(), "session") {
		t.Errorf("log: %s", s.log)
	}
}

func TestPanicGivesErrorPage(t *testing.T) {
	s := newSite(t)
	s.mux.HandleFunc("GET /panic", func(http.ResponseWriter, *http.Request) { panic("secret-detail") })
	w := s.browser(t).get("/panic")
	code(t, w, 500)
	if strings.Contains(w.Body.String()+s.log.String(), "secret-detail") || !strings.Contains(s.log.String(), "panic") {
		t.Errorf("page %s log %s", w.Body, s.log)
	}
}

func TestStartWarnings(t *testing.T) {
	const warning = "no enabled system administrator"
	none := func(s *settings.Settings) { s.AdminUser, s.AdminPassword = "", "" }
	if s := newSite(t); strings.Contains(s.log.String(), warning) {
		t.Error("warning with a local admin")
	}
	s := newSite(t, none)
	if !strings.Contains(s.log.String(), warning) {
		t.Error("no warning")
	}
	u, err := s.st.UpsertLogin(store.User{Provider: "acme", Issuer: s.acme.URL, Subject: "1"})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.st.SetSysAdmin(u.ID, true); err != nil {
		t.Fatal(err)
	}
	if n := s.restart(func(*settings.Settings) {}); n.log.String() != "" {
		t.Errorf("log with a system administrator: %s", n.log)
	}
	// An administrator who cannot sign in any more does not count.
	for name, change := range providerChanges {
		if n := s.restart(change); !strings.Contains(n.log.String(), warning) {
			t.Errorf("%s: no warning", name)
		}
	}
}

var providerChanges = map[string]func(*settings.Settings){
	"removed":    func(s *settings.Settings) { s.Providers = s.Providers[1:] },
	"re-pointed": func(s *settings.Settings) { s.Providers[0].Issuer = "https://id.other.test" },
	"renamed":    func(s *settings.Settings) { s.Providers[0].ID = "acme2" },
}

func TestSessionNeedsItsProvider(t *testing.T) {
	s := newSite(t)
	s.acme.User(claims{"sub": "42"})
	b := s.browser(t)
	redirect(t, b.get(b.callback("acme", s.acme, "")), "/")
	u, _, _ := s.st.Session(b.session())
	if err := s.st.SetSysAdmin(u.ID, true); err != nil {
		t.Fatal(err)
	}
	try := func(change func(*settings.Settings)) int {
		c := s.restart(change).browser(t)
		c.cookies["hub_session"] = b.cookies["hub_session"]
		return c.get("/").Code
	}
	if got := try(func(*settings.Settings) {}); got != 200 {
		t.Errorf("unchanged: %d", got)
	}
	for name, change := range providerChanges {
		if got := try(change); got != 303 {
			t.Errorf("%s: %d", name, got)
		}
	}
}

func TestLocalPasswordChangeEndsSessions(t *testing.T) {
	s := newSite(t)
	b := s.browser(t)
	b.adminLogin(adminPass)
	b.h = s.restart(func(*settings.Settings) {}).Handler
	code(t, b.get("/"), 200)
	b.h = s.restart(func(s *settings.Settings) { s.AdminPassword += "!" }).Handler
	redirect(t, b.get("/"), "/login")
	b.adminLogin(adminPass + "!")
}

func TestClientAddr(t *testing.T) {
	h := &Handler{d: Deps{Settings: settings.Settings{TrustedProxies: []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8"), netip.MustParsePrefix("fd00::/8")}}}}
	for _, c := range []struct {
		peer string
		xff  []string
		want string
	}{
		{"192.0.2.1:1", nil, "192.0.2.1"},
		{"192.0.2.1:1", []string{"198.51.100.7"}, "192.0.2.1"},
		{"10.0.0.5:1", []string{"198.51.100.7"}, "198.51.100.7"},
		{"[::ffff:10.0.0.5]:1", []string{"198.51.100.7"}, "198.51.100.7"},
		{"10.0.0.5:1", []string{"203.0.113.9, 198.51.100.7, 10.0.0.6"}, "198.51.100.7"},
		{"10.0.0.5:1", []string{"203.0.113.9", "198.51.100.7"}, "198.51.100.7"},
		{"10.0.0.5:1", []string{"198.51.100.7:4711"}, "198.51.100.7"},
		{"10.0.0.5:1", []string{"203.0.113.9, junk"}, "10.0.0.5"},
		{"10.0.0.5:1", []string{"203.0.113.9, junk, 10.0.0.6"}, "10.0.0.5"},
		{"10.0.0.5:1", []string{"10.0.0.7"}, "10.0.0.5"},
		{"10.0.0.5:1", []string{"10.0.0.8, 10.0.0.7"}, "10.0.0.5"},
		{"10.0.0.5:1", nil, "10.0.0.5"},
		{"[fd00::1]:1", []string{"[2001:db8::1]:5"}, "2001:db8::1"},
	} {
		r := httptest.NewRequest("GET", "/", nil)
		r.RemoteAddr = c.peer
		r.Header["X-Forwarded-For"] = c.xff
		if got := h.clientAddr(r).String(); got != c.want {
			t.Errorf("%s %q: %s, want %s", c.peer, c.xff, got, c.want)
		}
	}
}
