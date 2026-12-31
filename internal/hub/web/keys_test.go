package web

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"mime/multipart"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"

	"github.com/skromesch/mcplogview-go/internal/config"
	"github.com/skromesch/mcplogview-go/internal/hub/access"
)

func containerSource(name string) config.Source {
	return config.Source{Type: config.SourceDocker, ID: "x", Label: "X", Container: name}
}

func privateKey(t *testing.T, passphrase string) (text, public string) {
	t.Helper()
	_, k, err := ed25519.GenerateKey(rand.Reader)
	must(t, err)
	block, err := ssh.MarshalPrivateKey(k, "")
	if passphrase != "" {
		block, err = ssh.MarshalPrivateKeyWithPassphrase(k, "", []byte(passphrase))
	}
	must(t, err)
	s, err := ssh.NewSignerFromKey(k)
	must(t, err)
	return string(pem.EncodeToMemory(block)), strings.TrimSpace(string(ssh.MarshalAuthorizedKey(s.PublicKey())))
}

// upload sends the form with a file, as a browser does.
func (p *person) upload(target, file string, kv ...string) *httptest.ResponseRecorder {
	p.t.Helper()
	var b bytes.Buffer
	m := multipart.NewWriter(&b)
	for i, v := range append([]string{"csrf", p.csrf}, kv...) {
		if i%2 == 1 {
			must(p.t, m.WriteField(append([]string{"csrf", p.csrf}, kv...)[i-1], v))
		}
	}
	f, err := m.CreateFormFile("file", "id_ed25519")
	must(p.t, err)
	_, err = f.Write([]byte(file))
	must(p.t, err)
	must(p.t, m.Close())
	r := httptest.NewRequest("POST", target, &b)
	r.Header.Set("Content-Type", m.FormDataContentType())
	for _, c := range p.cookies {
		r.AddCookie(c)
	}
	w := httptest.NewRecorder()
	p.h.ServeHTTP(w, r)
	noMarks(p.t, target, w.Body.String())
	return w
}

func TestKeysPage(t *testing.T) {
	const target = "/projects/shop/keys"
	s := newOffice(t)
	p := s.person(t, "paul", on("project", "shop", access.Admin))
	// body returns the secret part of a key.
	body := func(text string) string { return strings.Split(text, "\n")[2] }
	var secrets []string
	see := func(w *httptest.ResponseRecorder, want int) *httptest.ResponseRecorder {
		t.Helper()
		code(t, w, want)
		hasNot(t, w, append(secrets, "PRIVATE KEY")...)
		return w
	}
	see(p.get(target), 200)

	pasted, pastedPub := privateKey(t, "")
	uploaded, uploadedPub := privateKey(t, "")
	locked, _ := privateKey(t, "pw")
	secrets = []string{body(pasted), body(uploaded), body(locked)}
	redirect(t, see(p.post(target, "name", "deploy", "key", strings.ReplaceAll(pasted, "\n", "\r\n")), 303), target+"?done=key-added")
	if r := s.lastAudit(t); r.Action != "key add" || r.Project != "shop" || !strings.Contains(r.Args, `name="deploy"`) || !strings.Contains(r.Args, "SHA256:") {
		t.Errorf("audit row %+v", r)
	}
	redirect(t, see(p.upload(target, uploaded, "name", "backup", "key", ""), 303), target+"?done=key-added")
	redirect(t, see(p.post(target+"/generate", "name", "fresh"), 303), target+"?done=key-generated")
	if r := s.lastAudit(t); r.Action != "key generate" || !strings.Contains(r.Args, `name="fresh"`) {
		t.Errorf("audit row %+v", r)
	}
	w := see(p.get(target+"?done=key-generated"), 200)
	has(t, w, pastedPub, uploadedPub, "deploy", "backup", "fresh", "data-copy", "ssh-ed25519", "SHA256:")
	checkPage(t, "keys", w)

	for name, c := range map[string]struct {
		w   *httptest.ResponseRecorder
		msg string
	}{
		"passphrase":  {p.post(target, "name", "x", "key", locked), "Jelszavas kulcs"},
		"rubbish":     {p.post(target, "name", "x", "key", "my secret words"), "nem használható"},
		"public half": {p.post(target, "name", "x", "key", pastedPub), "nem használható"},
		"taken":       {p.post(target, "name", "deploy", "key", uploaded), "már van ilyen nevű kulcs"},
		"name":        {p.post(target, "name", "../x", "key", uploaded), "kulcs neve"},
		"nothing":     {p.post(target, "name", "x"), "illeszd be"},
		"both":        {p.upload(target, uploaded, "name", "x", "key", pasted), "egyiket"},
		"too large":   {p.upload(target, strings.Repeat("a", 70<<10), "name", "x"), "64 KB"},
		"generate":    {p.post(target+"/generate", "name", "deploy"), "már van ilyen nevű kulcs"},
	} {
		see(c.w, 400)
		if !strings.Contains(strings.ToLower(c.w.Body.String()), strings.ToLower(c.msg)) {
			t.Errorf("%s: %s", name, c.w.Body)
		}
		hasNot(t, c.w, "my secret words", strings.Repeat("a", 100))
	}

	s.sources(t, "shop", sshSource("web"))
	w = see(p.get(target), 200)
	has(t, w, "web")
	see(p.post(target+"/delete", "name", "deploy"), 409)
	w = see(p.post(target+"/delete", "name", "deploy", "confirm", "yes"), 409)
	has(t, w, "használja, ezért nem törölhető")
	w = see(p.post(target+"/delete", "name", "backup"), 200)
	has(t, w, "backup", `name="confirm"`)
	if _, err := os.Stat(filepath.Join(s.paths(t, "shop").Keys(), "backup")); err != nil {
		t.Error("deleted without a confirmation")
	}
	redirect(t, p.post(target+"/delete", "name", "backup", "confirm", "yes"), target+"?done=key-deleted")
	if r := s.lastAudit(t); r.Action != "key delete" || !strings.Contains(r.Args, `name="backup"`) {
		t.Errorf("audit row %+v", r)
	}
	hasNot(t, p.get(target), "backup")
	see(p.post(target+"/delete", "name", "backup", "confirm", "yes"), 404)
	see(p.post(target+"/delete", "name", "../../mcplogview.json", "confirm", "yes"), 404)

	for _, secret := range append(secrets, "PRIVATE KEY", "my secret words") {
		if strings.Contains(s.log.String(), secret) {
			t.Error("the log has a key")
		}
		for _, r := range s.audit(t) {
			if strings.Contains(r.Args, secret) {
				t.Errorf("audit row %+v", r)
			}
		}
	}
}

