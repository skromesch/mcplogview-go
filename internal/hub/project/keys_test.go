package project

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"testing"

	"golang.org/x/crypto/ssh"

	"github.com/skromesch/mcplogview-go/internal/hub/lang"
)

func ed25519PEM(t *testing.T, passphrase string) []byte {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	block, err := ssh.MarshalPrivateKey(priv, "")
	if passphrase != "" {
		block, err = ssh.MarshalPrivateKeyWithPassphrase(priv, "", []byte(passphrase))
	}
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(block)
}

func perm(t *testing.T, path string, want os.FileMode) {
	t.Helper()
	st, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && st.Mode().Perm() != want {
		t.Errorf("%s has mode %v, want %v", filepath.Base(path), st.Mode().Perm(), want)
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// sshKeygen asks ssh-keygen for the public key; ok is false when missing.
func sshKeygen(t *testing.T, path string) (pub string, ok bool) {
	t.Helper()
	bin, err := exec.LookPath("ssh-keygen")
	if err != nil {
		return "", false
	}
	out, err := exec.Command(bin, "-y", "-P", "", "-f", path).CombinedOutput()
	if err != nil {
		t.Fatalf("ssh-keygen refuses the stored key: %s", out)
	}
	return strings.TrimSpace(string(out)), true
}

func TestAddKeyModes(t *testing.T) {
	e := newEnv(t)
	if err := os.RemoveAll(filepath.Join(e.p.Root, "ssh")); err != nil {
		t.Fatal(err)
	}
	text := ed25519PEM(t, "")
	k, err := AddKey(e.p, "deploy", text)
	if err != nil {
		t.Fatal(err)
	}
	perm(t, e.p.Keys(), 0o700)
	perm(t, filepath.Join(e.p.Keys(), "deploy"), 0o600)
	if k.Name != "deploy" || k.Type != "ssh-ed25519" || !strings.HasPrefix(k.Fingerprint, "SHA256:") ||
		!strings.HasPrefix(k.PublicKey, "ssh-ed25519 ") || len(k.UsedBy) != 0 {
		t.Errorf("unexpected info: %+v", k)
	}
	if got := readFile(t, filepath.Join(e.p.Keys(), "deploy")); got != string(text) {
		t.Error("the key was changed")
	}
}

func TestAddKeyTightensFolders(t *testing.T) {
	for name, add := range map[string]func(Paths) error{
		"add":      func(p Paths) error { _, err := AddKey(p, "k", ed25519PEM(t, "")); return err },
		"generate": func(p Paths) error { _, err := GenerateKey(p, "k"); return err },
	} {
		e := newEnv(t)
		dirs := []string{filepath.Dir(e.p.Keys()), e.p.Keys()}
		for _, dir := range dirs {
			if err := os.Chmod(dir, 0o755); err != nil {
				t.Fatal(err)
			}
		}
		if err := add(e.p); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		for _, dir := range dirs {
			perm(t, dir, 0o700)
		}
	}
}

func TestAddKeyNormalizes(t *testing.T) {
	e := newEnv(t)
	text := ed25519PEM(t, "")
	crlf := bytes.ReplaceAll(bytes.TrimSpace(text), []byte("\n"), []byte("\r\n"))
	spaced := append([]byte("\r\n \n"), bytes.ReplaceAll(text, []byte("\n"), []byte(" \n"))...)
	for name, in := range map[string][]byte{"crlf": crlf, "spaced": spaced, "nofinal": bytes.TrimSpace(text)} {
		k, err := AddKey(e.p, name, in)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		path := filepath.Join(e.p.Keys(), name)
		if readFile(t, path) != string(text) {
			t.Errorf("%s: not stored normalized", name)
		}
		if pub, ok := sshKeygen(t, path); ok && pub != k.PublicKey {
			t.Errorf("%s: public key %q, ssh-keygen says %q", name, k.PublicKey, pub)
		}
	}
}

func TestAddKeyTypes(t *testing.T) {
	e := newEnv(t)
	rk, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	ek, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	ec, err := x509.MarshalECPrivateKey(ek)
	if err != nil {
		t.Fatal(err)
	}
	p8, err := x509.MarshalPKCS8PrivateKey(rk)
	if err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		block *pem.Block
		typ   string
	}{
		"rsa":   {&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(rk)}, "ssh-rsa"},
		"ec":    {&pem.Block{Type: "EC PRIVATE KEY", Bytes: ec}, "ecdsa-sha2-nistp256"},
		"pkcs8": {&pem.Block{Type: "PRIVATE KEY", Bytes: p8}, "ssh-rsa"},
	} {
		k, err := AddKey(e.p, name, pem.EncodeToMemory(tc.block))
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if k.Type != tc.typ {
			t.Errorf("%s: type %q", name, k.Type)
		}
		if pub, ok := sshKeygen(t, filepath.Join(e.p.Keys(), name)); ok && pub != k.PublicKey {
			t.Errorf("%s: public key differs from ssh-keygen", name)
		}
	}
}

