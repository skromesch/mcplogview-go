package plugin

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	lua "github.com/yuin/gopher-lua"

	"github.com/skromesch/mcplogview-go/internal/config"
)

const (
	// maxHTTPBody caps the body of an answer, after decompression. A larger one
	// is an error, so that a plugin never parses a part as if it were all.
	maxHTTPBody = 4 << 20
	// maxHTTPURL caps the path and the query of a request, as they are sent.
	maxHTTPURL = 8 << 10
	// maxHTTPToken caps the token; its file may have some white space around it.
	maxHTTPToken     = 8 << 10
	maxHTTPTokenFile = 2 * maxHTTPToken
	maxHTTPCAFile    = 1 << 20

	// maxHTTPDecode is how many layers of percent-encoding a path may have.
	maxHTTPDecode = 5

	httpTimeout        = 60 * time.Second
	httpConnectTimeout = 10 * time.Second
	// minEchoedToken is the length from which a token in an answer is taken for
	// the token and not for a coincidence.
	minEchoedToken = 8
)

// HTTPRequest is a checked GET request of a plugin. Segments are the parts of
// the path below the configured base, not encoded; a last empty one stands for
// a slash at the end.
type HTTPRequest struct {
	Segments []string
	Query    url.Values
}

// HTTPResponse is an answer with any status.
type HTTPResponse struct {
	Status int
	Body   string
	Type   string // Content-Type
}

// HTTPBackend answers the requests of the http capability, which has checked
// them. Calls may come in parallel.
type HTTPBackend interface {
	Get(ctx context.Context, r HTTPRequest) (HTTPResponse, error)
}

// httpCap is a plugin's http capability. All instances of the plugin share it.
type httpCap struct{ backend HTTPBackend }

// newHTTPCap uses the backend, or without one the API of cfg.
func newHTTPCap(cfg config.PluginHTTP, backend HTTPBackend) (*httpCap, error) {
	if backend == nil {
		c, err := newHTTPClient(cfg)
		if err != nil {
			return nil, err
		}
		backend = c
	}
	return &httpCap{backend}, nil
}

// close ends the connections that no request uses.
func (c *httpCap) close() {
	if b, ok := c.backend.(*httpClient); ok {
		b.transport.CloseIdleConnections()
	}
}

func (c *httpCap) install(L *lua.LState, mcp *lua.LTable) {
	t := L.NewTable()
	t.RawSetString("get", L.NewFunction(c.luaGet))
	mcp.RawSetString("http", t)
}

// luaGet implements mcp.http.get(path, query) -> {status, body, type}.
func (c *httpCap) luaGet(L *lua.LState) int {
	r, err := c.get(L)
	if err != nil {
		L.RaiseError("mcp.http.get: %s", err.Error())
		return 0
	}
	t := L.NewTable()
	t.RawSetString("status", lua.LNumber(r.Status))
	t.RawSetString("body", lua.LString(r.Body))
	t.RawSetString("type", lua.LString(r.Type))
	L.Push(t)
	return 1
}

func (c *httpCap) get(L *lua.LState) (HTTPResponse, error) {
	if L.GetTop() > 2 {
		return HTTPResponse{}, errors.New("it takes a path and a query, nothing else")
	}
	var r HTTPRequest
	var err error
	if r.Segments, err = httpPath(L.Get(1)); err != nil {
		return HTTPResponse{}, err
	}
	if r.Query, err = httpQuery(L.Get(2)); err != nil {
		return HTTPResponse{}, err
	}
	if len(encodedPath(r.Segments))+len(r.Query.Encode()) > maxHTTPURL {
		return HTTPResponse{}, errHTTPLong
	}
	res, err := c.backend.Get(callCtx(L), r)
	if err == nil && len(res.Body) > maxHTTPBody {
		err = errHTTPBody
	}
	return res, err
}

var (
	errHTTPBody = fmt.Errorf("the answer is too large (limit %d MiB)", maxHTTPBody>>20)
	errHTTPLong = fmt.Errorf("the path and the query are too long (limit %d KiB)", maxHTTPURL>>10)
)