// A source that waited for its key works once the key is there.
func TestNewKeyIsInEffect(t *testing.T) {
	s := newOffice(t)
	s.sources(t, "shop", sshSource("web"))
	p := s.person(t, "paul", on("project", "shop", access.Admin))
	if got := s.served(t, p, "shop"); strings.Contains(got, "web") {
		t.Fatalf("served without a key: %s", got)
	}
	redirect(t, p.post("/projects/shop/keys/generate", "name", "deploy"), "/projects/shop/keys?done=key-generated")
	if got := s.served(t, p, "shop"); !strings.Contains(got, "web") {
		t.Errorf("not served: %s", got)
	}
}

func TestKeyStorageFailure(t *testing.T) {
	const target = "/projects/shop/keys"
	s := newOffice(t)
	s.key(t, "shop", "deploy")
	p := s.person(t, "paul", on("project", "shop", access.Admin))
	private, _ := privateKey(t, "")
	dir := s.paths(t, "shop").Keys()
	must(t, os.RemoveAll(dir))
	must(t, os.WriteFile(dir, nil, 0o600)) // not a folder
	for _, w := range []*httptest.ResponseRecorder{
		p.post(target, "name", "x", "key", private), p.post(target+"/generate", "name", "x"), p.post(target+"/delete", "name", "deploy", "confirm", "yes"),
	} {
		code(t, w, 500)
		has(t, w, "ssh mappája nem használható")
	}
	if n := strings.Count(s.log.String(), "ssh mappája nem használható"); n != 3 {
		t.Errorf("%d lines in the log: %s", n, s.log)
	}
	if len(s.audit(t)) != 0 || strings.Contains(s.log.String(), "PRIVATE") {
		t.Error("audited, or a key in the log")
	}
}

func TestServersOfRefusedSourcesAreListed(t *testing.T) {
	s := newOffice(t)
	s.sources(t, "shop", sshSource("web", "host", "10.0.0.5", "port", 2222), sshSource("db", "host", "", "port", 1)) // their key is missing
	has(t, s.person(t, "paul", on("project", "shop", access.Admin)).get("/projects/shop/keys"), "10.0.0.5:2222")
}
