package plugin

import (
	"context"
	"errors"
	"fmt"
	"strings"

	lua "github.com/yuin/gopher-lua"
)

// fakeAPI is the HTTPBackend of the test runner: a Lua function of the test
// answers. Without one every request fails, so a test never contacts anything.
type fakeAPI struct {
	turn chan struct{} // held while L is in use: hooks of several instances run in parallel
	L    *lua.LState
	fn   *lua.LFunction
}

func newFakeAPI() *fakeAPI { return &fakeAPI{turn: make(chan struct{}, 1)} }

// set is called by the test itself, when no request can be running.
func (f *fakeAPI) set(L *lua.LState, fn *lua.LFunction) { f.L, f.fn = L, fn }

func (f *fakeAPI) Get(ctx context.Context, r HTTPRequest) (HTTPResponse, error) {
	if f.fn == nil {
		return HTTPResponse{}, errors.New("a test contacts no API; set an answer with test.http(function(path, query) ... end)")
	}
	select {
	case f.turn <- struct{}{}:
		defer func() { <-f.turn }()
	case <-ctx.Done():
		return HTTPResponse{}, ctx.Err()
	}
	path := ""
	for _, s := range r.Segments {
		path += "/" + strings.ReplaceAll(s, "/", "%2F")
	}
	query := f.L.NewTable()
	for k := range r.Query {
		query.RawSetString(k, lua.LString(r.Query.Get(k)))
	}
	if err := f.L.CallByParam(lua.P{Fn: f.fn, NRet: 1, Protect: true}, lua.LString(path), query); err != nil {
		var ae *lua.ApiError
		if errors.As(err, &ae) && ae.Object != nil {
			return HTTPResponse{}, errors.New(ae.Object.String())
		}
		return HTTPResponse{}, err
	}
	v := f.L.Get(-1)
	f.L.Pop(1)
	t, ok := v.(*lua.LTable)
	if !ok {
		return HTTPResponse{}, fmt.Errorf("test.http: the function must return a table, got %s", v.Type())
	}
	res := HTTPResponse{Status: 200, Type: "application/json"}
	for key, set := range map[string]func(lua.LValue) bool{
		"status": func(v lua.LValue) bool { n, ok := v.(lua.LNumber); res.Status = int(n); return ok },
		"body":   func(v lua.LValue) bool { s, ok := v.(lua.LString); res.Body = string(s); return ok },
		"type":   func(v lua.LValue) bool { s, ok := v.(lua.LString); res.Type = string(s); return ok },
	} {
		if v := t.RawGetString(key); v != lua.LNil && !set(v) {
			return HTTPResponse{}, fmt.Errorf("test.http: %s must not be a %s", key, v.Type())
		}
	}
	return res, nil
}
