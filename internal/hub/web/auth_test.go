package web

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/skromesch/mcplogview-go/internal/buildinfo"
	"github.com/skromesch/mcplogview-go/internal/hub/oidctest"
	"github.com/skromesch/mcplogview-go/internal/hub/settings"
	"github.com/skromesch/mcplogview-go/internal/hub/store"
)

func (b *browser) localLogin(user, pass, next string) *httptest.ResponseRecorder {
	b.t.Helper()
	page := b.get("/login")
	if page.Code != 200 {
		b.t.Fatalf("login page: %d", page.Code)
	}
	return b.do("POST", "/login", url.Values{"csrf": {csrfOf(b.t, page)}, "user": {user}, "password": {pass}, "next": {next}})
}

func (b *browser) adminLogin(pass string) {
	b.t.Helper()
	redirect(b.t, b.localLogin(adminName, pass, ""), "/")
}

// callback runs a sign-in up to the provider's redirect.
func (b *browser) callback(id string, p *oidctest.Provider, query string) string {
	b.t.Helper()
	w := b.get("/auth/" + id + "/start" + query)
	code(b.t, w, http.StatusSeeOther)
	return p.SignIn(b.t, w.Header().Get("Location")).RequestURI()
}

func TestCompanySignIn(t *testing.T) {
	s := newSite(t)
	s.acme.User(claims{"sub": "42", "name": "Test <User>", "email": "t@acme.test", "email_verified": true, "groups": []string{"ops"}})
	b := s.browser(t)
	cb := b.callback("acme", s.acme, "?next=/%3Fx=1")
	a := b.cookies["hub_attempt"]
	if a == nil || !a.HttpOnly || !a.Secure || a.SameSite != http.SameSiteLaxMode || a.Path != "/auth/" || a.MaxAge != 600 {
		t.Fatalf("attempt cookie %+v", a)
	}
	redirect(t, b.get(cb), "/?x=1")
	if b.cookies["hub_attempt"] != nil {
		t.Error("the attempt cookie stayed")
	}
	c := b.cookies["hub_session"]
	if c == nil || !c.HttpOnly || !c.Secure || c.SameSite != http.SameSiteLaxMode || c.Path != "/" || c.MaxAge != 12*3600 || c.Domain != "" {
		t.Fatalf("session cookie %+v", c)
	}
	u, _, err := s.st.Session(c.Value)
	if err != nil || u.Provider != "acme" || u.Subject != "42" || !u.EmailUsable || !reflect.DeepEqual(u.Groups, []string{"ops"}) {
		t.Fatalf("%+v %v", u, err)
	}
	has(t, b.get("/"), "Test <User>")
	rows := s.audit(t)
	if len(rows) != 1 || rows[0].Action != "login" || rows[0].Result != "ok" || rows[0].User != u.ID {
		t.Errorf("audit %+v", rows)
	}

	// The next sign-in replaces the session of this browser and the groups.
	s.acme.User(claims{"sub": "42"})
	s.acme.UserInfo(nil)
	redirect(t, b.get(b.callback("acme", s.acme, "")), "/")
	if b.session() == c.Value {
		t.Error("the session id stayed")
	}
	if _, _, err := s.st.Session(c.Value); err == nil {
		t.Error("the old session lives")
	}
	if u, _, _ := s.st.Session(b.session()); len(u.Groups) != 0 {
		t.Errorf("old groups %q", u.Groups)
	}
}

func TestPlainHTTPCookies(t *testing.T) {
	s := newSite(t, func(s *settings.Settings) { s.PublicURL = "http://localhost:8080" })
	b := s.browser(t)
	b.adminLogin(adminPass)
	if b.cookies["hub_session"].Secure {
		t.Error("Secure on http would lose the cookie")
	}
}