func TestAddKeyRefuses(t *testing.T) {
	e := newEnv(t)
	good := ed25519PEM(t, "")
	signer, err := ssh.ParsePrivateKey(good)
	if err != nil {
		t.Fatal(err)
	}
	legacy := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: []byte("SECRETBYTES"),
		Headers: map[string]string{"Proc-Type": "4,ENCRYPTED", "DEK-Info": "AES-128-CBC,00"}})
	pkcs8 := pem.EncodeToMemory(&pem.Block{Type: "ENCRYPTED PRIVATE KEY", Bytes: []byte("SECRETBYTES")})
	_, edKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	ed8, err := x509.MarshalPKCS8PrivateKey(edKey)
	if err != nil {
		t.Fatal(err)
	}
	enc := "jelszavas kulcs nem használható"
	for name, tc := range map[string]struct {
		key  string
		text []byte
		want string
	}{
		"encrypted":        {"k", ed25519PEM(t, "pw"), enc},
		"encrypted legacy": {"k", legacy, enc},
		"encrypted pkcs8":  {"k", pkcs8, enc},
		"public":           {"k", ssh.MarshalAuthorizedKey(signer.PublicKey()), ""},
		"garbage":          {"k", []byte("SECRETTEXT"), ""},
		"unknown block":    {"k", pem.EncodeToMemory(&pem.Block{Type: "SECRETTYPE", Bytes: []byte("x")}), ""},
		"empty":            {"k", nil, ""},
		"text before":      {"k", append([]byte("SECRETTEXT\n"), good...), ""},
		"pkcs8 ed25519":    {"k", pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: ed8}), errKeyInvalid.Error()},
		"malformed block":  {"k", append([]byte("-----BEGIN HIDDEN TEXT\nsecret\n"), good...), errKeyInvalid.Error()},
		"malformed header": {"k", append([]byte("-----BEGIN HIDDEN TEXT-----\nsecret\n"), good...), errKeyInvalid.Error()},
		"two keys":         {"k", append(bytes.Clone(good), good...), ""},
		"too big":          {"k", append(bytes.Clone(good), bytes.Repeat([]byte("\n"), 64<<10)...), ""},
		"parent":           {"../k", good, ""},
		"dotfile":          {".k", good, ""},
		"no name":          {"", good, ""},
		"newline in name":  {"k\n", good, ""},
		"long name":        {strings.Repeat("k", 65), good, ""},
		"existing":         {"id", good, ""},
	} {
		_, err := AddKey(e.p, tc.key, tc.text)
		if err == nil {
			t.Errorf("%s: accepted", name)
			continue
		}
		e.noPath(err.Error())
		if tc.want != "" && lang.Pick(lang.Hungarian, err.Error()) != lang.Pick(lang.Hungarian, tc.want) {
			t.Errorf("%s: %q", name, err)
		}
		if strings.Contains(err.Error(), "SECRET") || strings.Contains(err.Error(), "AAAA") {
			t.Errorf("%s: error shows the content: %q", name, err)
		}
	}
	if got := readFile(t, filepath.Join(e.p.Keys(), "id")); got != "key" {
		t.Error("an existing key was overwritten")
	}
	if ents, _ := os.ReadDir(e.p.Keys()); len(ents) != 1 {
		t.Errorf("left behind: %v", ents)
	}
}

