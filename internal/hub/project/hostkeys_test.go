package project

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

func newSigner(t *testing.T, typ string) ssh.Signer {
	t.Helper()
	var k crypto.Signer
	var err error
	switch typ {
	case "rsa":
		k, err = rsa.GenerateKey(rand.Reader, 2048)
	case "ecdsa":
		k, err = ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	default:
		_, k, err = ed25519.GenerateKey(rand.Reader)
	}
	if err != nil {
		t.Fatal(err)
	}
	s, err := ssh.NewSignerFromSigner(k)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// sshServer is an SSH server with replaceable host keys.
type sshServer struct {
	host  string
	port  int
	keys  atomic.Pointer[[]ssh.Signer]
	auths atomic.Int32 // authentication attempts
}

func listen(t *testing.T, handle func(net.Conn)) (host string, port int) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			handle(c)
			c.Close()
		}
	}()
	t.Cleanup(func() { l.Close(); <-done })
	a := l.Addr().(*net.TCPAddr)
	return a.IP.String(), a.Port
}

func newSSHServer(t *testing.T, keys ...ssh.Signer) *sshServer {
	s := &sshServer{}
	s.keys.Store(&keys)
	s.host, s.port = listen(t, func(c net.Conn) {
		cfg := &ssh.ServerConfig{NoClientAuth: true, ServerVersion: "SSH-2.0-SECRETBANNER"}
		cfg.NoClientAuthCallback = func(ssh.ConnMetadata) (*ssh.Permissions, error) {
			s.auths.Add(1)
			return nil, nil
		}
		for _, k := range *s.keys.Load() {
			cfg.AddHostKey(k)
		}
		_, _, _, _ = ssh.NewServerConn(c, cfg)
	})
	return s
}

