// Package oidc signs people in through OpenID Connect: authorization code
// flow with PKCE, state and nonce.
//
// The errors are fixed texts. Those of the libraries can hold the answer of a
// provider, so they are never passed on.
package oidc

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	gooidc "github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"

	"github.com/skromesch/mcplogview-go/internal/hub/settings"
	"github.com/skromesch/mcplogview-go/internal/hub/store"
	"github.com/skromesch/mcplogview-go/internal/serverlog"
)

const (
	// AttemptLife is how long a started sign-in can be finished.
	AttemptLife = 10 * time.Minute

	// retryAfter is how long a failed discovery answers for the next ones.
	retryAfter  = 10 * time.Second
	httpTimeout = 10 * time.Second
	maxAnswer   = 1 << 20
	maxName     = 200
	maxEmail    = 320
)

var (
	ErrUnknown = errors.New("unknown provider")
	// ErrAttempt means that the answer does not belong to a live attempt.
	ErrAttempt = errors.New("no such sign-in attempt")
	// ErrRefused means that the provider or a check turned the user away.
	ErrRefused = errors.New("sign-in refused")
	// ErrUnavailable means that the provider could not be used.
	ErrUnavailable = errors.New("provider not available")
)

// Attempt is a started sign-in. It is secret: the caller keeps it bound to the
// browser that started it, unforgeable, and uses it once.
type Attempt struct {
	Provider, State, Nonce, Verifier string
	Expiry                           time.Time
}

// Client talks to the configured providers.
type Client struct {
	// Now and Log may be replaced before the first use.
	Now func() time.Time
	Log serverlog.Logger

	http      *http.Client
	providers map[string]*provider
}

type provider struct {
	settings.Provider
	callback string

	mu     sync.Mutex // held during discovery
	ready  *endpoints
	failed error
	retry  time.Time
}

type endpoints struct {
	oidc     *gooidc.Provider
	oauth    *oauth2.Config
	verifier *gooidc.IDTokenVerifier
}

// New returns a client. Providers are contacted on first use only.
func New(ps []settings.Provider, publicURL string) *Client {
	c := &Client{Now: time.Now, Log: serverlog.Noop(), providers: map[string]*provider{}}
	c.http = &http.Client{
		Timeout:   httpTimeout,
		Transport: limited{http.DefaultTransport},
		// A redirect could carry the client secret to another host.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	for _, p := range ps {
		c.providers[p.ID] = &provider{Provider: p, callback: publicURL + "/auth/" + p.ID + "/callback"}
	}
	return c
}

// limited cuts answers, which the libraries read as a whole.
type limited struct{ http.RoundTripper }

func (l limited) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := l.RoundTripper.RoundTrip(r)
	if err == nil {
		resp.Body = struct {
			io.Reader
			io.Closer
		}{io.LimitReader(resp.Body, maxAnswer), resp.Body}
	}
	return resp, err
}

// Has reports whether there is a provider with this id.
func (c *Client) Has(id string) bool { return c.providers[id] != nil }

func (c *Client) endpoints(p *provider) (*endpoints, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.ready != nil {
		return p.ready, nil
	}
	if p.failed != nil && c.Now().Before(p.retry) {
		return nil, p.failed
	}
	// Not the caller's context: the result serves later sign-ins too.
	op, err := gooidc.NewProvider(gooidc.ClientContext(context.Background(), c.http), p.Issuer)
	if err != nil {
		p.failed = fmt.Errorf("%w: discovery failed: %s", ErrUnavailable, transport(err, "the answer has an error status, a wrong format or another issuer"))
		p.retry = c.Now().Add(retryAfter)
		return nil, p.failed
	}
	p.failed = nil
	p.ready = &endpoints{
		oidc: op,
		oauth: &oauth2.Config{ClientID: p.ClientID, ClientSecret: p.ClientSecret, Endpoint: op.Endpoint(),
			RedirectURL: p.callback, Scopes: []string{gooidc.ScopeOpenID, "profile", "email"}},
		verifier: op.Verifier(&gooidc.Config{ClientID: p.ClientID, Now: c.Now}),
	}
	return p.ready, nil
}

// transport describes a network error; any other error becomes the given text.
// Only errors about the connection are quoted: one about a malformed answer
// holds a part of it.
func transport(err error, other string) string {
	var (
		u    *url.Error
		op   *net.OpError
		cert *tls.CertificateVerificationError
	)
	switch {
	case !errors.As(err, &u):
		return other
	case u.Timeout():
		return "request timed out"
	case errors.As(err, &op):
		return "request failed: " + op.Error()
	case errors.As(err, &cert):
		return "request failed: " + cert.Error()
	}
	return "request failed"
}

