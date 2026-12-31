// Package mcpapi serves the projects' MCP servers over HTTP to the owners of
// personal tokens, and records every tool call in the audit log.
//
// A request passes these checks, in this order: the token (401), the role in
// the project (404, the same for a project that does not exist), the project's
// server (503), how much the user has open (429), the body: its size (413), the
// time it takes (408) and the messages in it (400). There are no sessions, so
// each request is checked anew, and one that stays open again and again.
//
// The limits per user keep one person's agents from using up the memory, the
// files and the database that all projects share.
package mcpapi

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/skromesch/mcplogview-go/internal/hub/access"
	"github.com/skromesch/mcplogview-go/internal/hub/project"
	"github.com/skromesch/mcplogview-go/internal/hub/store"
	"github.com/skromesch/mcplogview-go/internal/serverlog"
)

const (
	maxBody      = 1 << 20
	bodyWait     = 30 * time.Second // for a client to send its request
	recheckEvery = 30 * time.Second
)

type handler struct {
	st      *store.Store
	m       *project.Manager
	accepts func(store.User) bool
	log     serverlog.Logger
	mcp     http.Handler

	recheck  time.Duration
	bodyWait time.Duration
	callWait time.Duration
	calls    *callLimit
	requests *requestLimit
}

// caller is who sent a request. It reaches the audit middleware in the
// request's token info.
type caller struct {
	user  store.User
	token store.Token
	ctx   context.Context // done when the request must end
}

const callerKey = "caller" // in auth.TokenInfo.Extra

type serverKey struct{} // context key of the *mcp.Server that was checked

// New returns the handler for /p/{project}/mcp and adds the audit to all
// servers of m, so call it once per manager. accepts tells whether the sign-in
// provider of a user is still configured; tokens of others are not valid.
//
// The responses may be streams without an end, so the http.Server must have
// neither a WriteTimeout nor a ReadTimeout, which would also end them.
func New(st *store.Store, m *project.Manager, accepts func(store.User) bool, log serverlog.Logger) http.Handler {
	h := &handler{st: st, m: m, accepts: accepts, log: log, recheck: recheckEvery, bodyWait: bodyWait, callWait: callWait,
		calls: newCallLimit(maxCalls), requests: newRequestLimit(maxRequests)}
	h.mcp = mcp.NewStreamableHTTPHandler(func(r *http.Request) *mcp.Server {
		srv, _ := r.Context().Value(serverKey{}).(*mcp.Server)
		return srv
	}, &mcp.StreamableHTTPOptions{
		Stateless:           true, // required for MCP 2026-07-28
		MaxRequestBodyBytes: maxBody,
		// The SDK refuses requests that come in over loopback with another
		// host name, against web pages that reach a local server through DNS
		// rebinding. A reverse proxy on the same machine sends exactly that,
		// and such a page has no token, which no browser adds by itself. For
		// the same reason there is no check of the Origin.
		DisableLocalhostProtection: true,
	})
	m.OnServer(func(id string, srv *mcp.Server) { srv.AddReceivingMiddleware(h.middleware(id)) })
	return h
}

func (h *handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	secret := bearerToken(r)
	id := projectID(r.URL.Path)
	c, srv, status := h.admit(secret, id)
	if status != 0 {
		if status == http.StatusUnauthorized {
			w.Header().Set("WWW-Authenticate", "Bearer")
		}
		http.Error(w, strings.ToLower(http.StatusText(status)), status)
		return
	}

	if !h.requests.add(c.user.ID, 1) {
		tooMany(w)
		return
	}
	defer h.requests.remove(c.user.ID, 1)

	ctx, cancel := context.WithCancel(r.Context())
	watched := make(chan struct{})
	go func() {
		defer close(watched)
		h.watch(ctx, cancel, http.NewResponseController(w), secret, id, srv)
	}()
	defer func() { cancel(); <-watched }() // w must not be used after the return

	body, status := h.readBody(w, r)
	if status != 0 {
		http.Error(w, strings.ToLower(http.StatusText(status)), status)
		return
	}
	// The SDK runs all calls of a batch at once and keeps their results until
	// the client has taken them.
	n, err := messages(body)
	switch {
	case err != nil:
		rpcError(w, jsonrpc.CodeParseError, "malformed batch")
		return
	case n > maxBatch:
		rpcError(w, jsonrpc.CodeInvalidRequest, fmt.Sprintf("a batch can have at most %d messages", maxBatch))
		return
	case n > 1:
		if !h.requests.add(c.user.ID, n-1) {
			tooMany(w)
			return
		}
		defer h.requests.remove(c.user.ID, n-1)
	}
	c.ctx = ctx
	r = r.WithContext(context.WithValue(ctx, serverKey{}, srv))
	r.Body = io.NopCloser(bytes.NewReader(body))
	// The token was checked above, where the answers are ours: the SDK would
	// report a database failure as 500, with its text. This hands its result to
	// the MCP server. The store has decided about the expiry.
	verified := func(context.Context, string, *http.Request) (*auth.TokenInfo, error) {
		return &auth.TokenInfo{UserID: c.user.ID, Extra: map[string]any{callerKey: c}}, nil
	}
	auth.RequireBearerToken(verified, &auth.RequireBearerTokenOptions{AllowMissingExpiration: true})(h.mcp).ServeHTTP(w, r)
}