func TestCallbackReplay(t *testing.T) {
	refused := func(t *testing.T, b *browser, w *httptest.ResponseRecorder) {
		t.Helper()
		code(t, w, 400)
		has(t, w, "Új belépés")
		if b.session() != "" {
			t.Error("a session was made")
		}
	}
	setup := func(t *testing.T) (*site, *browser, string) {
		s := newSite(t)
		s.acme.User(claims{"sub": "42"})
		b := s.browser(t)
		return s, b, b.callback("acme", s.acme, "")
	}
	t.Run("twice", func(t *testing.T) {
		_, b, cb := setup(t)
		attempt := b.cookies["hub_attempt"]
		redirect(t, b.get(cb), "/")
		delete(b.cookies, "hub_session")
		refused(t, b, b.get(cb))
		b.cookies["hub_attempt"] = attempt
		refused(t, b, b.get(cb))
	})
	t.Run("without the cookie", func(t *testing.T) {
		s, _, cb := setup(t)
		other := s.browser(t)
		refused(t, other, other.get(cb))
	})
	t.Run("with a forged cookie", func(t *testing.T) {
		_, b, cb := setup(t)
		v := []byte(b.cookies["hub_attempt"].Value)
		v[20] ^= 1
		b.cookies["hub_attempt"].Value = string(v)
		refused(t, b, b.get(cb))
	})
	t.Run("after 10 minutes", func(t *testing.T) {
		s, b, cb := setup(t)
		s.clk.add(10 * time.Minute)
		refused(t, b, b.get(cb))
	})
	t.Run("in parallel", func(t *testing.T) {
		s, b, cb := setup(t)
		var wg sync.WaitGroup
		var mu sync.Mutex
		n := map[int]int{}
		for range 8 {
			c := s.browser(t)
			c.cookies["hub_attempt"] = b.cookies["hub_attempt"]
			wg.Go(func() {
				w := c.get(cb)
				mu.Lock()
				n[w.Code]++
				mu.Unlock()
			})
		}
		wg.Wait()
		if n[303] != 1 || n[400] != 7 || s.acme.Requests("/token") != 1 {
			t.Errorf("answers %v, token requests %d", n, s.acme.Requests("/token"))
		}
	})
	t.Run("a wrong state does not use up the attempt", func(t *testing.T) {
		_, b, cb := setup(t)
		refused(t, b, b.get("/auth/acme/callback?code=x&state=y"))
		redirect(t, b.get(cb), "/")
	})
	t.Run("at another provider", func(t *testing.T) {
		s, b, cb := setup(t)
		refused(t, b, b.get(strings.Replace(cb, "/acme/", "/globex/", 1)))
		if s.globex.Requests("/token") != 0 {
			t.Error("the code went to the other provider")
		}
	})
}

func TestUsedList(t *testing.T) {
	now := time.Unix(1000, 0)
	a, b := netip.MustParsePrefix("192.0.2.1/32"), netip.MustParsePrefix("192.0.2.2/32")
	c, d := netip.MustParsePrefix("192.0.2.3/32"), netip.MustParsePrefix("192.0.2.4/32")
	u := usedList{max: 3, perNet: 2}
	end := now.Add(time.Minute)
	for i, x := range []struct {
		state string
		net   netip.Prefix
		want  bool
	}{{"1", a, true}, {"1", a, false}, {"1", b, false}, {"2", a, true}, {"3", a, false}, {"3", b, true}, {"4", c, false}} {
		if got := u.claim(x.state, x.net, end, now); got != x.want {
			t.Errorf("step %d: %v", i, got)
		}
	}
	// Expired entries free both limits.
	later := now.Add(2 * time.Minute)
	for _, x := range []struct {
		state string
		net   netip.Prefix
	}{{"5", a}, {"6", a}, {"7", d}} {
		if !u.claim(x.state, x.net, later.Add(time.Minute), later) {
			t.Errorf("%s: expired entries still count", x.state)
		}
	}
	if len(u.nets) != 2 {
		t.Errorf("counts are left over: %v", u.nets)
	}
}

func TestFloodOfOneNetwork(t *testing.T) {
	s := newSite(t)
	s.used.perNet = 20
	s.acme.User(claims{"sub": "42"})
	bad := s.browser(t)
	flood := func() {
		for i := range 60 {
			bad.addr = fmt.Sprintf("[2001:db8::%x]:1", i+1)
			w := bad.get("/auth/acme/start")
			u, _ := url.Parse(w.Header().Get("Location"))
			code(t, bad.get("/auth/acme/callback?error=x&state="+u.Query().Get("state")), 400)
			delete(bad.cookies, "hub_attempt")
			code(t, bad.get("/auth/acme/callback?code=x&state=y"), 400)
			bad.localLogin(fmt.Sprint("name", i), "x", "")
			bad.localLogin("nobody", "x", "")
			bad.localLogin(adminName, "x", "")
		}
	}
	flood()
	first := s.audit(t)
	if len(first) > 15 {
		t.Errorf("%d audit rows", len(first))
	}
	good := s.browser(t)
	redirect(t, good.get(good.callback("acme", s.acme, "")), "/")

	// The next row after the window tells how many were left out.
	s.clk.add(16 * time.Minute)
	good.adminLogout()
	good.adminLogin(adminPass)
	text := fmt.Sprint(s.audit(t))
	if !strings.Contains(text, "reason=no such attempt repeated=") || !strings.Contains(text, "2001:db8::/64") {
		t.Errorf("no count in %s", text)
	}
	if n := len(s.audit(t)); n > 2*15 {
		t.Errorf("%d audit rows with the counts", n)
	}
}

