package plugin

import (
	"context"
	"errors"
	"fmt"
	"strconv"
)

// EventKind says what an Event is about.
type EventKind int

const (
	EventLog  EventKind = iota // the plugin called mcp.log
	EventLoad                  // the plugin was loaded, or could not be
	EventCall                  // a call or a hook failed
)

// Event is something that happened in a plugin, for a host that shows it to those
// who set the plugin up. Text and Err may quote anything that the plugin knows.
type Event struct {
	Kind   EventKind
	Plugin string
	Failed bool   // always for EventCall; for EventLog: mcp.log.error
	Text   string // of EventLog
	Err    error  // of a failure, without the names that What and Plugin tell

	What string   // of EventCall: "tool <name>", "list <root id>", "read <root id>" or "hook <event>"
	Args []string // of EventCall: what the caller gave, which Err may quote

	Again          bool // of EventLoad: the plugins had been loaded before
	Sources, Tools int  // of EventLoad: what the plugin registered
}

// errArguments stands for a validation error, which quotes the arguments.
var errArguments = errors.New("the arguments of the call do not fit the schema of the tool")

// logged passes on a line of mcp.log. While the plugin loads, only the first
// instance is heard, as the others say the same.
func (p *instance) logged(failed bool, text string) {
	if f := p.pool.observe; f != nil && !(p.loading && p.extra) {
		f(Event{Kind: EventLog, Plugin: p.name, Failed: failed, Text: text})
	}
}

// failed passes on the error of a call, unless the caller or the host ended it.
func (p *pool) failed(ctx context.Context, what string, err error, args ...any) {
	if err == nil || p.observe == nil || ctx.Err() != nil || p.ctx.Err() != nil {
		return
	}
	if in := errors.Unwrap(err); in != nil && !errors.Is(err, ErrBusy) {
		err = in // without the prefix of callErr
	}
	ev := Event{Kind: EventCall, Plugin: p.name, Failed: true, What: what, Err: err}
	for _, a := range args {
		ev.Args = appendStrings(ev.Args, a)
	}
	p.observe(ev)
}

// maxGiven bounds how many values of a call an Event has.
const maxGiven = 1000

// appendStrings adds the texts and numbers in a value that came from JSON, without
// the names of the arguments.
func appendStrings(out []string, v any) []string {
	if len(out) >= maxGiven {
		return out
	}
	switch v := v.(type) {
	case nil, bool:
	case string:
		out = append(out, v)
	case []string:
		for _, s := range v {
			out = appendStrings(out, s)
		}
	case []any:
		for _, s := range v {
			out = appendStrings(out, s)
		}
	case map[string]any:
		for _, s := range v {
			out = appendStrings(out, s)
		}
	case float64:
		out = append(out, strconv.FormatFloat(v, 'f', -1, 64))
	default:
		out = append(out, fmt.Sprint(v))
	}
	return out
}
