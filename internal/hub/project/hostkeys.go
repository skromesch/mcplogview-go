package project

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"io/fs"
	"net"
	"net/netip"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"

	"github.com/skromesch/mcplogview-go/internal/config"
	"github.com/skromesch/mcplogview-go/internal/hub/lang"
)

// HostKey is the key a server proved to have. Line is its known_hosts line,
// without a newline. TrustHostKey accepts only fields that belong together.
type HostKey struct {
	Host              string // as ssh looks it up, see canonicalHost
	Port              int
	Type, Fingerprint string
	Line              string
}

const fetchTimeout = 10 * time.Second

// hostKeyAlgorithms is the order ssh itself prefers, without certificates.
var hostKeyAlgorithms = []string{
	ssh.KeyAlgoED25519,
	ssh.KeyAlgoECDSA256, ssh.KeyAlgoECDSA384, ssh.KeyAlgoECDSA521,
	ssh.KeyAlgoRSASHA512, ssh.KeyAlgoRSASHA256,
}

var (
	errHost       = errors.New(lang.T("the host is missing or invalid", "a hoszt hiányzik vagy érvénytelen"))
	errPort       = errors.New(lang.T("the port must be a number from 1 to 65535", "a port 1 és 65535 közötti szám lehet"))
	errFetch      = errors.New(lang.T("the server cannot be reached, or is not an SSH server", "a szerver nem érhető el, vagy nem SSH kiszolgáló"))
	errHostKey    = errors.New(lang.T("invalid host key", "érvénytelen hosztkulcs"))
	errRevoked    = errors.New(lang.T("known_hosts marks this host key as revoked", "ezt a hosztkulcsot a known_hosts visszavontnak jelöli"))
	errKnownHosts = errors.New(lang.T("the project's known_hosts file cannot be used", "a projekt known_hosts fájlja nem használható"))
	errKnownWrite = errors.New(lang.T("the project's known_hosts file cannot be saved", "a projekt known_hosts fájlja nem menthető"))
)