func (b *browser) adminLogout() { delete(b.cookies, "hub_session") }

func TestRefusalLogIsBounded(t *testing.T) {
	l := refusalLog{max: 3}
	now := time.Unix(1000, 0)
	rows := 0
	for i := range 100 {
		net := netip.PrefixFrom(netip.AddrFrom4([4]byte{192, 0, 2, byte(i)}), 32)
		if l.first(refusal{net: net, reason: "locked"}, now) {
			rows++
		}
	}
	if len(l.open) > 4 || rows != 4 {
		t.Errorf("%d entries, %d rows", len(l.open), rows)
	}
	if got := l.over(now.Add(refusalWindow)); len(got) != 1 || got[0].left != 96 || len(l.open) != 0 {
		t.Errorf("over: %+v", got)
	}
}

// Two customers may use the same issuer, each with a client of its own.
func TestTwoProvidersOfOneIssuer(t *testing.T) {
	s := newSite(t)
	s = s.restart(func(x *settings.Settings) { x.Providers[1].Issuer = s.acme.URL })
	s.acme.User(claims{"sub": "42"})
	b := s.browser(t)
	cb := b.callback("acme", s.acme, "")
	before := s.acme.Requests("/token")
	code(t, b.get(strings.Replace(cb, "/acme/", "/globex/", 1)), 400)
	if s.acme.Requests("/token") != before {
		t.Error("globex redeemed the code of acme")
	}
	redirect(t, b.get(cb), "/")
	one, _, _ := s.st.Session(b.session())
	redirect(t, b.get(b.callback("globex", s.acme, "")), "/")
	two, _, _ := s.st.Session(b.session())
	if one.ID == two.ID || one.Provider != "acme" || two.Provider != "globex" {
		t.Errorf("%+v and %+v", one, two)
	}
}

func TestProviderFailures(t *testing.T) {
	s := newSite(t)
	s.acme.User(claims{"sub": "42"})
	b := s.browser(t)
	cb := b.callback("acme", s.acme, "")
	s.acme.TokenError = true
	w := b.get(cb)
	code(t, w, 400)
	has(t, w, "Új belépés")

	s.globex.Down = true
	w = b.get("/auth/globex/start")
	code(t, w, 502)
	has(t, w, "Új belépés")

	u, _ := url.Parse(cb)
	for _, secret := range []string{oidctest.Leak, oidctest.ClientSecret, u.Query().Get("code"), u.Query().Get("state")} {
		if strings.Contains(s.log.String()+fmt.Sprint(s.audit(t))+w.Body.String(), secret) {
			t.Errorf("%q leaked", secret)
		}
	}
	if !strings.Contains(s.log.String(), "invalid_grant") {
		t.Errorf("the log does not help: %s", s.log)
	}
	if rows := s.audit(t); len(rows) == 0 || rows[len(rows)-1].Result != "refused" {
		t.Errorf("audit %+v", rows)
	}
}

func TestDisabledUser(t *testing.T) {
	s := newSite(t)
	s.acme.User(claims{"sub": "42"})
	b := s.browser(t)
	redirect(t, b.get(b.callback("acme", s.acme, "")), "/")
	u, _, _ := s.st.Session(b.session())
	if err := s.st.SetDisabled(u.ID, true); err != nil {
		t.Fatal(err)
	}
	redirect(t, b.get("/"), "/login")
	w := b.get(b.callback("acme", s.acme, ""))
	code(t, w, 403)
	has(t, w, "letiltotta")
	if b.session() != "" {
		t.Error("a session was made")
	}
	if r := s.audit(t)[0]; r.Result != "refused" || r.User != u.ID || !strings.Contains(r.Args, "disabled") {
		t.Errorf("audit %+v", r)
	}
}

