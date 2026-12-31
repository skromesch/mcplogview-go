package oidc

import (
	"context"
	"errors"
	"io"
	"net"
	"net/url"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/skromesch/mcplogview-go/internal/hub/oidctest"
	"github.com/skromesch/mcplogview-go/internal/hub/settings"
	"github.com/skromesch/mcplogview-go/internal/hub/store"
)

const publicURL = "https://logs.example"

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
func (l *testLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.text.String()
}

type fixture struct {
	*Client
	idp *oidctest.Provider
	log *testLog
	now time.Time
}

func newFixture(t *testing.T, kind string, change ...func(*settings.Provider)) *fixture {
	f := &fixture{idp: oidctest.New(t), log: &testLog{}, now: time.Date(2026, 1, 10, 12, 0, 0, 0, time.UTC)}
	ps := f.idp.Settings("acme", kind)
	for _, c := range change {
		c(&ps)
	}
	f.Client = New([]settings.Provider{ps}, publicURL)
	f.Client.Log = f.log
	f.Client.Now = func() time.Time { return f.now }
	f.idp.Now = f.Client.Now
	return f
}

func (f *fixture) start(t *testing.T) (url.Values, Attempt) {
	t.Helper()
	u, a, err := f.Start("acme")
	if err != nil {
		t.Fatal(err)
	}
	return f.idp.SignIn(t, u).Query(), a
}

func (f *fixture) login(t *testing.T) (store.User, error) {
	t.Helper()
	q, a := f.start(t)
	return f.Finish(context.Background(), a, q)
}

func TestStart(t *testing.T) {
	f := newFixture(t, "generic")
	raw, a, err := f.Start("acme")
	if err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(raw)
	q := u.Query()
	if q.Get("state") != a.State || q.Get("nonce") != a.Nonce || q.Get("code_challenge_method") != "S256" ||
		q.Get("code_challenge") == "" || q.Get("code_challenge") == a.Verifier || strings.Contains(raw, a.Verifier) {
		t.Errorf("authorization url %s", raw)
	}
	if q.Get("redirect_uri") != publicURL+"/auth/acme/callback" {
		t.Errorf("redirect_uri %s", q.Get("redirect_uri"))
	}
	if a.Provider != "acme" || !a.Expiry.Equal(f.now.Add(10*time.Minute)) {
		t.Errorf("attempt %s %v", a.Provider, a.Expiry)
	}
	_, b, _ := f.Start("acme")
	if a.State == b.State || a.Nonce == b.Nonce || a.Verifier == b.Verifier || len(a.State) < 32 || len(a.Nonce) < 32 {
		t.Error("the secrets of two attempts must differ and be long")
	}
	if _, _, err := f.Start("globex"); !errors.Is(err, ErrUnknown) {
		t.Errorf("unknown provider: %v", err)
	}
}

func TestFinish(t *testing.T) {
	f := newFixture(t, "generic")
	f.idp.User(claims{"sub": "42", "name": "Test User", "email": "t@acme.test", "email_verified": true, "groups": []string{"ops"}})
	u, err := f.login(t)
	if err != nil {
		t.Fatal(err)
	}
	want := store.User{Provider: "acme", Issuer: f.idp.URL, Subject: "42", Name: "Test User", Email: "t@acme.test", EmailUsable: true, Groups: []string{"ops"}}
	if !reflect.DeepEqual(u, want) {
		t.Fatalf("got %+v", u)
	}
}

