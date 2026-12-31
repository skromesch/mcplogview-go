package web

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"net"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/skromesch/mcplogview-go/internal/hub/access"
	"github.com/skromesch/mcplogview-go/internal/hub/lang"
	"github.com/skromesch/mcplogview-go/internal/hub/project"
	"github.com/skromesch/mcplogview-go/internal/hub/store"
)

// sshHost is an SSH server on the loopback address. It lets the user app in
// with one key and runs commands on this machine, or answers with reply.
type sshHost struct {
	port    int
	hostKey atomic.Pointer[ssh.Signer]
	allowed atomic.Pointer[string] // the public key let in
	conns   atomic.Int32
	logins  atomic.Int32
	stall   atomic.Pointer[chan struct{}] // connections wait for it
	reply   atomic.Pointer[sshReply]
	asked   atomic.Pointer[func()] // runs before a connection is answered
	home    string
	wg      sync.WaitGroup
}

type sshReply struct {
	stdout, stderr string
	status         uint32
}

var beginID = regexp.MustCompile(` BEGIN ([0-9a-f]{32}); `)

func newHostKey(t *testing.T) ssh.Signer {
	t.Helper()
	_, k, err := ed25519.GenerateKey(rand.Reader)
	must(t, err)
	s, err := ssh.NewSignerFromKey(k)
	must(t, err)
	return s
}

func (h *sshHost) present(t *testing.T) string {
	t.Helper()
	k := newHostKey(t)
	h.hostKey.Store(&k)
	return ssh.FingerprintSHA256(k.PublicKey())
}

func newSSHHost(t *testing.T, key string) *sshHost {
	t.Helper()
	h := &sshHost{home: t.TempDir()}
	h.allowed.Store(&key)
	h.present(t)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	must(t, err)
	h.port = l.Addr().(*net.TCPAddr).Port
	h.wg.Go(func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			h.conns.Add(1)
			h.wg.Go(func() {
				// A mux master of ssh would keep it open for a minute.
				defer context.AfterFunc(t.Context(), func() { c.Close() })()
				h.serve(c)
			})
		}
	})
	t.Cleanup(func() { l.Close(); h.wg.Wait() })
	return h
}

func (h *sshHost) serve(c net.Conn) {
	defer c.Close()
	if stall := h.stall.Load(); stall != nil {
		<-*stall
		return
	}
	if f := h.asked.Load(); f != nil {
		(*f)()
	}
	cfg := &ssh.ServerConfig{PublicKeyCallback: func(m ssh.ConnMetadata, k ssh.PublicKey) (*ssh.Permissions, error) {
		if m.User() != "app" || strings.TrimSpace(string(ssh.MarshalAuthorizedKey(k))) != *h.allowed.Load() {
			return nil, errors.New("no")
		}
		return nil, nil
	}}
	cfg.AddHostKey(*h.hostKey.Load())
	conn, chans, reqs, err := ssh.NewServerConn(c, cfg)
	if err != nil {
		return
	}
	defer conn.Close()
	h.logins.Add(1)
	go ssh.DiscardRequests(reqs)
	for nc := range chans {
		ch, reqs, err := nc.Accept()
		if err != nil {
			return
		}
		for r := range reqs {
			if r.Type != "exec" {
				_ = r.Reply(false, nil)
				continue
			}
			_ = r.Reply(true, nil)
			var cmd struct{ Text string }
			_ = ssh.Unmarshal(r.Payload, &cmd)
			var status struct{ Code uint32 }
			if re := h.reply.Load(); re != nil {
				if m := beginID.FindStringSubmatch(cmd.Text); m != nil { // as package logs wants it
					_, _ = ch.Write([]byte("__MCPLOGVIEW_BEGIN__:" + m[1] + "\n"))
				}
				_, _ = ch.Write([]byte(re.stdout))
				_, _ = ch.Stderr().Write([]byte(re.stderr))
				status.Code = re.status
			} else {
				x := exec.Command("sh", "-c", cmd.Text)
				x.Env = []string{"HOME=" + h.home, "PATH=/usr/bin:/bin"}
				x.Stdout, x.Stderr = ch, ch.Stderr()
				if err := x.Run(); err != nil {
					status.Code = 1
					if e := (*exec.ExitError)(nil); errors.As(err, &e) {
						status.Code = uint32(e.ExitCode())
					}
				}
			}
			_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(status))
			ch.Close()
		}
	}
}

