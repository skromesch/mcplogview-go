package web

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/netip"
	"sync"
	"time"

	"github.com/skromesch/mcplogview-go/internal/hub/oidc"
)

// Limits for the memory of finished attempts. An entry needs a real attempt and
// lives as long as that, 10 minutes at most. One client network gets a small
// part, so that it cannot keep the others from signing in, yet enough for an
// office behind one address.
const (
	maxUsed       = 100_000
	maxUsedPerNet = 1000
)

// attempt is the content of the attempt cookie. The cookie is encrypted with
// a key of this process, so the browser can neither read nor make one, and
// started sign-ins take no memory here.
type attempt struct {
	oidc.Attempt
	Next []byte // where to go afterwards; bytes, so that JSON does not escape it
}

func (h *Handler) aead() cipher.AEAD {
	mac := hmac.New(sha256.New, h.key)
	mac.Write([]byte("attempt cookie"))
	b, err := aes.NewCipher(mac.Sum(nil))
	if err != nil {
		panic(err) // the key has the right length
	}
	g, err := cipher.NewGCM(b)
	if err != nil {
		panic(err)
	}
	return g
}

func (h *Handler) seal(a attempt) (string, error) {
	b, err := json.Marshal(a)
	if err != nil {
		return "", err
	}
	g := h.aead()
	nonce := make([]byte, g.NonceSize())
	rand.Read(nonce) // never fails
	return base64.RawURLEncoding.EncodeToString(g.Seal(nonce, nonce, b, nil)), nil
}

func (h *Handler) open(s string) (a attempt, err error) {
	b, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return attempt{}, err
	}
	g := h.aead()
	if len(b) < g.NonceSize() {
		return attempt{}, errors.New("too short")
	}
	if b, err = g.Open(nil, b[:g.NonceSize()], b[g.NonceSize():], nil); err != nil {
		return attempt{}, err
	}
	err = json.Unmarshal(b, &a)
	return a, err
}

// usedList remembers the states of attempts until they expire.
type usedList struct {
	max, perNet int
	mu          sync.Mutex
	seen        map[string]usedState
	nets        map[netip.Prefix]int // entries of each client network
	next        time.Time            // when to look for expired entries
}

type usedState struct {
	expiry time.Time
	net    netip.Prefix
}

// claim marks a state as used. It is false for a used one, and when the list or
// the client's share of it is full: forgetting an entry would allow its replay.
func (u *usedList) claim(state string, net netip.Prefix, expiry, now time.Time) bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.seen == nil {
		u.seen, u.nets = map[string]usedState{}, map[netip.Prefix]int{}
	}
	if !now.Before(u.next) { // not at each call: a full list takes a while
		for s, e := range u.seen {
			if now.Before(e.expiry) {
				continue
			}
			delete(u.seen, s)
			if u.nets[e.net]--; u.nets[e.net] == 0 {
				delete(u.nets, e.net)
			}
		}
		u.next = now.Add(time.Minute)
	}
	if _, ok := u.seen[state]; ok || len(u.seen) >= u.max || u.nets[net] >= u.perNet {
		return false
	}
	u.seen[state] = usedState{expiry, net}
	u.nets[net]++
	return true
}
