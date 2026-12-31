package mcpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"sync"
	"time"
)

const (
	maxBatch    = 20 // messages in one request
	maxCalls    = 8  // running tool calls of a user, in all projects
	maxRequests = 64 // open requests of a user; a batch counts once per message
	callWait    = 30 * time.Second
)

var errBusy = errors.New("too many of your tool calls are running, busy, try again")

// callLimit bounds the running tool calls of each user.
type callLimit struct {
	max   int
	mu    sync.Mutex
	place map[string]*places // only users with a running or waiting call
}

type places struct {
	taken chan struct{} // holds one value per running call
	refs  int           // running and waiting calls; guarded by callLimit.mu
}

func newCallLimit(max int) *callLimit { return &callLimit{max: max, place: map[string]*places{}} }

// acquire waits for a place, for at most wait (errBusy) or until ctx is done.
// After a nil error the caller must run release.
func (l *callLimit) acquire(ctx context.Context, user string, wait time.Duration) (release func(), err error) {
	l.mu.Lock()
	p := l.place[user]
	if p == nil {
		p = &places{taken: make(chan struct{}, l.max)}
		l.place[user] = p
	}
	p.refs++
	l.mu.Unlock()
	forget := func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		if p.refs--; p.refs == 0 {
			delete(l.place, user)
		}
	}
	t := time.NewTimer(wait)
	defer t.Stop()
	select {
	case p.taken <- struct{}{}:
		return func() { <-p.taken; forget() }, nil
	case <-t.C:
		err = errBusy
	case <-ctx.Done():
		err = ctx.Err()
	}
	forget()
	return nil, err
}

// of returns how many calls of a user are running or waiting.
func (l *callLimit) of(user string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	if p := l.place[user]; p != nil {
		return p.refs
	}
	return 0
}

func (l *callLimit) users() int { l.mu.Lock(); defer l.mu.Unlock(); return len(l.place) }

// requestLimit bounds what each user has open; nobody waits here.
type requestLimit struct {
	max  int
	mu   sync.Mutex
	open map[string]int // only users with open requests
}

func newRequestLimit(max int) *requestLimit { return &requestLimit{max: max, open: map[string]int{}} }

// add reports whether n more fit; if so, remove must follow.
func (l *requestLimit) add(user string, n int) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.open[user]+n > l.max {
		return false
	}
	l.open[user] += n
	return true
}

func (l *requestLimit) remove(user string, n int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.open[user] -= n; l.open[user] <= 0 {
		delete(l.open, user)
	}
}

func (l *requestLimit) of(user string) int { l.mu.Lock(); defer l.mu.Unlock(); return l.open[user] }
func (l *requestLimit) users() int         { l.mu.Lock(); defer l.mu.Unlock(); return len(l.open) }

// messages counts the JSON-RPC messages in body: 1 unless it is a batch. It
// stops counting above maxBatch. A batch it cannot read is an error, so that
// the SDK never gets one that was not counted.
func messages(body []byte) (int, error) {
	if !bytes.HasPrefix(bytes.TrimLeft(body, " \t\r\n"), []byte("[")) {
		return 1, nil
	}
	d := json.NewDecoder(bytes.NewReader(body))
	if _, err := d.Token(); err != nil {
		return 0, err
	}
	n := 0
	for d.More() && n <= maxBatch {
		var skip json.RawMessage
		if err := d.Decode(&skip); err != nil {
			return 0, err
		}
		n++
	}
	return n, nil
}