func needSSH(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("ssh"); err != nil {
		t.Skip("this test needs the ssh client, which is not installed")
	}
}

// remote is a hub whose project shop has the source web on an sshHost, which
// is a file of dir.
func remote(t *testing.T) (s *site, h *sshHost, p *person, dir string) {
	t.Helper()
	s = newOffice(t)
	h = newSSHHost(t, s.key(t, "shop", "deploy").PublicKey)
	dir = t.TempDir()
	must(t, os.WriteFile(filepath.Join(dir, "web.log"), []byte("line\n"), 0o600))
	s.sources(t, "shop", sshSource("web", "port", h.port, "path", filepath.Join(dir, "web.log")))
	return s, h, s.person(t, "paul", on("project", "shop", access.Admin)), dir
}

func (h *sshHost) trustForm(fingerprint string, more ...string) []string {
	return append([]string{"id", "web", "n", "0", "host", "127.0.0.1", "port", fmt.Sprint(h.port), "type", "ssh-ed25519", "fingerprint", fingerprint}, more...)
}

func (s *site) known(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile(s.paths(t, "shop").KnownHosts())
	if !os.IsNotExist(err) {
		must(t, err)
	}
	return string(b)
}

// actions lists the audit rows, newest first, as "action source result".
func (s *site) actions(t *testing.T) (out []string) {
	t.Helper()
	for _, r := range s.audit(t) {
		if r.Source != "" {
			out = append(out, r.Action+" "+r.Source+" "+r.Result)
		}
	}
	return out
}

func TestCheckAndTrust(t *testing.T) {
	needSSH(t)
	s, h, p, _ := remote(t)
	first := h.present(t)
	check := func() *httptest.ResponseRecorder {
		t.Helper()
		w := p.post(srcURL+"/check", "id", "web", "n", "0")
		code(t, w, 200)
		checkPage(t, "check", w)
		return w
	}
	w := check()
	has(t, w, first, "Megbízom benne", "ssh-ed25519", fmt.Sprintf("127.0.0.1:%d", h.port))
	hasNot(t, w, "rendben")
	if h.logins.Load() != 0 || s.known(t) != "" {
		t.Error("the unknown host was used")
	}

	w = p.post(srcURL+"/trust", h.trustForm(first)...)
	code(t, w, 200)
	has(t, w, "rendben", first)
	has(t, check(), "rendben")
	if got, want := strings.Join(s.actions(t), "\n"), "source check web ok\nhost key fetch web known\nsource check web ok\nhost key trust web ok\nhost key fetch web unknown\nhost key fetch web unknown"; got != want {
		t.Errorf("audit rows:\n%s", got)
	}
	has(t, p.get("/projects/shop/keys"), first)

	// Another key: a warning first, then a confirmation of its own.
	second := h.present(t)
	logins, known := h.logins.Load(), s.known(t)
	w = check()
	has(t, w, first, second, "megváltozott")
	hasNot(t, w, "Megbízom benne", "rendben")
	w = p.post(srcURL+"/trust", h.trustForm(second)...)
	code(t, w, 200)
	has(t, w, first, second, `name="changed" value="yes"`)
	hasNot(t, w, "rendben")
	if h.logins.Load() != logins || s.known(t) != known {
		t.Error("the changed key was accepted without a confirmation")
	}
	has(t, p.post(srcURL+"/trust", h.trustForm(second, "changed", "yes")...), "rendben")
	if strings.Contains(s.known(t), known) {
		t.Error("the old key is still trusted")
	}
}

func TestTrustNeedsTheSameKey(t *testing.T) {
	s, h, p, _ := remote(t)
	shown := h.present(t)
	has(t, p.post(srcURL+"/check", "id", "web", "n", "0"), shown)
	now := h.present(t)
	for _, form := range [][]string{h.trustForm(shown), h.trustForm(shown, "changed", "yes"), h.trustForm("")} {
		w := p.post(srcURL+"/trust", form...)
		code(t, w, 409)
		has(t, w, now)
		hasNot(t, w, "rendben")
	}
	form := h.trustForm(now)
	form[9] = "ssh-rsa"
	code(t, p.post(srcURL+"/trust", form...), 409)
	if s.known(t) != "" {
		t.Errorf("known_hosts: %s", s.known(t))
	}
}