func TestLocalAdmin(t *testing.T) {
	s := newSite(t)
	b := s.browser(t)
	w := b.localLogin(adminName, "wrong-password-1", "/?q=1")
	code(t, w, 401)
	has(t, w, "Hibás felhasználónév vagy jelszó", `value="/?q=1"`)
	other := s.browser(t).localLogin("nobody", adminPass, "/?q=1")
	code(t, other, 401)
	mask := func(w *httptest.ResponseRecorder) string { return csrfField.ReplaceAllString(w.Body.String(), "") }
	if mask(w) != mask(other) {
		t.Error("a wrong name and a wrong password look different")
	}
	redirect(t, b.localLogin(adminName, adminPass, "/?q=1"), "/?q=1")
	u, _, err := s.st.Session(b.session())
	if err != nil || u.ID != store.LocalAdminID || !u.SysAdmin {
		t.Fatalf("%+v %v", u, err)
	}
	rows := s.audit(t)
	if len(rows) != 3 || rows[0].Result != "ok" || rows[1].Result != "refused" || rows[2].Result != "refused" {
		t.Fatalf("audit %+v", rows)
	}
	if text := fmt.Sprint(rows) + s.log.String(); strings.Contains(text, "wrong-password-1") || strings.Contains(text, adminPass) || strings.Contains(text, "nobody") {
		t.Errorf("typed values in the audit or log: %s", text)
	}
	// Signed in, the login page leads on.
	redirect(t, b.get("/login?next=/%3Fz=1"), "/?z=1")
}

func TestLoginFormNeedsItsValue(t *testing.T) {
	s := newSite(t)
	form := url.Values{"user": {adminName}, "password": {adminPass}}
	b := s.browser(t)
	code(t, b.do("POST", "/login", form), 403)
	b.get("/login")
	code(t, b.do("POST", "/login", form), 403)
	// The value of another browser does not fit.
	form.Set("csrf", csrfOf(t, s.browser(t).get("/login")))
	code(t, b.do("POST", "/login", form), 403)
	// Two open login pages both work.
	first := csrfOf(t, b.get("/login"))
	b.get("/login")
	form.Set("csrf", first)
	b.header.Set("Sec-Fetch-Site", "same-site")
	code(t, b.do("POST", "/login", form), 403)
	b.header.Del("Sec-Fetch-Site")
	redirect(t, b.do("POST", "/login", form), "/")
}

func TestWithoutLocalAdmin(t *testing.T) {
	s := newSite(t, func(s *settings.Settings) { s.AdminUser, s.AdminPassword = "", "" })
	b := s.browser(t)
	if w := b.get("/login"); w.Code != 200 || strings.Contains(w.Body.String(), "password") {
		t.Errorf("login page: %d %s", w.Code, w.Body)
	}
	code(t, b.do("POST", "/login", url.Values{"user": {""}, "password": {""}}), 404)
}

func TestLoginLock(t *testing.T) {
	s := newSite(t, func(s *settings.Settings) {
		s.TrustedProxies = []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")}
	})
	from := func(addr string) *browser { b := s.browser(t); b.addr = addr; return b }
	b := from("192.0.2.1:1000")
	for i := range 5 {
		// A made-up header must not give a fresh count.
		b.header.Set("X-Forwarded-For", fmt.Sprintf("198.51.100.%d", i))
		code(t, b.localLogin(adminName, "wrong-password", ""), 401)
	}
	w := b.localLogin(adminName, adminPass, "")
	code(t, w, 429)
	has(t, w, "15 perc")
	redirect(t, from("192.0.2.2:1").localLogin(adminName, adminPass, ""), "/")
	p := from("10.0.0.5:1")
	p.header.Set("X-Forwarded-For", "192.0.2.1")
	code(t, p.localLogin(adminName, adminPass, ""), 429)
	s.clk.add(15*time.Minute - time.Second)
	code(t, b.localLogin(adminName, adminPass, ""), 429)
	s.clk.add(time.Second)
	for range 4 {
		code(t, b.localLogin(adminName, "wrong-password", ""), 401)
	}
	b.adminLogin(adminPass)

	// An unknown name locks in the same way.
	n := from("192.0.2.3:1")
	for range 5 {
		code(t, n.localLogin("nobody", "x", ""), 401)
	}
	code(t, n.localLogin("nobody", "x", ""), 429)
}

func TestLoginLockParallel(t *testing.T) {
	s := newSite(t)
	var wg sync.WaitGroup
	var mu sync.Mutex
	n := map[int]int{}
	for range 20 {
		b := s.browser(t)
		wg.Go(func() {
			w := b.localLogin(adminName, "wrong-password", "")
			mu.Lock()
			n[w.Code]++
			mu.Unlock()
		})
	}
	wg.Wait()
	if n[401] != 5 || n[429] != 15 {
		t.Errorf("answers %v", n)
	}
}