// httpPath takes a path below the base as a text, or as an array of its
// segments, which may contain any character that is safe once it is encoded.
// It looks at the length first: no timeout of the plugin ends a check.
func httpPath(v lua.LValue) ([]string, error) {
	switch v := v.(type) {
	case lua.LString:
		path := string(v)
		if len(path) > maxHTTPURL {
			return nil, errHTTPLong
		}
		if !strings.HasPrefix(path, "/") {
			return nil, errors.New("the path must start with a slash")
		}
		if strings.ContainsAny(path, "?#") {
			return nil, errors.New("the path must not contain ? or #; the query is the second argument")
		}
		segments := strings.Split(path[1:], "/")
		for i, s := range segments {
			if s == "" && i < len(segments)-1 {
				return nil, errors.New("the path must not have an empty segment")
			}
			if err := checkPathPart(s); err != nil {
				return nil, err
			}
		}
		return segments, nil
	case *lua.LTable:
		var segments []string
		n, size := v.Len(), 0
		if n > maxHTTPURL {
			return nil, errHTTPLong
		}
		v.ForEach(func(lua.LValue, lua.LValue) { n-- })
		if n != 0 || v.Len() == 0 {
			return nil, errors.New("the path must be an array with at least one segment")
		}
		for i := 1; i <= v.Len(); i++ {
			s, ok := httpValue(v.RawGetInt(i))
			if _, isBool := v.RawGetInt(i).(lua.LBool); !ok || isBool || s == "" {
				return nil, errors.New("each segment of the path must be a text or a number, and not empty")
			}
			if size += len("/") + len(s); size > maxHTTPURL {
				return nil, errHTTPLong
			}
			if err := checkPathPart(s); err != nil {
				return nil, err
			}
			segments = append(segments, s)
		}
		return segments, nil
	}
	return nil, errors.New("the path must be a text or an array of segments")
}

// checkPathPart refuses what could lead a server out of the base. It is sent
// encoded, but servers and proxies differ in how often they decode a path, and
// some take what follows a semicolon for a parameter.
func checkPathPart(s string) error {
	for range maxHTTPDecode + 1 {
		if !utf8.ValidString(s) {
			return errors.New("the path must be valid UTF-8")
		}
		if strings.ContainsRune(s, '\\') || strings.ContainsFunc(s, unicode.IsControl) {
			return errors.New("the path must not contain a backslash or control character")
		}
		for part := range strings.SplitSeq(s, "/") {
			if part, _, _ = strings.Cut(part, ";"); part == "." || part == ".." {
				return errors.New("the path must not contain . or .. as a segment")
			}
		}
		decoded := decodePercent(s)
		if decoded == s {
			return nil
		}
		s = decoded
	}
	return errors.New("the path is percent-encoded too many times")
}