func TestFinishRefuses(t *testing.T) {
	for _, c := range []struct {
		name string
		want error
		prep func(f *fixture)
		call func(a *Attempt, q url.Values)
	}{
		{name: "state", want: ErrAttempt, call: func(_ *Attempt, q url.Values) { q.Set("state", "x") }},
		{name: "no state", want: ErrAttempt, call: func(_ *Attempt, q url.Values) { q.Del("state") }},
		{name: "empty attempt", want: ErrAttempt, call: func(a *Attempt, q url.Values) { *a = Attempt{Provider: "acme"}; q.Del("state") }},
		{name: "unknown provider", want: ErrUnknown, call: func(a *Attempt, _ url.Values) { a.Provider = "globex" }},
		{name: "expired attempt", want: ErrAttempt, call: func(a *Attempt, _ url.Values) { a.Expiry = a.Expiry.Add(-10 * time.Minute) }},
		{name: "verifier", want: ErrRefused, call: func(a *Attempt, _ url.Values) { a.Verifier = strings.Repeat("x", 43) }},
		{name: "nonce of another attempt", want: ErrRefused, call: func(a *Attempt, _ url.Values) { a.Nonce = "other" }},
		{name: "iss of another provider", want: ErrRefused, call: func(_ *Attempt, q url.Values) { q.Set("iss", "https://id.globex.test") }},
		{name: "no code", want: ErrRefused, call: func(_ *Attempt, q url.Values) { q.Del("code") }},
		{name: "error answer", want: ErrRefused, call: func(_ *Attempt, q url.Values) { q.Set("error", "access_denied") }},
		{name: "no nonce", want: ErrRefused, prep: func(f *fixture) { f.idp.Token = func(c claims) { delete(c, "nonce") } }},
		{name: "audience", want: ErrRefused, prep: func(f *fixture) { f.idp.Token = func(c claims) { c["aud"] = "other" } }},
		{name: "authorized party", want: ErrRefused, prep: func(f *fixture) { f.idp.Token = func(c claims) { c["azp"] = "other" } }},
		{name: "two audiences without a party", want: ErrRefused, prep: func(f *fixture) {
			f.idp.Token = func(c claims) { c["aud"] = []string{oidctest.ClientID, "other"} }
		}},
		{name: "issuer", want: ErrRefused, prep: func(f *fixture) { f.idp.Token = func(c claims) { c["iss"] = "https://id.globex.test" } }},
		{name: "expired token", want: ErrRefused, prep: func(f *fixture) { f.idp.Token = func(c claims) { c["exp"] = f.now.Add(-time.Second).Unix() } }},
		{name: "no subject", want: ErrRefused, prep: func(f *fixture) { f.idp.Token = func(c claims) { delete(c, "sub") } }},
		{name: "access token hash", want: ErrRefused, prep: func(f *fixture) { f.idp.Token = func(c claims) { c["at_hash"] = "AAAAAAAAAAAAAAAAAAAAAA" } }},
		{name: "signature", want: ErrRefused, prep: func(f *fixture) { f.idp.WrongKey = true }},
		{name: "token endpoint", want: ErrRefused, prep: func(f *fixture) { f.idp.TokenError = true }},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t, "generic")
			f.idp.User(claims{"sub": "42", "groups": []string{}})
			if c.prep != nil {
				c.prep(f)
			}
			q, a := f.start(t)
			if c.call != nil {
				c.call(&a, q)
			}
			u, err := f.Finish(context.Background(), a, q)
			if !errors.Is(err, c.want) {
				t.Fatalf("err = %v, want %v", err, c.want)
			}
			if !reflect.DeepEqual(u, store.User{}) {
				t.Errorf("a user came with the error: %+v", u)
			}
			for _, s := range []string{oidctest.Leak, oidctest.ClientSecret, q.Get("code"), a.State, a.Nonce, a.Verifier} {
				if s != "" && s != "x" && strings.Contains(err.Error(), s) {
					t.Errorf("the error has a secret or a raw answer: %v", err)
				}
			}
		})
	}
}

func TestErrorCodeIsNotEchoed(t *testing.T) {
	f := newFixture(t, "generic")
	f.idp.User(claims{"sub": "42"})
	q, a := f.start(t)
	q.Set("error", "Bearer abc\nforged line")
	if _, err := f.Finish(context.Background(), a, q); err == nil || strings.Contains(err.Error(), "forged") {
		t.Fatalf("err = %v", err)
	}
}

