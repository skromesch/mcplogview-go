package web

import (
	"crypto/sha256"
	"crypto/subtle"
	"net/netip"
	"sync"
	"time"
)

const (
	lockFailures = 5
	lockTime     = 15 * time.Minute
	lockEntries  = 10_000
)

type loginResult int

const (
	loginWrong loginResult = iota
	loginOK
	loginLocked
)

// adminLogin checks the local admin's name and password.
type adminLogin struct {
	user, pass [sha256.Size]byte
	// Failures with other names have a table of their own: they lock in the
	// same way, so the right name does not stand out, but cannot push out the
	// entries that matter.
	real, other lockTable
}

func newAdminLogin(user, pass string) *adminLogin {
	return &adminLogin{user: sha256.Sum256([]byte(user)), pass: sha256.Sum256([]byte(pass)),
		real: lockTable{max: lockEntries}, other: lockTable{max: lockEntries}}
}

// try checks a sign-in. named tells whether the name was the right one; it is
// for the audit log only.
func (a *adminLogin) try(user, pass string, addr netip.Addr, now time.Time) (res loginResult, named bool) {
	u, p := sha256.Sum256([]byte(user)), sha256.Sum256([]byte(pass))
	userOK := subtle.ConstantTimeCompare(u[:], a.user[:])
	passOK := subtle.ConstantTimeCompare(p[:], a.pass[:])
	t := &a.other
	if userOK == 1 {
		t = &a.real
	}
	return t.try(string(u[:]), addr, now, func() bool { return userOK&passOK == 1 }), userOK == 1
}

// clientNet is what limits per client count: an IPv4 address or an IPv6 /64,
// as one customer has at least that many addresses.
func clientNet(addr netip.Addr) netip.Prefix {
	bits := addr.BitLen()
	if addr.Is6() {
		bits = 64
	}
	net, _ := addr.Prefix(bits) // the zero value for an unknown address
	return net
}

// lockTable counts failures per name and address.
type lockTable struct {
	max     int
	mu      sync.Mutex
	entries map[lockKey]failures
}

type lockKey struct {
	name string
	net  netip.Prefix
}

type failures struct {
	n    int
	last time.Time
}

// try runs check unless the key is locked. Check and count are one step, so
// parallel requests get no extra guesses. Refusals do not prolong the lock.
func (l *lockTable) try(name string, addr netip.Addr, now time.Time, check func() bool) loginResult {
	k := lockKey{name, clientNet(addr)}
	l.mu.Lock()
	defer l.mu.Unlock()
	f := l.entries[k]
	if !now.Before(f.last.Add(lockTime)) {
		f = failures{}
	}
	if f.n >= lockFailures {
		return loginLocked
	}
	if check() {
		delete(l.entries, k)
		return loginOK
	}
	if _, ok := l.entries[k]; !ok && len(l.entries) >= l.max {
		l.evict(now)
	}
	if l.entries == nil {
		l.entries = map[lockKey]failures{}
	}
	l.entries[k] = failures{f.n + 1, now}
	return loginWrong
}

// evict removes the entries that are over or, if there are none, the oldest.
func (l *lockTable) evict(now time.Time) {
	var oldest lockKey
	var at time.Time
	first := true
	for k, f := range l.entries {
		if !now.Before(f.last.Add(lockTime)) {
			delete(l.entries, k)
		} else if first || f.last.Before(at) {
			oldest, at, first = k, f.last, false
		}
	}
	if len(l.entries) >= l.max {
		delete(l.entries, oldest)
	}
}