func tooMany(w http.ResponseWriter) {
	w.Header().Set("Retry-After", "5")
	http.Error(w, "too many open requests of this user", http.StatusTooManyRequests)
}

// rpcError refuses a request as a whole, so there is no id to name.
func rpcError(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusBadRequest)
	fmt.Fprintf(w, `{"jsonrpc":"2.0","id":null,"error":{"code":%d,"message":%q}}`, code, msg)
}

// admit checks a token and its owner's role in a project. The status is 0 when
// the request may go on to the server.
func (h *handler) admit(secret, id string) (*caller, *mcp.Server, int) {
	if secret == "" {
		return nil, nil, http.StatusUnauthorized
	}
	u, t, err := h.st.TokenUser(secret)
	if errors.Is(err, store.ErrNotFound) || err == nil && !h.accepts(u) {
		return nil, nil, http.StatusUnauthorized
	}
	if err != nil {
		h.log.Error("mcp: a token could not be checked", err)
		return nil, nil, http.StatusServiceUnavailable
	}
	if !store.ValidID(id) {
		return nil, nil, http.StatusNotFound
	}
	role, err := h.st.Role(u, id)
	if errors.Is(err, store.ErrNotFound) || err == nil && role < access.Reader {
		return nil, nil, http.StatusNotFound
	}
	if err != nil {
		h.log.Error("mcp: a role could not be checked", err)
		return nil, nil, http.StatusServiceUnavailable
	}
	srv, ok := h.m.Server(id)
	if !ok {
		return nil, nil, http.StatusServiceUnavailable
	}
	return &caller{user: u, token: t}, srv, 0
}

// stillAllowed is the check of a request that is being served by srv.
func (h *handler) stillAllowed(secret, id string, srv *mcp.Server) bool {
	_, now, status := h.admit(secret, id)
	return status == 0 && now == srv
}

// watch ends the request as soon as a check fails; it returns when ctx is done.
func (h *handler) watch(ctx context.Context, cancel context.CancelFunc, rc *http.ResponseController, secret, id string, srv *mcp.Server) {
	t := time.NewTicker(h.recheck)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		if !h.stillAllowed(secret, id, srv) {
			h.log.Info("mcp: project=" + id + " an open request was ended: its token, role or server is gone")
			// Nothing more goes out, also not from a write that is stuck
			// because the client does not read.
			_ = rc.SetWriteDeadline(time.Now())
			cancel()
			return
		}
	}
}

// readBody reads the request within bodyWait: the main program cannot set a
// timeout for that, and the client may be slow on purpose.
func (h *handler) readBody(w http.ResponseWriter, r *http.Request) ([]byte, int) {
	rc := http.NewResponseController(w)
	_ = rc.SetReadDeadline(time.Now().Add(h.bodyWait)) // best effort: not every ResponseWriter can
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if err == nil {
		// Otherwise it stays: net/http reads on for a while after an error.
		_ = rc.SetReadDeadline(time.Time{})
	}
	var big *http.MaxBytesError
	switch {
	case errors.As(err, &big):
		return nil, http.StatusRequestEntityTooLarge
	case errors.Is(err, os.ErrDeadlineExceeded):
		return nil, http.StatusRequestTimeout
	case err != nil:
		return nil, http.StatusBadRequest
	}
	return body, 0
}

// bearerToken returns the token of the Authorization header, the only place
// where one counts, or "".
func bearerToken(r *http.Request) string {
	f := strings.Fields(r.Header.Get("Authorization"))
	if len(f) != 2 || !strings.EqualFold(f[0], "Bearer") {
		return ""
	}
	return f[1]
}

// projectID returns what stands for {project} in the path, or "".
func projectID(path string) string {
	id, ok := strings.CutPrefix(path, "/p/")
	if !ok {
		return ""
	}
	if id, ok = strings.CutSuffix(id, "/mcp"); !ok {
		return ""
	}
	return id
}