func TestKeysNeverFollowLinks(t *testing.T) {
	e := newEnv(t)
	outside := filepath.Join(e.other.Keys(), "stolen")
	e.link(outside, filepath.Join(e.p.Keys(), "dangling"))
	if _, err := GenerateKey(e.p, "dangling"); err == nil {
		t.Error("a link was accepted as free name")
	}
	if _, err := os.Lstat(outside); err == nil {
		t.Error("written through a link")
	}
	// A key of another project behind a link is not described.
	if _, err := AddKey(e.other, "stolen", ed25519PEM(t, "")); err != nil {
		t.Fatal(err)
	}
	ks, err := Keys(e.p)
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range ks {
		if k.PublicKey != "" || k.Type != "" {
			t.Errorf("described through a link: %+v", k)
		}
	}
	if err := DeleteKey(e.p, "dangling"); err != nil {
		t.Error(err)
	}
	if _, err := os.Lstat(outside); err != nil {
		t.Error("the target of the link was deleted")
	}

	for _, dir := range []string{e.p.Keys(), filepath.Dir(e.p.Keys())} {
		if err := os.RemoveAll(dir); err != nil {
			t.Fatal(err)
		}
		target := e.other.Keys()
		if filepath.Base(dir) == "ssh" {
			target = filepath.Dir(target)
		}
		e.link(target, dir)
		if _, err := GenerateKey(e.p, "new"); err == nil {
			t.Errorf("%s: written through a linked folder", filepath.Base(dir))
		} else {
			e.noPath(err.Error())
		}
		if _, err := Keys(e.p); err == nil {
			t.Errorf("%s: listed through a linked folder", filepath.Base(dir))
		}
		if err := DeleteKey(e.p, "stolen"); err == nil {
			t.Errorf("%s: deleted through a linked folder", filepath.Base(dir))
		}
	}
	if _, err := os.Lstat(filepath.Join(e.other.Keys(), "new")); err == nil {
		t.Error("the other project got a key")
	}
}

func TestConcurrentAddKeepsOne(t *testing.T) {
	e := newEnv(t)
	const n = 8
	texts, errs := make([][]byte, n), make([]error, n)
	for i := range texts {
		texts[i] = ed25519PEM(t, "")
	}
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() { _, errs[i] = AddKey(e.p, "same", texts[i]) })
	}
	wg.Wait()
	won := -1
	for i, err := range errs {
		if err == nil {
			if won >= 0 {
				t.Fatal("two uploads succeeded")
			}
			won = i
		}
	}
	if won < 0 || readFile(t, filepath.Join(e.p.Keys(), "same")) != string(texts[won]) {
		t.Error("the stored key is not the one that succeeded")
	}
}

func TestKeysList(t *testing.T) {
	e := newEnv(t)
	if ks, err := Keys(Paths{Root: t.TempDir()}); err != nil || len(ks) != 0 {
		t.Errorf("no folder: %v %v", ks, err)
	}
	made, err := GenerateKey(e.p, "b")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := GenerateKey(e.p, "a"); err != nil {
		t.Fatal(err)
	}
	e.write(filepath.Join(e.p.Keys(), "locked"), string(ed25519PEM(t, "pw")))
	e.write(filepath.Join(e.p.Keys(), ".hidden"), "x")
	e.write(filepath.Join(e.p.Keys(), "dir", "x"), "x")
	ks, err := Keys(e.p)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, k := range ks {
		names = append(names, k.Name)
	}
	eq(t, names, []string{"a", "b", "id", "locked"})
	if !reflect.DeepEqual(ks[1], made) {
		t.Errorf("listed %+v, generated %+v", ks[1], made)
	}
	if ks[2].Type != "" || ks[3].Type != "" {
		t.Error("unusable files must have no type")
	}
	if pub, ok := sshKeygen(t, filepath.Join(e.p.Keys(), "b")); ok && pub != made.PublicKey {
		t.Error("the generated key differs for ssh-keygen")
	}
}

func usedBy(t *testing.T, p Paths, name string) []string {
	t.Helper()
	ks, err := Keys(p)
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range ks {
		if k.Name == name {
			return k.UsedBy
		}
	}
	t.Fatalf("%s is not listed", name)
	return nil
}