// decodePercent decodes each valid %XX and leaves the rest as it is.
func decodePercent(s string) string {
	if !strings.Contains(s, "%") {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '%' && i+2 < len(s) {
			if n, err := strconv.ParseUint(s[i+1:i+3], 16, 8); err == nil {
				b.WriteByte(byte(n))
				i += 2
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

func encodedPath(segments []string) string {
	var b strings.Builder
	for _, s := range segments {
		b.WriteString("/" + url.PathEscape(s))
	}
	return b.String()
}

func httpQuery(v lua.LValue) (url.Values, error) {
	if v == lua.LNil {
		return nil, nil
	}
	t, ok := v.(*lua.LTable)
	if !ok {
		return nil, errors.New("the query must be a table")
	}
	q := url.Values{}
	var err error
	size := 0
	t.ForEach(func(k, v lua.LValue) {
		if err != nil {
			return
		}
		name, isText := k.(lua.LString)
		value, ok := httpValue(v)
		size += len(name) + len("=") + len(value)
		switch {
		case size > maxHTTPURL:
			err = errHTTPLong
		case !isText || name == "":
			err = errors.New("the names in the query must be texts")
		case !ok:
			err = fmt.Errorf("the value of %q in the query must be a text, number or boolean", string(name))
		default:
			q.Set(string(name), value)
		}
	})
	return q, err
}

// httpValue writes a Lua value as people write it in an address.
func httpValue(v lua.LValue) (string, bool) {
	switch v := v.(type) {
	case lua.LString:
		return string(v), true
	case lua.LBool:
		return strconv.FormatBool(bool(v)), true
	case lua.LNumber:
		f := float64(v)
		return strconv.FormatFloat(f, 'f', -1, 64), !math.IsNaN(f) && !math.IsInf(f, 0)
	}
	return "", false
}

// httpClient is the real HTTPBackend: one API, with the token of the config.
type httpClient struct {
	cfg       config.PluginHTTP
	base      *url.URL
	transport *http.Transport
	timeout   time.Duration // of one request
}

func newHTTPClient(cfg config.PluginHTTP) (*httpClient, error) {
	base, err := cfg.Base()
	if err != nil {
		return nil, err
	}
	trust := &tls.Config{MinVersion: tls.VersionTLS12}
	if cfg.CAFile != "" {
		data, err := readHTTPFile(cfg, cfg.CAFile, maxHTTPCAFile)
		if err == nil {
			trust.RootCAs, err = certPool(data)
		}
		if err != nil {
			return nil, fmt.Errorf("http.caFile: %w", err)
		}
	}
	return &httpClient{cfg: cfg, base: base, timeout: httpTimeout, transport: &http.Transport{
		// Not a proxy of the environment: it would get the requests, and with
		// http:// also the token.
		Proxy:                  nil,
		DialContext:            (&net.Dialer{Timeout: httpConnectTimeout}).DialContext,
		TLSClientConfig:        trust,
		TLSHandshakeTimeout:    httpConnectTimeout,
		ForceAttemptHTTP2:      true,
		MaxIdleConnsPerHost:    16, // as many as a plugin can have instances
		IdleConnTimeout:        90 * time.Second,
		MaxResponseHeaderBytes: 64 << 10,
	}}, nil
}

func certPool(pem []byte) (*x509.CertPool, error) {
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pem) {
		return nil, errors.New("it has no PEM certificate")
	}
	return pool, nil
}

// CheckHTTPCA reports whether data can be the caFile of the http capability.
func CheckHTTPCA(data []byte) error {
	if len(data) > maxHTTPCAFile {
		return errors.New("it is too large")
	}
	_, err := certPool(data)
	return err
}

// HTTPToken returns the token in the content of a token file. The errors do not
// quote it.
func HTTPToken(data []byte) (string, error) {
	token := strings.TrimSpace(string(data))
	switch {
	case token == "":
		return "", errors.New("the token is empty")
	case len(token) > maxHTTPToken:
		return "", fmt.Errorf("the token is too long (limit %d KiB)", maxHTTPToken>>10)
	case strings.ContainsFunc(token, func(r rune) bool { return r <= ' ' || r > '~' }):
		return "", errors.New("the token has a space, control character or accented letter")
	}
	return token, nil
}

// token reads the token now, so that a new one needs no reload.
func (c *httpClient) token() (string, error) {
	if c.cfg.TokenFile == "" {
		return "", nil
	}
	data, err := readHTTPFile(c.cfg, c.cfg.TokenFile, maxHTTPTokenFile)
	if err != nil {
		if c.cfg.Folder != "" && errors.Is(err, fs.ErrNotExist) {
			return "", errors.New("the token is not set; a system administrator sets it on the page of the plugin")
		}
		return "", fmt.Errorf("the token cannot be read: %w", err)
	}
	return HTTPToken(data)
}

// Get sends the request. The transport is used without an http.Client, which
// would follow redirects.
func (c *httpClient) Get(ctx context.Context, r HTTPRequest) (HTTPResponse, error) {
	token, err := c.token()
	if err != nil {
		return HTTPResponse{}, err
	}
	u := *c.base
	u.RawPath = strings.TrimSuffix(c.base.EscapedPath(), "/") + encodedPath(r.Segments)
	if u.Path, err = url.PathUnescape(u.RawPath); err != nil {
		return HTTPResponse{}, errors.New("the path cannot be encoded")
	}
	u.RawQuery = r.Query.Encode()
	h := http.Header{"User-Agent": {"mcplogview"}}
	if token != "" {
		h.Set("Authorization", "Bearer "+token)
	}
	rctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	res, err := c.transport.RoundTrip((&http.Request{Method: http.MethodGet, URL: &u, Header: h}).WithContext(rctx))
	if err != nil {
		return HTTPResponse{}, c.explain(ctx, rctx, err)
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusSwitchingProtocols { // its body is the connection, which does not end with ctx
		return HTTPResponse{}, errors.New("the answer is not one to a plain request (status 101)")
	}
	body, err := io.ReadAll(io.LimitReader(res.Body, maxHTTPBody+1))
	if len(body) > maxHTTPBody {
		return HTTPResponse{}, errHTTPBody
	}
	if err != nil {
		return HTTPResponse{}, c.explain(ctx, rctx, err)
	}
	out := HTTPResponse{Status: res.StatusCode, Body: string(body), Type: res.Header.Get("Content-Type")}
	if len(token) >= minEchoedToken && (strings.Contains(out.Body, token) || strings.Contains(out.Type, token)) {
		return HTTPResponse{}, errors.New("the answer repeats the token, so it is withheld")
	}
	return out, nil
}

// explain makes an error for the plugin. It passes on what Go says only about
// connecting: later errors may quote the server, and so the token.
func (c *httpClient) explain(ctx, rctx context.Context, err error) error {
	why, detail := "the connection failed", false
	var (
		dns     *net.DNSError
		op      *net.OpError
		cert    *tls.CertificateVerificationError
		noTLS   tls.RecordHeaderError
		timeout net.Error
	)
	switch {
	case ctx.Err() != nil:
		why = "the call ended before the answer"
	case rctx.Err() != nil:
		why = fmt.Sprintf("no complete answer within %s", c.timeout)
	case errors.As(err, &dns):
		why, detail = "its name cannot be resolved", true
	case errors.As(err, &cert):
		why, detail = "its TLS certificate is not accepted", true
	case errors.As(err, &noTLS):
		why = "it does not answer with TLS"
	case errors.As(err, &op) && op.Op == "dial":
		why, detail = "it does not accept the connection", true
	case errors.As(err, &timeout) && timeout.Timeout():
		why = "the connection timed out"
	}
	if c.cfg.HideAddress {
		return errors.New("the API cannot be read: " + why)
	}
	if detail {
		why += " (" + err.Error() + ")"
	}
	return fmt.Errorf("%s://%s cannot be read: %s", c.base.Scheme, c.base.Host, why)
}

// readHTTPFile reads a file of the config. In cfg.Folder it follows no link,
// and its errors do not tell where that is.
func readHTTPFile(cfg config.PluginHTTP, name string, limit int64) ([]byte, error) {
	if cfg.Folder == "" {
		st, err := os.Stat(name) // opening a FIFO would block
		if err != nil {
			return nil, err
		}
		if !st.Mode().IsRegular() {
			return nil, fmt.Errorf("%s is not a regular file", name)
		}
		f, err := os.Open(name)
		if err != nil {
			return nil, err
		}
		defer f.Close()
		return readUpTo(f, limit)
	}
	data, err := readInFolder(cfg.Folder, name, limit)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil, fs.ErrNotExist
	case err != nil:
		return nil, errors.New("the file is not a regular one, is too large, or cannot be opened")
	}
	return data, nil
}

func readInFolder(folder, name string, limit int64) ([]byte, error) {
	st, err := os.Lstat(folder)
	if err != nil {
		return nil, err
	}
	if !st.IsDir() {
		return nil, errors.New("not a folder")
	}
	dir, err := os.OpenRoot(folder)
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	if now, err := dir.Stat("."); err != nil || !os.SameFile(st, now) {
		return nil, errors.New("the folder was replaced")
	}
	if st, err = dir.Lstat(name); err != nil {
		return nil, err
	}
	if !st.Mode().IsRegular() {
		return nil, errors.New("not a regular file")
	}
	f, err := dir.Open(name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if now, err := f.Stat(); err != nil || !os.SameFile(st, now) {
		return nil, errors.New("the file was replaced")
	}
	return readUpTo(f, limit)
}

func readUpTo(f *os.File, limit int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err == nil && int64(len(data)) > limit {
		err = errors.New("the file is too large")
	}
	return data, err
}