func TestLockTable(t *testing.T) {
	now := time.Unix(1000, 0)
	l := lockTable{max: 3}
	never := func() bool { return false }
	try := func(name, addr string, now time.Time) loginResult {
		return l.try(name, netip.MustParseAddr(addr), now, never)
	}
	for i := range 10 {
		try(fmt.Sprint(i), "192.0.2.1", now.Add(time.Duration(i)))
	}
	if len(l.entries) > 3 {
		t.Errorf("%d entries", len(l.entries))
	}
	// One customer's IPv6 network counts as one address.
	l = lockTable{max: 3}
	for i := range 5 {
		try("root", fmt.Sprintf("2001:db8::%d", i+1), now)
	}
	if got := try("root", "2001:db8::99", now); got != loginLocked {
		t.Errorf("another address of the /64: %v", got)
	}
	if got := try("root", "2001:db8:0:1::1", now); got != loginWrong {
		t.Errorf("another /64: %v", got)
	}
	// Failures are forgotten after the lock time.
	l = lockTable{max: 3}
	for i := range 10 {
		if got := try("root", "192.0.2.1", now.Add(time.Duration(i)*lockTime)); got != loginWrong {
			t.Errorf("slow attempt %d: %v", i, got)
		}
	}
}

func TestLocalPath(t *testing.T) {
	for in, want := range map[string]string{
		"": "/", "/": "/", "/p/shop?tab=keys&x=%2F": "/p/shop?tab=keys&x=%2F",
		"//evil.test": "/", "https://evil.test": "/", "/\\evil.test": "/", "\\\\evil.test": "/", "/\t/evil.test": "/",
		"/\n/evil.test": "/", " //evil.test": "/", "javascript:alert(1)": "/", "evil.test": "/", "/a\\b": "/", "/%zz": "/",
		"/login": "/", "/login?next=/x": "/", "/logout": "/", "/auth/acme/start": "/", "/é": "/",
		"/" + strings.Repeat("a", 1100): "/",
	} {
		if got := localPath(in); got != want {
			t.Errorf("localPath(%q) = %q", in, got)
		}
	}
	s := newSite(t)
	redirect(t, s.browser(t).localLogin(adminName, adminPass, "//evil.test"), "/")
	s.acme.User(claims{"sub": "42"})
	b := s.browser(t)
	redirect(t, b.get(b.callback("acme", s.acme, "?next=https://evil.test")), "/")
}

func TestAccepts(t *testing.T) {
	s := newSite(t)
	u := store.User{ID: "x", Provider: "acme", Issuer: s.d.Settings.Providers[0].Issuer}
	if !s.Accepts(u) || !s.Accepts(store.User{ID: store.LocalAdminID}) {
		t.Error("a configured user is refused")
	}
	u.Issuer = "https://earlier.example"
	if s.Accepts(u) {
		t.Error("a user of an earlier issuer is accepted")
	}
	// The local admin could not be set up: the caller's settings still name it.
	broken := s.d
	s.st.Close()
	if New(broken).Accepts(store.User{ID: store.LocalAdminID}) {
		t.Error("the local admin is accepted although it could not be set up")
	}
}

// The company sign-in stands above the local one, and the version is on the
// pages before and after signing in.
func TestLoginOrderAndVersion(t *testing.T) {
	s := newSite(t, func(x *settings.Settings) { x.Providers[1].Kind = settings.KindGitLab })
	s.acme.User(claims{"sub": "42"})
	b := s.browser(t)
	page := b.get("/login").Body.String()
	if strings.Count(page, "<img") != 1 || !strings.Contains(page, asset("login-gitlab.svg")) {
		t.Fatal("one logo expected, that of the GitLab provider")
	}
	if w := b.get(asset("login-gitlab.svg")); w.Code != 200 || w.Header().Get("Content-Type") != "image/svg+xml" {
		t.Fatalf("logo: %d %s", w.Code, w.Header().Get("Content-Type"))
	}
	company, local := strings.Index(page, `class="choices"`), strings.Index(page, `name="password"`)
	if company < 0 || local < company {
		t.Fatalf("company sign-in at %d, local at %d", company, local)
	}
	version := "Verzió: " + buildinfo.ShortVersion()
	if n := strings.Count(page, version); n != 1 {
		t.Fatalf("version %d times on the sign-in page", n)
	}
	redirect(t, b.get(b.callback("acme", s.acme, "")), "/")
	if n := strings.Count(b.get("/").Body.String(), version); n != 1 {
		t.Fatalf("version %d times on the first page", n)
	}
}