// Only hosts of the project's own sources can be asked and trusted.
func TestTrustNeedsASourceOfTheProject(t *testing.T) {
	s, h, p, _ := remote(t)
	other := newSSHHost(t, "")
	key := other.present(t)
	for _, c := range [][]string{{"port", fmt.Sprint(other.port)}, {"host", "localhost"}, {"port", "x"}, {"port", ""}} {
		form := h.trustForm(key)
		for i := 0; i < len(form); i += 2 {
			if form[i] == c[0] {
				form[i+1] = c[1]
			}
		}
		code(t, p.post(srcURL+"/trust", form...), 409)
	}
	code(t, p.post(srcURL+"/trust", "id", "nope", "n", "0", "host", "127.0.0.1", "port", fmt.Sprint(h.port)), 404)
	code(t, p.post(srcURL+"/check", "id", "nope"), 404)
	code(t, p.post(srcURL+"/check"), 404)
	if h.conns.Load() != 0 || other.conns.Load() != 0 || s.known(t) != "" {
		t.Error("a host was contacted")
	}
}

func (s *site) trust(t *testing.T, h *sshHost) {
	t.Helper()
	k, err := project.FetchHostKey(t.Context(), "127.0.0.1", h.port)
	must(t, err)
	must(t, project.TrustHostKey(s.paths(t, "shop"), k))
}

// The host decides how long its answer takes. Who lost the right meanwhile can
// neither trust its key nor use the project's.
func TestRightsAreReadAfterTheHostAnswers(t *testing.T) {
	for _, loss := range []string{"demoted", "disabled", "signed out"} {
		for _, action := range []string{"/trust", "/check"} {
			s, h, p, _ := remote(t)
			key := h.present(t)
			if action == "/check" {
				s.trust(t, h)
			}
			known := s.known(t)
			lose := func() {
				var err error
				switch loss {
				case "demoted":
					sc := store.Scope{Kind: "project", ID: "shop"}
					m, _ := s.st.Members(sc)
					err = s.st.DeleteMember(sc, m[0].ID)
				case "disabled":
					err = s.st.SetDisabled(p.user.ID, true)
				default:
					err = s.st.DeleteSession(p.session())
				}
				if err != nil {
					t.Error(err)
				}
			}
			once := sync.OnceFunc(lose)
			h.asked.Store(&once)
			want := 401
			if loss == "demoted" {
				want = 404
			}
			if w := p.post(srcURL+action, h.trustForm(key)...); w.Code != want {
				t.Errorf("%s, %s: status %d, want %d", loss, action, w.Code, want)
			}
			if s.known(t) != known || h.logins.Load() != 0 {
				t.Errorf("%s, %s: the host was used", loss, action)
			}
		}
	}
}

func TestCheckFailures(t *testing.T) {
	needSSH(t)
	s, h, p, dir := remote(t)
	s.trust(t, h)
	dirs := []string{s.d.Settings.DataDir, "known_hosts", "/tmp/mlvhub", "ssh/keys"}
	check := func(want ...string) {
		t.Helper()
		w := p.post(srcURL+"/check", "id", "web", "n", "0")
		code(t, w, 200)
		has(t, w, append(want, "hiba")...)
		hasNot(t, w, append(dirs, "rendben", "PRIVATE")...)
		if len(w.Body.String()) > 8000 {
			t.Errorf("a page of %d bytes", w.Body.Len())
		}
		if r := s.lastAudit(t); r.Action != "source check" || r.Result != "error" || strings.Contains(r.Args, dir) {
			t.Errorf("audit row %+v", r)
		}
	}
	must(t, os.Remove(filepath.Join(dir, "web.log")))
	check("nem létezik vagy nem olvasható")

	h.reply.Store(&sshReply{stderr: strings.Repeat("remote trouble\x1b[31m \u202e", 1000) + "\n", status: 3})
	check("remote trouble")
	h.reply.Store(&sshReply{stderr: "all is lost\nsee " + s.paths(t, "shop").KnownHosts() + "\n", status: 255})
	check("all is lost")

	none := ""
	h.allowed.Store(&none)
	check("Permission denied", "authorized_keys")
	// ssh names the key file when it cannot use it.
	must(t, os.WriteFile(filepath.Join(s.paths(t, "shop").Keys(), "deploy"), []byte("-----BEGIN OPENSSH PRIVATE KEY-----\nx\n-----END OPENSSH PRIVATE KEY-----\n"), 0o600))
	check()

	s.sources(t, "shop", sshSource("web")) // port 1
	w := p.post(srcURL+"/check", "id", "web")
	has(t, w, "szerver nem érhető el", "hiba")
	if strings.Contains(s.log.String(), "PRIVATE") {
		t.Error("the log has a key")
	}
}

