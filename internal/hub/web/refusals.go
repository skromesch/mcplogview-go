package web

import (
	"net/netip"
	"sync"
	"time"
)

const (
	refusalWindow = 15 * time.Minute
	maxRefusals   = 1000
)

// refusal is a kind of refused sign-in from one client network. All parts come
// from fixed sets except net.
type refusal struct {
	net                    netip.Prefix
	provider, user, reason string
}

// refusalLog lets the first refusal of a kind into the audit log and counts
// the others of its window, so that a flood does not fill the database.
type refusalLog struct {
	max  int
	mu   sync.Mutex
	open map[refusal]*window
	next time.Time // when to look for windows that are over
}

type window struct {
	end  time.Time
	left int // refusals without a row of their own
}

type overdue struct {
	refusal
	left int
}

// first reports whether k gets a row now. When there are too many kinds the
// new ones share one window.
func (l *refusalLog) first(k refusal, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.open == nil {
		l.open = map[refusal]*window{}
	}
	w := l.open[k]
	if w == nil && len(l.open) >= l.max {
		k = refusal{reason: "various"}
		w = l.open[k]
	}
	if w == nil {
		l.open[k] = &window{end: now.Add(refusalWindow)}
		return true
	}
	w.left++
	return false
}

// over removes the windows that have ended and returns those that left
// refusals out.
func (l *refusalLog) over(now time.Time) []overdue {
	l.mu.Lock()
	defer l.mu.Unlock()
	if now.Before(l.next) {
		return nil
	}
	l.next = now.Add(time.Minute)
	var out []overdue
	for k, w := range l.open {
		if now.Before(w.end) {
			continue
		}
		delete(l.open, k)
		if w.left > 0 {
			out = append(out, overdue{k, w.left})
		}
	}
	return out
}
