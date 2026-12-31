// Package oidctest is a small OpenID provider for tests. It signs in whoever
// User names, without a page, and can be told to misbehave.
package oidctest

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"maps"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"testing"
	"time"

	"github.com/skromesch/mcplogview-go/internal/hub/settings"
)

const (
	ClientID     = "hub-client"
	ClientSecret = "oidctest-client-secret"
)

// Provider is a running provider.
type Provider struct {
	URL string // the issuer

	// The fields below may be changed between requests, not during one.

	Now func() time.Time
	// Token changes the claims of the ID token right before it is signed.
	Token func(claims map[string]any)
	// WrongKey signs the ID token with a key that is not published.
	WrongKey bool
	// Down makes every request fail with status 500 and a body that has Leak.
	Down bool
	// TokenError makes the token endpoint refuse with a body that has Leak.
	TokenError bool

	mu       sync.Mutex
	claims   map[string]any
	info     map[string]any
	codes    map[string]grant
	access   map[string]map[string]any
	requests map[string]int

	key, other *rsa.PrivateKey
}

// Leak is in the body of every error answer; it must not show up in a log.
const Leak = "leak-from-the-provider"

type grant struct {
	redirect, nonce, challenge string
	claims, info               map[string]any
}

var keys = sync.OnceValue(func() [2]*rsa.PrivateKey {
	var k [2]*rsa.PrivateKey
	for i := range k {
		var err error
		if k[i], err = rsa.GenerateKey(rand.Reader, 2048); err != nil {
			panic(err)
		}
	}
	return k
})

// New starts a provider that stops with the test.
func New(t testing.TB) *Provider {
	t.Helper()
	p := NewAt("")
	srv := httptest.NewServer(p.Handler())
	t.Cleanup(srv.Close)
	p.URL = srv.URL
	return p
}

// NewAt returns a provider with the given issuer, for a caller that serves its
// Handler there.
func NewAt(issuer string) *Provider {
	k := keys()
	return &Provider{URL: issuer, Now: time.Now, codes: map[string]grant{}, access: map[string]map[string]any{},
		requests: map[string]int{}, key: k[0], other: k[1]}
}

// Handler answers the requests to the provider.
func (p *Provider) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /.well-known/openid-configuration", p.discovery)
	mux.HandleFunc("GET /keys", p.jwks)
	mux.HandleFunc("GET /authorize", p.authorize)
	mux.HandleFunc("POST /token", p.token)
	mux.HandleFunc("GET /userinfo", p.userinfo)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p.mu.Lock()
		p.requests[r.URL.Path]++
		p.mu.Unlock()
		if p.Down {
			http.Error(w, Leak, http.StatusInternalServerError)
			return
		}
		mux.ServeHTTP(w, r)
	})
}

// Settings returns the settings that make a hub use this provider.
func (p *Provider) Settings(id, kind string) settings.Provider {
	return settings.Provider{ID: id, Label: id, Kind: kind, Issuer: p.URL, ClientID: ClientID, ClientSecret: ClientSecret}
}

// User sets who signs in next, as claims of the ID token. The userinfo
// endpoint then knows the subject only.
func (p *Provider) User(claims map[string]any) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.claims = maps.Clone(claims)
	p.info = map[string]any{"sub": claims["sub"]}
}

// UserInfo sets the answer of the userinfo endpoint for the next sign-in; nil
// makes it fail. Call it after User.
func (p *Provider) UserInfo(claims map[string]any) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.info = maps.Clone(claims)
}

// Requests returns how often a path was asked for.
func (p *Provider) Requests(path string) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.requests[path]
}

// SignIn follows an authorization URL like a browser whose user agrees, and
// returns the callback URL the provider redirects to.
func (p *Provider) SignIn(t testing.TB, authURL string) *url.URL {
	t.Helper()
	c := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := c.Get(authURL)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	u, err := resp.Location()
	if err != nil {
		t.Fatalf("the provider answered %s to %s", resp.Status, authURL)
	}
	return u
}