func TestShortError(t *testing.T) {
	src, err := project.CheckSource(project.Paths{Root: "/srv/hub/projects/shop"}, store.Grants{Containers: []string{"x"}}, containerSource("x"))
	must(t, err)
	src.IdentityFile, src.KnownHostsFile, src.MuxDir = "/real/hub/projects/shop/ssh/keys/deploy", "/srv/hub/projects/shop/ssh/known_hosts", "/tmp/mlvhub-1"
	for in, want := range map[string]string{
		"exit status 1: remote: no such thing /opt/x":                                   "remote: no such thing /opt/x",
		`exit status 255: Load key "/real/hub/projects/shop/ssh/keys/deploy": bad`:      "",
		"exit status 255: Could not create directory '/home/hub/.ssh' (x).\napp@h: no.": "app@h: no.",
		"exit status 1: a\x00b\u202ec\r\n\r\n  d  ":                                     "abc d",
		"exit status 1: cat: /srv/hub/logs/app.log: No such file":                       "cat: /srv/hub/logs/app.log: No such file",
		"x in /srv/hub/projects/shop":                                                   "",
		strings.Repeat("é", 1000):                                                       strings.Repeat("é", 300) + "…",
	} {
		if got := shortError(errors.New(in), src, "/srv/hub"); got != want {
			t.Errorf("%.80q: %q, want %q", in, got, want)
		}
	}
}

func TestCheckLocal(t *testing.T) {
	s := newOffice(t)
	dir := s.logFolder(t, "shop")
	p := s.person(t, "paul", on("project", "shop", access.Admin))
	s.sources(t, "shop", obj{"type": "local", "id": "app", "label": "App", "path": filepath.Join(dir, "app.log")}, obj{"type": "local", "id": "gone", "label": "Gone", "path": filepath.Join(dir, "gone.log")},
		obj{"type": "local", "id": "out", "label": "Out", "path": "/etc/hosts"})
	w := p.post(srcURL+"/check", "id", "app")
	has(t, w, "rendben")
	hasNot(t, w, "Megbízom")
	has(t, p.post(srcURL+"/check", "id", "gone"), "hiba", "nem létezik")
	w = p.post(srcURL+"/check", "id", "out")
	has(t, w, "engedélyezett mappában")
	hasNot(t, w, "rendben")
}

// A host that never answers ends with the time limit, and one user has at most
// two such calls; others are not held up.
func TestCheckLimits(t *testing.T) {
	s, h, p, _ := remote(t)
	stall := make(chan struct{})
	release := sync.OnceFunc(func() { close(stall) })
	defer release()
	h.stall.Store(&stall)
	s.remoteWait = 50 * time.Millisecond
	w := p.post(srcURL+"/check", "id", "web")
	code(t, w, 200)
	has(t, w, "hiba", "nem válaszolt")

	s.remoteWait = time.Minute
	before := h.conns.Load()
	var wg sync.WaitGroup
	for range 2 {
		wg.Go(func() { p.post(srcURL+"/check", "id", "web") })
	}
	for end := time.Now().Add(20 * time.Second); h.conns.Load() < before+2; time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("the checks do not run")
		}
	}
	for _, target := range []string{"/check", "/trust", "/browse"} {
		w := p.post(srcURL+target, append(h.trustForm("x"), "type", "ssh", "user", "app", "identityFile", "ssh/keys/deploy", "dir", "/")...)
		if target == "/browse" {
			w = p.post(srcURL+target, "type", "ssh", "host", "127.0.0.1", "port", fmt.Sprint(h.port), "user", "app", "identityFile", "ssh/keys/deploy", "dir", "/")
		}
		code(t, w, 429)
		has(t, w, "Egyszerre legfeljebb 2")
	}
	s.sources(t, "blog", obj{"type": "docker", "id": "x", "label": "X", "container": "none"})
	code(t, s.person(t, "rob", on("project", "blog", access.Admin)).post("/projects/blog/sources/check", "id", "x"), 200)
	release()
	h.stall.Store(nil)
	wg.Wait()
	code(t, p.post(srcURL+"/check", "id", "web"), 200)
}

func browseForm(h *sshHost, dir string, kv ...string) []string {
	return append([]string{"type", "ssh", "host", "127.0.0.1", "port", fmt.Sprint(h.port), "user", "app", "identityFile", "ssh/keys/deploy", "dir", dir}, kv...)
}