func TestEmail(t *testing.T) {
	trust := func(p *settings.Provider) { p.TrustEmail = true }
	for _, c := range []struct {
		name   string
		c      claims
		change func(*settings.Provider)
		email  string
		usable bool
	}{
		{"verified", claims{"email": "a@acme.test", "email_verified": true}, nil, "a@acme.test", true},
		{"unverified", claims{"email": "a@acme.test", "email_verified": false}, nil, "a@acme.test", false},
		{"no statement", claims{"email": "a@acme.test"}, nil, "a@acme.test", false},
		{"text true", claims{"email": "a@acme.test", "email_verified": "true"}, nil, "a@acme.test", false},
		{"number", claims{"email": "a@acme.test", "email_verified": 1}, nil, "a@acme.test", false},
		{"trusted", claims{"email": "a@acme.test"}, trust, "a@acme.test", true},
		{"trusted but denied", claims{"email": "a@acme.test", "email_verified": false}, trust, "a@acme.test", false},
		{"no email", claims{"email_verified": true}, trust, "", false},
		{"not text", claims{"email": []string{"a@acme.test"}, "email_verified": true}, nil, "", false},
	} {
		var change []func(*settings.Provider)
		if c.change != nil {
			change = append(change, c.change)
		}
		f := newFixture(t, "generic", change...)
		c.c["sub"], c.c["groups"] = "42", []string{}
		f.idp.User(c.c)
		u, err := f.login(t)
		if err != nil || u.Email != c.email || u.EmailUsable != c.usable {
			t.Errorf("%s: %q %v, %v", c.name, u.Email, u.EmailUsable, err)
		}
	}
}

func TestName(t *testing.T) {
	for want, c := range map[string]claims{
		"Test User": {"name": " Test\u202e User\n"},
		"tuser":     {"preferred_username": "tuser", "email": "a@acme.test"},
		"b@acme":    {"email": "b@acme"},
		"42":        {},
	} {
		f := newFixture(t, "generic")
		c["sub"], c["groups"] = "42", []string{}
		f.idp.User(c)
		if u, err := f.login(t); err != nil || u.Name != want {
			t.Errorf("name %q, want %q, %v", u.Name, want, err)
		}
	}
}

func TestGroups(t *testing.T) {
	overage := claims{"groups": "src1"}
	sources := claims{"src1": claims{"endpoint": "https://graph.invalid/users/42/getMemberObjects"}}
	for _, c := range []struct {
		name, kind  string
		token, info claims // info nil: the endpoint fails
		want        []string
		asked       int
	}{
		{"id token", "generic", claims{"groups": []string{"a", "b"}}, claims{"sub": "42", "groups": []string{"z"}}, []string{"a", "b"}, 0},
		{"one as text", "generic", claims{"groups": "a"}, nil, []string{"a"}, 0},
		{"empty list is an answer", "generic", claims{"groups": []string{}}, claims{"sub": "42", "groups": []string{"z"}}, nil, 0},
		{"no text", "generic", claims{"groups": []any{"a", 1, nil, "", "a"}}, nil, []string{"a"}, 0},
		{"userinfo", "generic", nil, claims{"sub": "42", "groups": []string{"a"}}, []string{"a"}, 1},
		{"userinfo of someone else", "generic", nil, claims{"sub": "43", "groups": []string{"a"}}, nil, 1},
		{"userinfo without sub", "generic", nil, claims{"groups": []string{"a"}}, nil, 1},
		{"userinfo fails", "generic", nil, nil, nil, 1},
		{"gitlab", "gitlab", claims{"groups_direct": []string{"g/a"}}, claims{"sub": "42", "groups": []string{"g", "g/a"}}, []string{"g/a", "g"}, 1},
		{"gitlab, all in the token", "gitlab", claims{"groups_direct": []string{"g/a"}, "groups": []string{"g"}}, nil, []string{"g/a", "g"}, 0},
		{"gitlab, userinfo of someone else", "gitlab", claims{"groups_direct": []string{"g/a"}}, claims{"sub": "43", "groups": []string{"g"}}, []string{"g/a"}, 1},
		{"groups_direct is GitLab's", "generic", claims{"groups_direct": []string{"g"}, "groups": []string{"a"}}, nil, []string{"a"}, 0},
		{"entra", "entra", claims{"groups": []string{"id-1"}}, nil, []string{"id-1"}, 0},
		{"entra without groups", "entra", nil, claims{"sub": "42", "groups": []string{"z"}}, nil, 0},
		{"entra overage", "entra", claims{"_claim_names": overage, "_claim_sources": sources}, claims{"sub": "42", "groups": []string{"z"}}, nil, 0},
		{"overage elsewhere", "generic", claims{"_claim_names": overage, "_claim_sources": sources, "groups": []string{"a"}}, claims{"sub": "42", "groups": []string{"z"}}, nil, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t, c.kind)
			tok := claims{"sub": "42", "email": "private@acme.test"}
			for k, v := range c.token {
				tok[k] = v
			}
			f.idp.User(tok)
			f.idp.UserInfo(c.info)
			u, err := f.login(t)
			if err != nil {
				t.Fatal(err)
			}
			if len(u.Groups) != len(c.want) || len(c.want) > 0 && !reflect.DeepEqual(u.Groups, c.want) {
				t.Errorf("groups %q, want %q", u.Groups, c.want)
			}
			if n := f.idp.Requests("/userinfo"); n != c.asked {
				t.Errorf("userinfo asked %d times", n)
			}
			log := f.log.String()
			if strings.Contains(c.name, "overage") != strings.Contains(log, "too many groups") {
				t.Errorf("log: %q", log)
			}
			for _, s := range []string{"private@", oidctest.Leak} {
				if strings.Contains(log, s) {
					t.Errorf("log has %q: %s", s, log)
				}
			}
		})
	}
}