func reply(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

func b64(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

func (p *Provider) discovery(w http.ResponseWriter, _ *http.Request) {
	reply(w, map[string]any{
		"issuer": p.URL, "authorization_endpoint": p.URL + "/authorize", "token_endpoint": p.URL + "/token",
		"jwks_uri": p.URL + "/keys", "userinfo_endpoint": p.URL + "/userinfo",
		"id_token_signing_alg_values_supported": []string{"RS256"},
	})
}

func (p *Provider) jwks(w http.ResponseWriter, _ *http.Request) {
	reply(w, map[string]any{"keys": []any{map[string]any{"kty": "RSA", "alg": "RS256", "use": "sig", "kid": "k1",
		"n": b64(p.key.N.Bytes()), "e": b64(big.NewInt(int64(p.key.E)).Bytes())}}})
}

func (p *Provider) authorize(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	if q.Get("client_id") != ClientID || q.Get("response_type") != "code" || q.Get("state") == "" || q.Get("nonce") == "" ||
		q.Get("code_challenge_method") != "S256" || q.Get("code_challenge") == "" {
		http.Error(w, "bad authorization request", http.StatusBadRequest)
		return
	}
	to, err := url.Parse(q.Get("redirect_uri"))
	if err != nil {
		http.Error(w, "bad redirect_uri", http.StatusBadRequest)
		return
	}
	code := rand.Text()
	p.mu.Lock()
	p.codes[code] = grant{q.Get("redirect_uri"), q.Get("nonce"), q.Get("code_challenge"), p.claims, p.info}
	p.mu.Unlock()
	to.RawQuery = url.Values{"code": {code}, "state": {q.Get("state")}}.Encode()
	http.Redirect(w, r, to.String(), http.StatusFound)
}

func (p *Provider) token(w http.ResponseWriter, r *http.Request) {
	fail := func(code string) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"error": code, "error_description": Leak})
	}
	id, secret, basic := r.BasicAuth()
	if !basic {
		id, secret = r.PostFormValue("client_id"), r.PostFormValue("client_secret")
	}
	if id != ClientID || secret != ClientSecret {
		fail("invalid_client")
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	code := r.PostFormValue("code")
	g, ok := p.codes[code]
	delete(p.codes, code)
	sum := sha256.Sum256([]byte(r.PostFormValue("code_verifier")))
	if !ok || p.TokenError || g.redirect != r.PostFormValue("redirect_uri") || g.challenge != b64(sum[:]) {
		fail("invalid_grant")
		return
	}
	claims := map[string]any{"iss": p.URL, "aud": ClientID, "nonce": g.nonce,
		"iat": p.Now().Unix(), "exp": p.Now().Add(5 * time.Minute).Unix()}
	maps.Copy(claims, g.claims)
	if p.Token != nil {
		p.Token(claims)
	}
	access := rand.Text()
	p.access[access] = g.info
	reply(w, map[string]any{"access_token": access, "token_type": "Bearer", "expires_in": 300, "id_token": p.sign(claims)})
}

func (p *Provider) sign(claims map[string]any) string {
	body, err := json.Marshal(claims)
	if err != nil {
		panic(err)
	}
	key := p.key
	if p.WrongKey {
		key = p.other
	}
	signed := b64([]byte(`{"alg":"RS256","kid":"k1","typ":"JWT"}`)) + "." + b64(body)
	sum := sha256.Sum256([]byte(signed))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, sum[:])
	if err != nil {
		panic(err)
	}
	return signed + "." + b64(sig)
}

func (p *Provider) userinfo(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	info := p.access[trimBearer(r.Header.Get("Authorization"))]
	p.mu.Unlock()
	if info == nil {
		http.Error(w, Leak, http.StatusForbidden)
		return
	}
	reply(w, info)
}

func trimBearer(s string) string {
	if len(s) > 7 && s[:7] == "Bearer " {
		return s[7:]
	}
	return ""
}