// FetchHostKey asks a server for the host key that ssh would get. It stops
// before authentication and takes at most 10 seconds. Port 0 means 22. The
// error tells nothing the server sent; it wraps the context's error, if any.
func FetchHostKey(ctx context.Context, host string, port int) (HostKey, error) {
	port, err := checkTarget(host, port)
	if err != nil {
		return HostKey{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, fetchTimeout)
	defer cancel()
	failed := func() (HostKey, error) {
		return HostKey{}, &loadError{errFetch.Error(), ctx.Err()}
	}

	addr := net.JoinHostPort(host, strconv.Itoa(port))
	conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", addr)
	if err != nil {
		return failed()
	}
	defer conn.Close()
	defer context.AfterFunc(ctx, func() { conn.Close() })()

	proved := make(chan ssh.PublicKey, 1)
	_, _, _, err = ssh.NewClientConn(conn, addr, &ssh.ClientConfig{
		HostKeyAlgorithms: hostKeyAlgorithms,
		// Called once the server has proved that it has the key. The error
		// ends the connection before authentication starts.
		HostKeyCallback: func(_ string, _ net.Addr, key ssh.PublicKey) error {
			proved <- key
			return errHostKey
		},
	})
	if err == nil || ctx.Err() != nil {
		return failed()
	}
	select {
	case key := <-proved:
		if plainKeyType(key.Type()) {
			return newHostKey(host, port, key), nil
		}
	default:
	}
	return failed()
}

// checkTarget returns the port to use.
func checkTarget(host string, port int) (int, error) {
	if config.ValidSSHTarget(host, "") != nil {
		return 0, errHost
	}
	if port == 0 {
		port = 22
	}
	if port < 1 || port > 65535 {
		return 0, errPort
	}
	return port, nil
}

// canonicalHost spells a host the way ssh does before it searches known_hosts:
// names in lower case, IP addresses in their shortest form.
func canonicalHost(host string) string {
	if a, err := netip.ParseAddr(host); err == nil {
		return a.String()
	}
	return strings.ToLower(host)
}

func newHostKey(host string, port int, key ssh.PublicKey) HostKey {
	if port == 0 {
		port = 22
	}
	host = canonicalHost(host)
	return HostKey{
		Host: host, Port: port, Type: key.Type(), Fingerprint: ssh.FingerprintSHA256(key),
		Line: knownhosts.Line([]string{net.JoinHostPort(host, strconv.Itoa(port))}, key),
	}
}

// check returns the name ssh looks up and the key. k may come back from a
// form, so all of it must describe the one key that was shown.
func (k HostKey) check() (name string, key []byte, err error) {
	port, err := checkTarget(k.Host, k.Port)
	if err != nil {
		return "", nil, err
	}
	name, rest, _ := strings.Cut(k.Line, " ")
	pub, _, _, _, err := ssh.ParseAuthorizedKey([]byte(rest))
	if err != nil || !plainKeyType(pub.Type()) {
		return "", nil, errHostKey
	}
	want := newHostKey(k.Host, port, pub)
	if k.Line != want.Line || k.Type != want.Type || k.Fingerprint != want.Fingerprint {
		return "", nil, errHostKey
	}
	return name, pub.Marshal(), nil
}

// HostKeyKnown looks k up in the project's known_hosts the way ssh does. known
// means that this key is listed for the host and port; changed that only other
// keys are. A revoked key is never known.
func HostKeyKnown(p Paths, k HostKey) (known, changed bool, err error) {
	name, key, err := k.check()
	if err != nil {
		return false, false, err
	}
	p, unlock, err := p.lock()
	if err != nil {
		return false, false, err
	}
	defer unlock()
	dir, err := p.openSSH(false)
	if errors.Is(err, fs.ErrNotExist) {
		return false, false, nil
	}
	if err != nil {
		return false, false, err
	}
	defer dir.Close()
	data, err := readKnownHosts(dir)
	if err != nil {
		return false, false, err
	}
	known, changed, _ = parseKnownHosts(data).lookup(name, key)
	return known, changed, nil
}

// KnownHosts is the content of a project's known_hosts at one moment.
// It is parsed once, as it may list thousands of hosts and is asked for each.
type KnownHosts struct {
	lines  []hostLine       // that ssh does not skip as a whole
	byName map[string][]int // indexes of the lines that only list names, by name in lower case
	others []int            // indexes of the lines with a hash or pattern, which may be about any name
}

func parseKnownHosts(data []byte) KnownHosts {
	k := KnownHosts{byName: map[string][]int{}}
	for raw := range bytes.Lines(data) {
		l := parseHostLine(raw)
		if l.hosts == "" {
			continue
		}
		n := len(k.lines)
		k.lines = append(k.lines, l)
		if l.hash != nil || strings.ContainsAny(l.hosts, "*?!") {
			k.others = append(k.others, n)
			continue
		}
		for h := range strings.SplitSeq(strings.ToLower(l.hosts), ",") {
			if of := k.byName[h]; len(of) == 0 || of[len(of)-1] != n {
				k.byName[h] = append(of, n)
			}
		}
	}
	return k
}

// matching returns the lines about name, in the order of the file.
func (k KnownHosts) matching(name string) []hostLine {
	at := slices.Clone(k.byName[name])
	for _, n := range k.others {
		if k.lines[n].matches(name) {
			at = append(at, n)
		}
	}
	slices.Sort(at)
	out := make([]hostLine, len(at))
	for i, n := range at {
		out[i] = k.lines[n]
	}
	return out
}

func ReadKnownHosts(p Paths) (KnownHosts, error) {
	p, unlock, err := p.lock()
	if err != nil {
		return KnownHosts{}, err
	}
	defer unlock()
	dir, err := p.openSSH(false)
	if errors.Is(err, fs.ErrNotExist) {
		return KnownHosts{}, nil
	}
	if err != nil {
		return KnownHosts{}, err
	}
	defer dir.Close()
	data, err := readKnownHosts(dir)
	if err != nil {
		return KnownHosts{}, err
	}
	return parseKnownHosts(data), nil
}

// Keys returns the keys trusted for a host and port, none for an invalid one.
// Port 0 means 22.
func (k KnownHosts) Keys(host string, port int) []HostKey {
	port, err := checkTarget(host, port)
	if err != nil {
		return nil
	}
	name := knownhosts.Normalize(net.JoinHostPort(canonicalHost(host), strconv.Itoa(port)))
	var out []HostKey
	lines := k.matching(name)
	for _, l := range lines {
		if l.marker != "" {
			continue
		}
		pub, err := ssh.ParsePublicKey(l.key)
		if err != nil {
			continue
		}
		if _, _, revoked := lookup(lines, l.key); !revoked {
			out = append(out, newHostKey(host, port, pub))
		}
	}
	return out
}

// HostAddr is a host and its port; port 0 means 22.
type HostAddr struct {
	Host string
	Port int
}

func (a HostAddr) name() string {
	if a.Port == 0 {
		a.Port = 22
	}
	return knownhosts.Normalize(net.JoinHostPort(canonicalHost(a.Host), strconv.Itoa(a.Port)))
}

// Others lists the hosts that the file names, except those in shown, each once.
// Keys tells which of their keys are trusted. hidden is the number of lines
// that are about hosts it cannot name: hashed ones, patterns and markers.
func (k KnownHosts) Others(shown []HostAddr) (hosts []HostAddr, hidden int) {
	seen := map[string]bool{}
	var names []string
	for _, a := range shown {
		names = append(names, a.name())
		seen[a.name()] = true
	}
	for _, l := range k.lines {
		if l.marker == "" && l.key == nil {
			continue // ssh skips it, too
		}
		if l.marker != "" || strings.HasPrefix(l.hosts, "|") {
			if l.marker != "" || !slices.ContainsFunc(names, l.names) {
				hidden++
			}
			continue
		}
		unnamed := false
		for h := range strings.SplitSeq(l.hosts, ",") {
			a, ok := parseHostAddr(h)
			if !ok {
				unnamed = true
			} else if n := a.name(); !seen[n] {
				seen[n] = true
				hosts = append(hosts, a)
			}
		}
		if unnamed {
			hidden++
		}
	}
	return hosts, hidden
}

// parseHostAddr reads one entry of a known_hosts line: host or [host]:port.
func parseHostAddr(s string) (HostAddr, bool) {
	a := HostAddr{s, 22}
	if strings.HasPrefix(s, "[") {
		host, port, err := net.SplitHostPort(s)
		if err != nil {
			return a, false
		}
		n, err := strconv.Atoi(port)
		if err != nil || n == 0 {
			return a, false
		}
		a = HostAddr{host, n}
	}
	if _, err := checkTarget(a.Host, a.Port); err != nil || strings.ContainsAny(a.Host, "*?!") {
		return a, false
	}
	a.Host = canonicalHost(a.Host)
	return a, true
}

// TrustHostKey makes k the only key the project's known_hosts lists for its
// host and port by name, plain or hashed. Lines with a marker, with patterns
// or for other hosts stay as they are.
//
// A plugin's ssh may add lines to the file by itself. One that lands while the
// file is being replaced is lost, and ssh learns that key again.
func TrustHostKey(p Paths, k HostKey) error {
	name, key, err := k.check()
	if err != nil {
		return err
	}
	p, unlock, err := p.lock()
	if err != nil {
		return err
	}
	defer unlock()
	dir, err := p.openSSH(true)
	if err != nil {
		return err
	}
	defer dir.Close()
	data, err := readKnownHosts(dir)
	if err != nil {
		return err
	}
	if _, _, revoked := parseKnownHosts(data).lookup(name, key); revoked {
		return errRevoked
	}

	var out bytes.Buffer
	listed := false
	for line := range bytes.Lines(data) {
		l := parseHostLine(line)
		own := l.marker == "" && l.names(name)
		if own && bytes.Equal(l.key, key) {
			listed = true
		} else if own {
			line = l.without(name)
		}
		out.Write(line)
	}
	if !listed {
		if b := out.Bytes(); len(b) > 0 && b[len(b)-1] != '\n' {
			out.WriteByte('\n')
		}
		out.WriteString(k.Line + "\n")
	}

	tmp := ".known_hosts-" + rand.Text()
	if createFile(dir, tmp, out.Bytes()) != nil {
		return errKnownWrite
	}
	if dir.Rename(tmp, "known_hosts") != nil {
		_ = dir.Remove(tmp)
		return errKnownWrite
	}
	return nil
}

// readKnownHosts returns nil for a missing file.
func readKnownHosts(dir *os.Root) ([]byte, error) {
	st, err := dir.Lstat("known_hosts")
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil || !st.Mode().IsRegular() {
		return nil, errKnownHosts
	}
	data, err := dir.ReadFile("known_hosts")
	if err != nil {
		return nil, errKnownHosts
	}
	return data, nil
}

func (k KnownHosts) lookup(name string, key []byte) (known, changed, revoked bool) {
	return lookup(k.matching(name), key)
}

// lookup tells what the lines about one host say of a key.
func lookup(lines []hostLine, key []byte) (known, changed, revoked bool) {
	for _, l := range lines {
		same := bytes.Equal(l.key, key)
		switch {
		case l.marker == "" && same:
			known = true
		case l.marker == "":
			changed = true
		case l.marker == "@revoked" && same:
			revoked = true
		}
	}
	known = known && !revoked
	return known, changed && !known, revoked
}

// hostLine is a known_hosts line: [marker] hosts type key [comment].
// x/crypto's knownhosts can neither edit a file nor read past a bad line.
type hostLine struct {
	raw        []byte
	marker     string
	hosts      string    // "" for a comment or an incomplete line
	start, end int       // of hosts in raw
	key        []byte    // nil when damaged; for a marker line, what could be read
	hash       *hostHash // instead of names
}

func parseHostLine(raw []byte) hostLine {
	l := hostLine{raw: raw}
	pos := 0
	next := func() string {
		for pos < len(raw) && strings.IndexByte(" \t\r\n", raw[pos]) >= 0 {
			pos++
		}
		l.start = pos
		for pos < len(raw) && strings.IndexByte(" \t\r\n", raw[pos]) < 0 {
			pos++
		}
		return string(raw[l.start:pos])
	}
	hosts := next()
	if strings.HasPrefix(hosts, "@") {
		l.marker = hosts
		hosts = next()
	}
	start, end := l.start, pos
	typ, key := next(), next()
	if strings.HasPrefix(hosts, "#") || typ == "" || key == "" {
		return hostLine{raw: raw}
	}
	l.hosts, l.start, l.end = hosts, start, end
	if strings.HasPrefix(hosts, "|") {
		l.hash = parseHostHash(hosts)
	}
	blob, err := base64.RawStdEncoding.DecodeString(strings.TrimRight(key, "="))
	// ssh skips a damaged line, so its key does not count as listed. A
	// @revoked line is read leniently: damage must not lift the revocation.
	damaged := err != nil || base64.StdEncoding.EncodeToString(blob) != key || blobType(blob) != typ
	if l.marker != "" || !damaged {
		l.key = blob
	}
	return l
}

// blobType returns the key type that an encoded public key starts with.
func blobType(blob []byte) string {
	if len(blob) < 4 {
		return ""
	}
	n := binary.BigEndian.Uint32(blob)
	if uint64(n) > uint64(len(blob)-4) {
		return ""
	}
	return string(blob[4 : 4+n])
}

// names reports whether the line lists name itself, not through a pattern.
func (l hostLine) names(name string) bool {
	if l.hash != nil {
		return l.hash.matches(name)
	}
	for h := range strings.SplitSeq(l.hosts, ",") {
		if strings.EqualFold(h, name) {
			return true
		}
	}
	return false
}

// matches applies the rules of ssh: patterns with * and ?, and a matching
// negated pattern excludes the whole line.
func (l hostLine) matches(name string) bool {
	if l.hash != nil {
		return l.hash.matches(name)
	}
	found := false
	for h := range strings.SplitSeq(strings.ToLower(l.hosts), ",") {
		pattern, negated := strings.CutPrefix(h, "!")
		if !wildcard(pattern, name) {
			continue
		}
		if negated {
			return false
		}
		found = true
	}
	return found
}

// without returns the line without name, or nothing when no host is left.
func (l hostLine) without(name string) []byte {
	var rest []string
	left := false
	if !strings.HasPrefix(l.hosts, "|") {
		for h := range strings.SplitSeq(l.hosts, ",") {
			if h != "" && !strings.EqualFold(h, name) {
				rest = append(rest, h)
				left = left || h[0] != '!'
			}
		}
	}
	if !left {
		return nil
	}
	return bytes.Join([][]byte{l.raw[:l.start], []byte(strings.Join(rest, ",")), l.raw[l.end:]}, nil)
}

// hostHash is a hashed host: |1|base64 salt|base64 HMAC-SHA1 of the name.
type hostHash struct{ salt, sum []byte }

// parseHostHash returns a hash that matches nothing for a damaged one.
func parseHostHash(s string) *hostHash {
	f := strings.Split(s, "|")
	if len(f) != 4 || f[1] != "1" {
		return &hostHash{}
	}
	salt, err1 := base64.StdEncoding.DecodeString(f[2])
	sum, err2 := base64.StdEncoding.DecodeString(f[3])
	if err1 != nil || err2 != nil {
		return &hostHash{}
	}
	return &hostHash{salt, sum}
}

func (h *hostHash) matches(name string) bool {
	if len(h.sum) != sha1.Size {
		return false
	}
	mac := hmac.New(sha1.New, h.salt)
	mac.Write([]byte(name))
	return hmac.Equal(mac.Sum(nil), h.sum)
}

// wildcard matches s against a pattern with * and ?, in linear space and
// without recursion.
func wildcard(pattern, s string) bool {
	p, i, star, mark := 0, 0, -1, 0
	for i < len(s) {
		switch {
		case p < len(pattern) && pattern[p] == '*':
			star, mark = p, i
			p++
		case p < len(pattern) && (pattern[p] == '?' || pattern[p] == s[i]):
			p++
			i++
		case star >= 0:
			mark++
			p, i = star+1, mark
		default:
			return false
		}
	}
	return strings.Trim(pattern[p:], "*") == ""
}
