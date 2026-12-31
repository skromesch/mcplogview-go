package mcpapi

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/skromesch/mcplogview-go/internal/hub/store"
	"github.com/skromesch/mcplogview-go/internal/plugin"
	"github.com/skromesch/mcplogview-go/internal/server"
)

const (
	auditWait = 5 * time.Second
	maxName   = 64  // characters; as long as the name of a plugin tool can be
	maxSource = 512 // characters
)

var errNoUser = errors.New("no verified user")

// middleware is the outermost layer of a project's server. It ties a call to
// its HTTP request and its user, and records tool calls.
func (h *handler) middleware(project string) mcp.Middleware {
	return func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			c := callerOf(req)
			if c == nil {
				return nil, errNoUser
			}
			// The SDK keeps ctx open when a client of an older protocol goes
			// away, and nobody could get the result.
			ctx, cancel := context.WithCancel(plugin.WithCaller(ctx, c.user.ID))
			defer cancel()
			defer context.AfterFunc(c.ctx, cancel)()

			if call, ok := req.(*mcp.CallToolRequest); ok {
				return h.audited(ctx, project, c, call, next)
			}
			res, err := next(ctx, method, req)
			keepPrivate(res)
			return res, err
		}
	}
}

func callerOf(req mcp.Request) *caller {
	x := req.GetExtra()
	if x == nil || x.TokenInfo == nil {
		return nil
	}
	c, _ := x.TokenInfo.Extra[callerKey].(*caller)
	return c
}

// audited runs a tool call and returns its result only if the call could be
// recorded. All tools return their result as a whole, so nothing of it can get
// out before that.
//
// The call keeps its place among the user's running calls until then. It gets
// it before anything else, so a call that waits holds no plugin instance.
func (h *handler) audited(ctx context.Context, project string, c *caller, req *mcp.CallToolRequest, next mcp.MethodHandler) (mcp.Result, error) {
	name := req.Params.Name
	row := store.AuditRow{User: c.user.ID, Token: c.token.Name, Project: project, Action: name, Result: "error"}
	known, fits := slices.Contains(server.ToolNames, name), true
	if known {
		row.Source = clean(sourceOf(name, req.Params.Arguments), maxSource)
	} else {
		row.Args, fits = auditArgs(req.Params.Arguments)
		known = hasTool(ctx, req, next)
	}

	var res mcp.Result
	var err error
	if !fits {
		res = toolError("the arguments are too long for the audit log, so the call was not run; use fewer or shorter ones")
	} else if release, full := h.calls.acquire(ctx, c.user.ID, h.callWait); full == nil {
		defer release()
		res, err = next(ctx, "tools/call", req)
	} else if errors.Is(full, errBusy) {
		res = toolError(full.Error())
	} else {
		err = full
	}
	r, _ := res.(*mcp.CallToolResult)
	if r != nil && err == nil && !r.IsError {
		row.Result = "ok"
	}
	// Any name can come from the client: only that of a tool may be the action,
	// or it could look like something else the hub records, such as a login.
	// The tools can change meanwhile, so the outcome and a second look count too.
	if !known && row.Result != "ok" && (unknownTool(err) || !hasTool(ctx, req, next)) {
		row.Action, row.Args = "unknown tool", clean(name, maxName)
	}

	// The call may have been cancelled; what it read is recorded all the same.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), auditWait)
	defer cancel()
	if err := h.st.AuditContext(ctx, row); err != nil {
		h.log.Error("mcp: project="+project+" the audit row could not be written", err)
		return toolError("audit log unavailable"), nil
	}
	return res, err
}

func toolError(msg string) *mcp.CallToolResult {
	return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: msg}}}
}

// hasTool asks the server whether it has the tool of a call.
func hasTool(ctx context.Context, call *mcp.CallToolRequest, next mcp.MethodHandler) bool {
	p := &mcp.ListToolsParams{}
	for {
		res, err := next(ctx, "tools/list", &mcp.ListToolsRequest{Session: call.Session, Params: p, Extra: call.Extra})
		l, ok := res.(*mcp.ListToolsResult)
		if err != nil || !ok || l == nil {
			return false
		}
		if slices.ContainsFunc(l.Tools, func(t *mcp.Tool) bool { return t.Name == call.Params.Name }) {
			return true
		}
		if l.NextCursor == "" {
			return false
		}
		p = &mcp.ListToolsParams{Cursor: l.NextCursor}
	}
}

// unknownTool recognizes the SDK's answer to a call of a tool the server does
// not have. The tools themselves report invalid arguments in their result.
func unknownTool(err error) bool {
	var e *jsonrpc.Error
	return errors.As(err, &e) && e.Code == jsonrpc.CodeInvalidParams
}

// sourceOf returns the source a built-in tool was called for. It reads the
// arguments like the SDK does: the case of the key matters and the last one of
// several counts.
func sourceOf(tool string, args json.RawMessage) string {
	key := "sourceId"
	if tool == "list_logs" {
		key = "parent"
	}
	var fields map[string]json.RawMessage
	var v string
	if json.Unmarshal(args, &fields) != nil || json.Unmarshal(fields[key], &v) != nil {
		return ""
	}
	return v
}

// clean makes a text of the client fit for the audit log. What cannot be
// printed is replaced, not dropped, so that the text cannot pass for another.
func clean(s string, limit int) string {
	var b strings.Builder
	n := 0
	for _, r := range s {
		if n++; n > limit {
			b.WriteRune('…')
			break
		}
		if !unicode.IsPrint(r) {
			r = unicode.ReplacementChar
		}
		b.WriteRune(r)
	}
	return b.String()
}

// keepPrivate marks a result as one for its user only. The SDK has set
// "public" by now, which lets shared caches keep it.
func keepPrivate(res mcp.Result) {
	const scope = "private"
	switch r := res.(type) {
	case *mcp.DiscoverResult:
		if r != nil {
			r.CacheScope = scope
		}
	case *mcp.ListToolsResult:
		if r != nil {
			r.CacheScope = scope
		}
	case *mcp.ListPromptsResult:
		if r != nil {
			r.CacheScope = scope
		}
	case *mcp.ListResourcesResult:
		if r != nil {
			r.CacheScope = scope
		}
	case *mcp.ListResourceTemplatesResult:
		if r != nil {
			r.CacheScope = scope
		}
	case *mcp.ReadResourceResult:
		if r != nil {
			r.CacheScope = scope
		}
	}
}