func TestBrowseRemote(t *testing.T) {
	needSSH(t)
	s, h, p, dir := remote(t)
	must(t, os.Mkdir(filepath.Join(dir, "nginx"), 0o700))
	// Nothing is trusted yet, and browsing does not change that.
	w := p.post(srcURL+"/browse", browseForm(h, dir)...)
	code(t, w, 200)
	has(t, w, "Ellenőrzés")
	hasNot(t, w, "web.log", "known_hosts", s.d.Settings.DataDir)
	if s.known(t) != "" || h.logins.Load() != 0 {
		t.Error("the unknown host was used")
	}
	s.trust(t, h)
	w = p.post(srcURL+"/browse", browseForm(h, dir, "id", "web")...)
	code(t, w, 200)
	has(t, w, "web.log", `data-dir="`+filepath.Join(dir, "nginx")+`"`, `data-file="`+filepath.Join(dir, "web.log")+`"`)
	hasNot(t, w, "<html")
	if r := s.lastAudit(t); r.Action != "source browse" || r.Source != "web" || r.Result != "ok" || strings.Contains(r.Args, dir) {
		t.Errorf("audit row %+v", r)
	}
	// Without a folder it starts beside the file.
	has(t, p.post(srcURL+"/browse", browseForm(h, "", "path", filepath.Join(dir, "new.log"))...), "web.log")
	has(t, p.post(srcURL+"/browse", browseForm(h, "/no/such/folder")...), "nem sikerült")

	h.reply.Store(&sshReply{stdout: "../\n./\na/b\n<img src=x>\nbad\x01name\nturn\u202egpj\nok.log\n"})
	w = p.post(srcURL+"/browse", browseForm(h, "/var")...)
	has(t, w, "ok.log", `data-file="/var/<img src=x>"`, "2 név")
	hasNot(t, w, "bad", "a/b", `data-dir="/">../<`, `data-dir="/var">`, "\u202e")
	if strings.Contains(w.Body.String(), "<img") {
		t.Error("a name is not escaped")
	}
	h.reply.Store(&sshReply{stdout: strings.Repeat("name\n", 5000)})
	w = p.post(srcURL+"/browse", browseForm(h, "/var")...)
	has(t, w, "Csak az első")
	if n := strings.Count(w.Body.String(), "data-file="); n != maxListing {
		t.Errorf("%d names", n)
	}

	logins := h.logins.Load()
	s.key(t, "vault", "other")
	for _, c := range [][]string{{"type", "docker"}, {"type", "ftp"}, {"dir", "relative"}, {"dir", "/a\nb"}, {"host", "-x"}, {"identityFile", s.paths(t, "vault").Keys() + "/other"}, {"identityFile", ""}, {"user", "-l"}, {"port", "0x"}} {
		form := browseForm(h, "/")
		for i := 0; i < len(form); i += 2 {
			if form[i] == c[0] {
				form[i+1] = c[1]
			}
		}
		if w := p.post(srcURL+"/browse", form...); w.Code != 400 || strings.Contains(w.Body.String(), "data-file") {
			t.Errorf("%q: %d %s", c, w.Code, w.Body)
		}
	}
	if h.logins.Load() != logins {
		t.Error("a refused form led to a connection")
	}
}

func TestBrowseLocal(t *testing.T) {
	s := newOffice(t)
	dir := s.logFolder(t, "shop")
	secret := t.TempDir()
	must(t, os.WriteFile(filepath.Join(secret, "secret.log"), nil, 0o600))
	must(t, os.Mkdir(filepath.Join(dir, "old"), 0o700))
	must(t, os.Symlink(secret, filepath.Join(dir, "out")))
	p := s.person(t, "paul", on("project", "shop", access.Admin))
	browse := func(want int, kv ...string) *httptest.ResponseRecorder {
		t.Helper()
		w := p.post(srcURL+"/browse", append(kv, "type", "local")...)
		code(t, w, want)
		hasNot(t, w, "secret.log")
		return w
	}
	has(t, browse(200), `data-dir="`+dir+`"`) // the granted folders
	w := browse(200, "dir", dir)
	has(t, w, "app.log", `data-dir="`+filepath.Join(dir, "old")+`"`)
	hasNot(t, w, `data-dir="`+filepath.Dir(dir)+`"`)
	has(t, browse(200, "path", filepath.Join(dir, "x.log")), "app.log")
	for _, d := range []string{"/", secret, filepath.Join(dir, "out"), filepath.Dir(dir), dir + "/../", "ssh/keys", s.d.Settings.DataDir} {
		browse(400, "dir", d)
	}
	browse(200, "path", filepath.Join(secret, "secret.log")) // only the list of granted folders
	w = s.person(t, "rob", on("project", "blog", access.Admin)).post("/projects/blog/sources/browse", "type", "local", "dir", dir)
	code(t, w, 400)
	hasNot(t, w, "app.log")
}