func (s *sshServer) fetch(t *testing.T) HostKey {
	t.Helper()
	k, err := FetchHostKey(context.Background(), s.host, s.port)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func wantKnown(t *testing.T, p Paths, k HostKey, known, changed bool) {
	t.Helper()
	gk, gc, err := HostKeyKnown(p, k)
	if err != nil || gk != known || gc != changed {
		t.Errorf("known=%v changed=%v err=%v, want %v %v", gk, gc, err, known, changed)
	}
}

func hostKey(host string, port int, key ssh.PublicKey) HostKey {
	return newHostKey(host, port, key)
}

func TestHostKeyLifecycle(t *testing.T) {
	e := newEnv(t)
	first, second := newSigner(t, ""), newSigner(t, "")
	s := newSSHServer(t, first)
	k := s.fetch(t)
	if k.Fingerprint != ssh.FingerprintSHA256(first.PublicKey()) || k.Type != "ssh-ed25519" || k.Host != s.host || k.Port != s.port {
		t.Errorf("unexpected key: %+v", k)
	}
	if !strings.HasPrefix(k.Line, "["+s.host+"]:") {
		t.Errorf("line %q", k.Line)
	}
	wantKnown(t, e.p, k, false, false)
	if err := TrustHostKey(e.p, k); err != nil {
		t.Fatal(err)
	}
	perm(t, e.p.KnownHosts(), 0o600)
	wantKnown(t, e.p, k, true, false)
	wantKnown(t, e.other, k, false, false)
	if got := readFile(t, e.p.KnownHosts()); got != k.Line+"\n" {
		t.Errorf("stored %q", got)
	}

	if bin, err := exec.LookPath("ssh-keygen"); err == nil {
		name, _, _ := strings.Cut(k.Line, " ")
		if out, err := exec.Command(bin, "-F", name, "-f", e.p.KnownHosts()).CombinedOutput(); err != nil {
			t.Errorf("ssh-keygen does not find the host: %s", out)
		}
	}

	s.keys.Store(&[]ssh.Signer{second})
	k2 := s.fetch(t)
	wantKnown(t, e.p, k2, false, true)
	if err := TrustHostKey(e.p, k2); err != nil {
		t.Fatal(err)
	}
	wantKnown(t, e.p, k2, true, false)
	wantKnown(t, e.p, k, false, true)
	if n := s.auths.Load(); n != 0 {
		t.Errorf("authenticated %d times", n)
	}
}

func TestFetchPrefersLikeSSH(t *testing.T) {
	ed, ec, rs := newSigner(t, ""), newSigner(t, "ecdsa"), newSigner(t, "rsa")
	for want, keys := range map[string][]ssh.Signer{
		"ssh-ed25519":         {rs, ec, ed},
		"ecdsa-sha2-nistp256": {rs, ec},
		"ssh-rsa":             {rs},
	} {
		if k := newSSHServer(t, keys...).fetch(t); k.Type != want {
			t.Errorf("got %s, want %s", k.Type, want)
		}
	}
}

func TestFetchErrors(t *testing.T) {
	safe := func(err error) {
		t.Helper()
		if err == nil {
			t.Error("no error")
		} else if strings.Contains(err.Error(), "SECRET") {
			t.Errorf("server text in the error: %q", err)
		}
	}
	host, port := listen(t, func(c net.Conn) { _, _ = c.Write([]byte("SECRET not ssh\r\nSSH-1.0-SECRET\r\n")) })
	_, err := FetchHostKey(context.Background(), host, port)
	safe(err)
	for _, tc := range []struct {
		host string
		port int
	}{{"-oProxyCommand=x", 22}, {"", 22}, {"a b", 22}, {"10.0.0.5", -1}, {"10.0.0.5", 65536}} {
		_, err := FetchHostKey(context.Background(), tc.host, tc.port)
		safe(err)
	}

	// A server that accepts and stays silent: the context ends the handshake.
	ctx, cancel := context.WithCancel(context.Background())
	host, port = listen(t, func(c net.Conn) {
		cancel()
		_, _ = c.Read(make([]byte, 1<<10))
		_, _ = c.Read(make([]byte, 1))
	})
	_, err = FetchHostKey(ctx, host, port)
	safe(err)
	if !errors.Is(err, context.Canceled) {
		t.Errorf("cancel: %v", err)
	}
}

func TestHostNames(t *testing.T) {
	key := newSigner(t, "").PublicKey()
	for _, tc := range []struct {
		host string
		port int
		want string
	}{
		{"10.0.0.5", 22, "10.0.0.5 "}, {"10.0.0.5", 0, "10.0.0.5 "}, {"Shop.Example", 2222, "[shop.example]:2222 "},
		{"fd00::5", 22, "fd00::5 "}, {"fd00::5", 2222, "[fd00::5]:2222 "},
		{"FD00:0:0::5", 22, "fd00::5 "}, {"FD00:0:0::5", 2222, "[fd00::5]:2222 "},
	} {
		if k := hostKey(tc.host, tc.port, key); !strings.HasPrefix(k.Line, tc.want) {
			t.Errorf("%s %d: %q", tc.host, tc.port, k.Line)
		}
	}
}

func TestTrustKeepsOtherLines(t *testing.T) {
	e := newEnv(t)
	now, old, other := newSigner(t, "").PublicKey(), newSigner(t, "ecdsa").PublicKey(), newSigner(t, "").PublicKey()
	k := hostKey("shop.example", 2222, now)
	name := "[shop.example]:2222"
	text := func(k ssh.PublicKey) string { return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(k))) }
	keep := []string{
		"# comment",
		"",
		"  10.0.0.5\t" + text(other) + " note",
		"shop.example " + text(other),
		knownhosts.HashHostname("10.0.0.5") + " " + text(other),
		"@cert-authority " + name + " " + text(other),
		"@revoked " + name + " " + text(other),
		"*.globex.example " + text(other),
		"not a valid line",
	}
	in := append(append([]string{}, keep...),
		name+" "+text(old),
		"[SHOP.example]:2222 "+text(other),
		knownhosts.HashHostname(name)+" "+text(old),
		"10.0.0.6,"+name+",10.0.0.7 "+text(old)+" both",
	)
	e.write(e.p.KnownHosts(), strings.Join(in, "\n")) // no final newline
	if err := os.Chmod(e.p.KnownHosts(), 0o644); err != nil {
		t.Fatal(err)
	}
	wantKnown(t, e.p, k, false, true)
	if err := TrustHostKey(e.p, k); err != nil {
		t.Fatal(err)
	}
	want := append(append([]string{}, keep...), "10.0.0.6,10.0.0.7 "+text(old)+" both", k.Line, "")
	if got := readFile(t, e.p.KnownHosts()); got != strings.Join(want, "\n") {
		t.Errorf("got:\n%s\nwant:\n%s", got, strings.Join(want, "\n"))
	}
	perm(t, e.p.KnownHosts(), 0o600)
	wantKnown(t, e.p, k, true, false)
	wantKnown(t, e.p, hostKey("10.0.0.6", 22, old), true, false)
	if err := TrustHostKey(e.p, k); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, e.p.KnownHosts()); got != strings.Join(want, "\n") {
		t.Errorf("trusting twice changed the file:\n%s", got)
	}
	if ents, _ := os.ReadDir(filepath.Dir(e.p.KnownHosts())); len(ents) != 2 {
		t.Errorf("left behind: %v", ents)
	}
}

func TestHostKeyMatching(t *testing.T) {
	e := newEnv(t)
	key, other := newSigner(t, "").PublicKey(), newSigner(t, "").PublicKey()
	k := hostKey("shop.example", 22, key)
	text := func(k ssh.PublicKey) string { return string(ssh.MarshalAuthorizedKey(k)) }
	for name, tc := range map[string]struct {
		file           string
		known, changed bool
	}{
		"hashed":            {knownhosts.HashHostname("shop.example") + " " + text(key), true, false},
		"pattern":           {"*.example " + text(key), true, false},
		"pattern other key": {"sh?p.* " + text(other), false, true},
		"negated":           {"*.example,!shop.example " + text(key), false, false},
		"both keys":         {"shop.example " + text(other) + "shop.example " + text(key), true, false},
		"other port":        {"[shop.example]:2222 " + text(key), false, false},
		"authority":         {"@cert-authority shop.example " + text(key), false, false},
		"revoked":           {"shop.example " + text(key) + "@revoked * " + text(key), false, false},
		"revoked other":     {"shop.example " + text(key) + "@revoked * " + text(other), true, false},
		"crlf":              {"shop.example " + strings.TrimSpace(text(key)) + "\r\n", true, false},
	} {
		e.write(e.p.KnownHosts(), tc.file)
		gk, gc, err := HostKeyKnown(e.p, k)
		if err != nil || gk != tc.known || gc != tc.changed {
			t.Errorf("%s: known=%v changed=%v err=%v", name, gk, gc, err)
		}
	}
	revoked := "@revoked * " + text(key)
	e.write(e.p.KnownHosts(), revoked)
	if err := TrustHostKey(e.p, k); err == nil {
		t.Error("a revoked key was trusted")
	}
	if readFile(t, e.p.KnownHosts()) != revoked {
		t.Error("the file changed")
	}
}