func TestDiscovery(t *testing.T) {
	bad, good := oidctest.New(t), oidctest.New(t)
	bad.Down = true
	c := New([]settings.Provider{bad.Settings("acme", "generic"), good.Settings("globex", "generic")}, publicURL)
	now := time.Date(2026, 1, 10, 12, 0, 0, 0, time.UTC)
	c.Now = func() time.Time { return now }
	if bad.Requests("/.well-known/openid-configuration") != 0 {
		t.Error("discovery before first use")
	}
	for range 3 {
		_, _, err := c.Start("acme")
		if !errors.Is(err, ErrUnavailable) || strings.Contains(err.Error(), oidctest.Leak) {
			t.Fatalf("err = %v", err)
		}
	}
	if n := bad.Requests("/.well-known/openid-configuration"); n != 1 {
		t.Errorf("a failing provider was asked %d times at once", n)
	}
	if _, _, err := c.Start("globex"); err != nil {
		t.Errorf("the other provider: %v", err)
	}
	bad.Down = false
	now = now.Add(retryAfter)
	for range 2 {
		if _, _, err := c.Start("acme"); err != nil {
			t.Errorf("after recovery: %v", err)
		}
	}
	if n := bad.Requests("/.well-known/openid-configuration"); n != 2 {
		t.Errorf("discovery ran %d times", n)
	}
}

// The configured issuer counts, not what the server calls itself.
func TestDiscoveryOfAnotherIssuer(t *testing.T) {
	f := newFixture(t, "generic", func(p *settings.Provider) { p.Issuer += "/" })
	if _, _, err := f.Start("acme"); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("err = %v", err)
	}
}

func TestProviderDownAtCallback(t *testing.T) {
	f := newFixture(t, "generic")
	f.idp.User(claims{"sub": "42"})
	q, a := f.start(t)
	f.idp.Down = true
	if _, err := f.Finish(context.Background(), a, q); !errors.Is(err, ErrUnavailable) || strings.Contains(err.Error(), oidctest.Leak) {
		t.Fatalf("err = %v", err)
	}
}

// A broken answer is quoted by net/http; that text must not come through.
func TestMalformedAnswer(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			io.WriteString(c, oidctest.Leak+"\r\n\r\n")
			c.Close()
		}
	}()
	c := New([]settings.Provider{{ID: "acme", Issuer: "http://" + l.Addr().String()}}, publicURL)
	now := time.Unix(1000, 0)
	c.Now = func() time.Time { return now }
	if _, _, err := c.Start("acme"); !errors.Is(err, ErrUnavailable) || strings.Contains(err.Error(), oidctest.Leak) {
		t.Errorf("err = %v", err)
	}
	l.Close()
	now = now.Add(retryAfter)
	if _, _, err := c.Start("acme"); err == nil || !strings.Contains(err.Error(), "dial") {
		t.Errorf("a refused connection should be told: %v", err)
	}
}