// A pattern in known_hosts is not the hub's to change, so its key stays.
func TestKeyBehindAPatternStaysTrusted(t *testing.T) {
	needSSH(t)
	s, h, p, _ := remote(t)
	old := h.present(t)
	line := "[127.0.0.*]:* " + strings.TrimSpace(string(ssh.MarshalAuthorizedKey((*h.hostKey.Load()).PublicKey()))) + "\n"
	must(t, os.WriteFile(s.paths(t, "shop").KnownHosts(), []byte(line), 0o600))
	now := h.present(t)
	w := p.post(srcURL+"/trust", h.trustForm(now, "changed", "yes")...)
	code(t, w, 200)
	has(t, w, "rendben", old, now, "a régi kulcs is érvényben maradt")
	for _, r := range s.audit(t) {
		if r.Action != "host key trust" {
			continue
		}
		if strings.Contains(r.Args, "replaced=") || !strings.Contains(r.Args, "kept="+old) {
			t.Errorf("audit row %+v", r)
		}
		return
	}
	t.Error("no audit row")
}

func TestTimeoutAfterTrusting(t *testing.T) {
	needSSH(t)
	s, h, p, _ := remote(t)
	key := h.present(t)
	stall := make(chan struct{})
	defer close(stall)
	// The key is given; the connection after it gets no answer.
	first := sync.OnceFunc(func() { h.stall.Store(&stall) })
	h.asked.Store(&first)
	s.remoteWait = 2 * time.Second
	w := p.post(srcURL+"/trust", h.trustForm(key)...)
	code(t, w, 200)
	has(t, w, "nem válaszolt", "A kulcsot elfogadtad")
	if s.known(t) == "" {
		t.Error("the key is not trusted")
	}
}

func TestKeyscanHintNamesThePort(t *testing.T) {
	_, h, p, _ := remote(t)
	has(t, p.post(srcURL+"/check", "id", "web"), fmt.Sprintf("ssh-keyscan -p %d localhost", h.port))
}

func TestBrowseReadsTheRightsAfterTheHostAnswers(t *testing.T) {
	needSSH(t)
	s, h, p, dir := remote(t)
	s.trust(t, h)
	lose := sync.OnceFunc(func() {
		sc := store.Scope{Kind: "project", ID: "shop"}
		m, _ := s.st.Members(sc)
		if err := s.st.DeleteMember(sc, m[0].ID); err != nil {
			t.Error(err)
		}
	})
	h.asked.Store(&lose)
	w := p.post(srcURL+"/browse", browseForm(h, dir)...)
	code(t, w, 404)
	hasNot(t, w, "web.log")
}

func TestBrowseIsAuditedUnderASourceOfTheProject(t *testing.T) {
	s, h, p, _ := remote(t)
	s.sources(t, "blog", sshSource("other"))
	for _, c := range []struct {
		field, id, source string
	}{{"id", "web", "web"}, {"old", "web", "web"}, {"id", "other", ""}, {"old", "nope", ""}, {"id", "", ""}} {
		p.post(srcURL+"/browse", browseForm(h, "/", c.field, c.id)...)
		if r := s.lastAudit(t); r.Action != "source browse" || r.Source != c.source || strings.Contains(r.Args, "unsaved source") != (c.source == "") {
			t.Errorf("%s=%q: audit row %+v", c.field, c.id, r)
		}
	}
}

func TestBrowseRefusesABadPortBesideOtherErrors(t *testing.T) {
	_, h, p, _ := remote(t)
	for _, port := range []string{"0x", "0", "ssh", "99999999999999999999"} {
		form := browseForm(h, "/", "label", "a\x01b")
		form[5] = port
		w := p.post(srcURL+"/browse", form...)
		code(t, w, 400)
		has(t, w, lang.Pick(lang.Hungarian, msgPort))
	}
}