func random() string {
	b := make([]byte, 32)
	rand.Read(b) // never fails
	return base64.RawURLEncoding.EncodeToString(b)
}

func equal(a, b string) bool {
	return a != "" && subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

// Start begins a sign-in and returns the address to send the browser to.
func (c *Client) Start(id string) (string, Attempt, error) {
	p := c.providers[id]
	if p == nil {
		return "", Attempt{}, ErrUnknown
	}
	e, err := c.endpoints(p)
	if err != nil {
		return "", Attempt{}, err
	}
	a := Attempt{Provider: id, State: random(), Nonce: random(), Verifier: oauth2.GenerateVerifier(), Expiry: c.Now().Add(AttemptLife)}
	return e.oauth.AuthCodeURL(a.State, gooidc.Nonce(a.Nonce), oauth2.S256ChallengeOption(a.Verifier)), a, nil
}

// Finish checks the provider's answer to an attempt and returns who signed in,
// ready for store.UpsertLogin. The caller makes sure that an attempt is used
// once and only at its own provider's callback.
func (c *Client) Finish(ctx context.Context, a Attempt, q url.Values) (store.User, error) {
	p := c.providers[a.Provider]
	if p == nil {
		return store.User{}, ErrUnknown
	}
	if !c.Now().Before(a.Expiry) {
		return store.User{}, fmt.Errorf("%w: expired", ErrAttempt)
	}
	if !equal(a.State, q.Get("state")) {
		return store.User{}, fmt.Errorf("%w: wrong state", ErrAttempt)
	}
	if q.Has("iss") && q.Get("iss") != p.Issuer { // RFC 9207
		return store.User{}, fmt.Errorf("%w: the answer is from another issuer", ErrRefused)
	}
	if q.Has("error") {
		return store.User{}, fmt.Errorf("%w: the provider answered %s", ErrRefused, errorCode(q.Get("error")))
	}
	if q.Get("code") == "" {
		return store.User{}, fmt.Errorf("%w: no code", ErrRefused)
	}
	e, err := c.endpoints(p)
	if err != nil {
		return store.User{}, err
	}
	ctx = gooidc.ClientContext(ctx, c.http)
	tok, err := e.oauth.Exchange(ctx, q.Get("code"), oauth2.VerifierOption(a.Verifier))
	if err != nil {
		return store.User{}, exchangeError(err)
	}
	raw, _ := tok.Extra("id_token").(string)
	if raw == "" {
		return store.User{}, fmt.Errorf("%w: no ID token", ErrRefused)
	}
	id, err := e.verifier.Verify(ctx, raw)
	if err != nil {
		var exp *gooidc.TokenExpiredError
		if errors.As(err, &exp) {
			return store.User{}, fmt.Errorf("%w: the ID token has expired", ErrRefused)
		}
		return store.User{}, fmt.Errorf("%w: the ID token has a wrong signature, issuer, audience or time", ErrRefused)
	}
	var cl map[string]any
	switch {
	case id.Issuer != p.Issuer: // the library is lenient for one provider
		err = errors.New("wrong issuer in the ID token")
	case !equal(a.Nonce, id.Nonce):
		err = errors.New("wrong nonce")
	case id.Subject == "":
		err = errors.New("no subject")
	case id.AccessTokenHash != "" && id.VerifyAccessToken(tok.AccessToken) != nil:
		err = errors.New("the access token does not belong to the ID token")
	case id.Claims(&cl) != nil:
		err = errors.New("unreadable claims")
	case !partyOK(cl, id.Audience, p.ClientID):
		err = errors.New("the ID token was issued for another client")
	}
	if err != nil {
		return store.User{}, fmt.Errorf("%w: %v", ErrRefused, err)
	}

	u := store.User{Provider: p.ID, Issuer: p.Issuer, Subject: id.Subject}
	u.Email, u.EmailUsable = email(cl, p.TrustEmail)
	var info map[string]any
	u.Groups, info = c.groups(ctx, p, e, tok, id.Subject, cl)
	for _, n := range []string{text(cl, "name"), text(info, "name"), text(cl, "preferred_username"), u.Email, u.Subject} {
		if u.Name = display(n); u.Name != "" {
			break
		}
	}
	return u, nil
}

// partyOK checks azp: a token for several audiences must name us.
func partyOK(cl map[string]any, aud []string, clientID string) bool {
	azp, ok := cl["azp"]
	if !ok {
		return len(aud) == 1
	}
	return azp == clientID
}

// exchangeError keeps only the registered error code of an answer.
func exchangeError(err error) error {
	var re *oauth2.RetrieveError
	if errors.As(err, &re) {
		status := 0
		if re.Response != nil {
			status = re.Response.StatusCode
		}
		kind := ErrRefused
		if status >= 500 {
			kind = ErrUnavailable
		}
		return fmt.Errorf("%w: the token endpoint answered status %d, %s", kind, status, errorCode(re.ErrorCode))
	}
	return fmt.Errorf("%w: token endpoint: %s", ErrUnavailable, transport(err, "unusable answer"))
}

// errorCode returns a code of RFC 6749 or OpenID Connect as it is; anything
// else could be a text made to be logged.
func errorCode(s string) string {
	switch s {
	case "invalid_request", "invalid_client", "invalid_grant", "unauthorized_client", "unsupported_grant_type", "invalid_scope",
		"access_denied", "unsupported_response_type", "server_error", "temporarily_unavailable",
		"interaction_required", "login_required", "account_selection_required", "consent_required":
		return s
	}
	return "an unknown error code"
}

func text(cl map[string]any, name string) string {
	s, _ := cl[name].(string)
	return s
}

// email returns the address and whether rules may match it. Only the boolean
// true counts as verified. trust fills in for a missing statement; it does not
// overrule a provider that says the address is not verified.
func email(cl map[string]any, trust bool) (string, bool) {
	e := strings.TrimSpace(text(cl, "email"))
	if e == "" || len(e) > maxEmail || !utf8.ValidString(e) {
		return "", false
	}
	v, stated := cl["email_verified"]
	return e, v == true || trust && !stated
}

// groups returns the user's groups as the provider reports them now, and the
// userinfo answer if it was asked for. Whenever they cannot be told for sure
// there are none; the sign-in goes on.
func (c *Client) groups(ctx context.Context, p *provider, e *endpoints, tok *oauth2.Token, sub string, cl map[string]any) ([]string, map[string]any) {
	var out []string
	if p.Kind == settings.KindGitLab {
		out = names(out, cl["groups_direct"])
	} else if m, ok := cl["_claim_names"].(map[string]any); ok && m["groups"] != nil {
		c.Log.Info("WARNING: sign-in through " + p.ID + ": the user is in too many groups for the ID token, group rules do not match; limit the groups sent to those assigned to the application")
		return nil, nil
	}
	if v, ok := cl["groups"]; ok {
		return names(out, v), nil
	}
	if p.Kind == settings.KindEntra {
		return nil, nil // its userinfo endpoint is Microsoft Graph and has no groups
	}
	info, err := userinfo(ctx, e, tok, sub)
	if err != nil {
		c.Log.Error("sign-in through "+p.ID+": no groups from the userinfo endpoint", err)
		return out, nil
	}
	if p.Kind == settings.KindGitLab {
		out = names(out, info["groups_direct"])
	}
	return names(out, info["groups"]), info
}

func userinfo(ctx context.Context, e *endpoints, tok *oauth2.Token, sub string) (map[string]any, error) {
	info, err := e.oidc.UserInfo(ctx, oauth2.StaticTokenSource(tok))
	if err != nil {
		return nil, errors.New(transport(err, "missing, or the answer has an error status or a wrong format"))
	}
	if info.Subject != sub {
		return nil, errors.New("the answer is about another user")
	}
	var cl map[string]any
	if info.Claims(&cl) != nil {
		return nil, errors.New("unreadable claims")
	}
	return cl, nil
}

// names adds the texts in v, a list or a single text, that are not there yet.
func names(to []string, v any) []string {
	l, ok := v.([]any)
	if !ok {
		l = []any{v}
	}
	seen := map[string]bool{}
	for _, s := range to {
		seen[s] = true
	}
	for _, x := range l {
		if s, _ := x.(string); strings.TrimSpace(s) != "" && !seen[s] {
			seen[s] = true
			to = append(to, s)
		}
	}
	return slices.Clip(to)
}

// display makes a name safe to show in one line.
func display(s string) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsPrint(r) {
			return r
		}
		return -1
	}, strings.ToValidUTF8(s, ""))
	if r := []rune(s); len(r) > maxName {
		s = string(r[:maxName])
	}
	return strings.TrimSpace(s)
}