func TestDeleteUsedKey(t *testing.T) {
	e := newEnv(t)
	abs := filepath.Join(e.p.Keys(), "id")
	src := func(key string, kv ...any) obj { return with(with(sshSrc, "identityFile", key), kv...) }
	for name, tc := range map[string]struct {
		cfg  any
		want []string
	}{
		"source":            {obj{"sources": []obj{src("ssh/keys/id", "id", "web")}}, []string{"web"}},
		"disabled source":   {obj{"sources": []obj{src("ssh/keys/id", "id", "web", "disabled", true)}}, []string{"web"}},
		"absolute":          {obj{"sources": []obj{src(abs, "id", "web")}}, []string{"web"}},
		"dots":              {obj{"sources": []obj{src("./ssh/../ssh/keys//id", "id", "web")}}, []string{"web"}},
		"refused source":    {obj{"sources": []obj{src("ssh/keys/id", "id", "web", "user", "-x")}}, []string{"web"}},
		"undecodable":       {obj{"sources": []obj{src("ssh/keys/id", "id", "web", "port", "x")}}, []string{"web"}},
		"repeated key":      {`{"sources":[{"id":"web","identityFile":"ssh/keys/id","IDENTITYFILE":null}]}`, []string{"web"}},
		"plugin":            {obj{"plugins": []obj{goodPlugin}}, []string{"good"}},
		"disabled plugin":   {obj{"plugins": []obj{with(goodPlugin, "enabled", false)}}, []string{"good"}},
		"plugin w/o allow":  {obj{"plugins": []obj{with(goodPlugin, "allow", []string{})}}, []string{"good"}},
		"repeated ssh":      {`{"plugins":[{"name":"p","ssh":{"identityFile":"ssh/keys/id"},"ssh":{"user":"x"}}]}`, []string{"p"}},
		"source and plugin": {obj{"sources": []obj{src("ssh/keys/id", "id", "web")}, "plugins": []obj{goodPlugin}}, []string{"web", "good"}},
	} {
		raw, ok := tc.cfg.(string)
		if !ok {
			raw = mustJSON(t, tc.cfg)
		}
		e.write(e.p.Config(), raw)
		if err := DeleteKey(e.p, "id"); !errors.Is(err, ErrKeyInUse) {
			t.Fatalf("%s: %v", name, err)
		}
		if got := usedBy(t, e.p, "id"); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: used by %v", name, got)
		}
	}

	// Another key of the same project and a same-named key of another project.
	e.write(filepath.Join(e.p.Keys(), "id2"), "key")
	e.write(e.p.Config(), mustJSON(t, obj{"sources": []obj{src("ssh/keys/id2"), src(filepath.Join(e.other.Keys(), "id"))}}))
	if err := DeleteKey(e.p, "id"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(abs); err == nil {
		t.Error("still there")
	}
}

func TestKeyUsedThroughLink(t *testing.T) {
	e := newEnv(t)
	e.link("id", filepath.Join(e.p.Keys(), "alias"))
	e.write(e.p.Config(), mustJSON(t, obj{"sources": []obj{with(sshSrc, "identityFile", "ssh/keys/alias")}}))
	for _, name := range []string{"id", "alias"} {
		if err := DeleteKey(e.p, name); !errors.Is(err, ErrKeyInUse) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestDeleteKeyRefuses(t *testing.T) {
	e := newEnv(t)
	e.write(filepath.Join(e.p.Keys(), "dir", "x"), "x")
	e.write(filepath.Join(e.p.Root, "ssh", "known_hosts"), "")
	for _, name := range []string{"missing", "dir", "", "..", "../known_hosts", "dir/x"} {
		err := DeleteKey(e.p, name)
		if err == nil {
			t.Errorf("%q: deleted", name)
			continue
		}
		e.noPath(err.Error())
	}
	for _, raw := range []string{"{", "[]", `{"sources":{}}`, `{"plugins":"x"}`} {
		e.write(e.p.Config(), raw)
		err := DeleteKey(e.p, "id")
		if err == nil {
			t.Fatalf("deleted with the config %s", raw)
		}
		e.noPath(err.Error())
		if ks, err := Keys(e.p); err != nil || len(ks) != 1 {
			t.Errorf("the list must still work: %v %v", ks, err)
		}
	}
}