func TestDamagedLineIsRepaired(t *testing.T) {
	e := newEnv(t)
	k := hostKey("shop.example", 22, newSigner(t, "").PublicKey())
	keep := "10.0.0.5" + strings.TrimPrefix(k.Line, "shop.example") + "\n"
	for name, line := range map[string]string{
		"text after the key": k.Line + "!damaged",
		"other type":         strings.Replace(k.Line, "ssh-ed25519", "ssh-rsa", 1),
		"extra padding":      k.Line + "====",
	} {
		e.write(e.p.KnownHosts(), keep+line+"\n")
		wantKnown(t, e.p, k, false, true)
		if err := TrustHostKey(e.p, k); err != nil {
			t.Fatal(err)
		}
		if got := readFile(t, e.p.KnownHosts()); got != keep+k.Line+"\n" {
			t.Errorf("%s: not repaired:\n%s", name, got)
		}
		wantKnown(t, e.p, k, true, false)
	}
	// Damage must not lift a revocation.
	e.write(e.p.KnownHosts(), "@revoked * "+strings.TrimPrefix(k.Line, "shop.example ")+"!damaged\n")
	if err := TrustHostKey(e.p, k); err == nil {
		t.Error("a revoked key was trusted")
	}
}

func TestConcurrentTrustKeepsAll(t *testing.T) {
	e := newEnv(t)
	key := newSigner(t, "").PublicKey()
	const n = 16
	start := make(chan struct{})
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			<-start
			errs[i] = TrustHostKey(e.p, hostKey(fmt.Sprintf("10.0.0.%d", i+1), 22, key))
		})
	}
	close(start)
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatal(err)
		}
		wantKnown(t, e.p, hostKey(fmt.Sprintf("10.0.0.%d", i+1), 22, key), true, false)
	}
}

func TestTrustRefusesForgedKey(t *testing.T) {
	e := newEnv(t)
	key, other := newSigner(t, "").PublicKey(), newSigner(t, "").PublicKey()
	good := hostKey("shop.example", 22, key)
	for name, f := range map[string]func(*HostKey){
		"other host in line": func(k *HostKey) { k.Line = "*" + strings.TrimPrefix(k.Line, "shop.example") },
		"second line":        func(k *HostKey) { k.Line += "\n* " + string(ssh.MarshalAuthorizedKey(other)) },
		"marker":             func(k *HostKey) { k.Line = "@cert-authority " + k.Line },
		"other fingerprint":  func(k *HostKey) { k.Fingerprint = ssh.FingerprintSHA256(other) },
		"other type":         func(k *HostKey) { k.Type = "ssh-rsa" },
		"bad host":           func(k *HostKey) { k.Host = "*" },
		"bad port":           func(k *HostKey) { k.Port = 70000 },
		"empty":              func(k *HostKey) { *k = HostKey{} },
	} {
		k := good
		f(&k)
		if err := TrustHostKey(e.p, k); err == nil {
			t.Errorf("%s: trusted", name)
		}
		if _, _, err := HostKeyKnown(e.p, k); err == nil {
			t.Errorf("%s: checked", name)
		}
	}
	if _, err := os.Lstat(e.p.KnownHosts()); err == nil {
		t.Error("the file was written")
	}
}

func TestKnownHostsMustBePlain(t *testing.T) {
	e := newEnv(t)
	k := hostKey("shop.example", 22, newSigner(t, "").PublicKey())
	refused := func(what string) {
		t.Helper()
		if err := TrustHostKey(e.p, k); err == nil {
			t.Errorf("%s: written", what)
		} else {
			e.noPath(err.Error())
		}
	}
	e.write(e.other.KnownHosts(), "")
	e.link(e.other.KnownHosts(), e.p.KnownHosts())
	refused("link")
	_ = os.Remove(e.p.KnownHosts())
	if err := os.Mkdir(e.p.KnownHosts(), 0o700); err != nil {
		t.Fatal(err)
	}
	refused("folder")
	_ = os.RemoveAll(filepath.Dir(e.p.KnownHosts()))
	e.link(filepath.Dir(e.other.KnownHosts()), filepath.Dir(e.p.KnownHosts()))
	refused("linked ssh folder")
	if readFile(t, e.other.KnownHosts()) != "" {
		t.Error("the other project was written")
	}
}
