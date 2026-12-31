package project

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"

	"github.com/skromesch/mcplogview-go/internal/config"
	"github.com/skromesch/mcplogview-go/internal/configure"
)

// The entries are those of the file, with the reasons Load gives.
func TestReadSources(t *testing.T) {
	e := newEnv(t)
	f, err := ReadSources(e.p, e.g)
	if err != nil || len(f.Entries) != 0 || f.Digest != "" || !f.Editable {
		t.Errorf("no file: %+v %v", f, err)
	}

	bad := with(sshSrc, "id", "bad", "user", "-x")
	local := obj{"type": "local", "id": "app", "label": "App", "path": filepath.Join(e.logs, "app.log")}
	e.write(e.p.Config(), mustJSON(t, obj{"sources": []obj{with(sshSrc, "id", "web", "disabled", true), bad, local, with(local, "label", "Again"), with(local, "id", "")}}))
	f, err = ReadSources(e.p, e.g)
	if err != nil || len(f.Entries) != 5 || !f.Editable || f.Digest != digest(t, e.p) {
		t.Fatalf("%+v %v", f, err)
	}
	_, issues, err := Load(e.p, e.g)
	if err != nil {
		t.Fatal(err)
	}
	for _, en := range f.Entries {
		if en.Refused != "" {
			if len(issues) == 0 || issues[0].ID != en.ID || issues[0].Msg != en.Refused {
				t.Fatalf("%+v does not match the issues %+v", en, issues)
			}
			issues = issues[1:]
		}
	}
	if len(issues) != 0 {
		t.Errorf("issues without an entry: %+v", issues)
	}
	web := f.Entries[0]
	if web.Refused != "" || !web.Source.Disabled || web.Source.IdentityFile != "ssh/keys/id" || web.Source.Isolated || !web.Checked.Isolated || !filepath.IsAbs(web.Checked.IdentityFile) {
		t.Errorf("the first entry %+v", web)
	}
	if f.Entries[1].Checked != (config.Source{}) || f.Entries[1].Source.User != "-x" {
		t.Errorf("the refused entry %+v", f.Entries[1])
	}

	// An entry that does not decode keeps the whole file from being edited.
	e.write(e.p.Config(), `{"sources":[{"id":"x","label":"X","port":"y"},null]}`)
	f, err = ReadSources(e.p, e.g)
	if err != nil || len(f.Entries) != 2 || f.Editable || f.Entries[0].ID != "x" || f.Entries[0].Refused != msgFormat {
		t.Errorf("%+v %v", f, err)
	}
	if Edit(e.p, f.Digest, func(*configure.File) error { return nil }) == nil {
		t.Error("Edit takes the file")
	}
	e.write(e.p.Config(), "{")
	if f, err = ReadSources(e.p, e.g); err == nil || f.Digest == "" || f.Editable {
		t.Errorf("a broken file: %+v %v", f, err)
	}
}

func TestCheckDir(t *testing.T) {
	e := newEnv(t)
	sub := filepath.Join(e.logs, "sub")
	if err := os.Mkdir(sub, 0o700); err != nil {
		t.Fatal(err)
	}
	e.link(e.secret, filepath.Join(e.logs, "out"))
	for _, dir := range []string{e.logs, sub, sub + "/.."} {
		s, err := CheckDir(e.p, e.g, dir)
		if want := (config.Source{Type: config.SourceLocal, Root: e.logs, Path: filepath.Clean(dir), Forbidden: e.p.dataDir()}); err != nil || !reflect.DeepEqual(s, want) {
			t.Errorf("%s: %+v %v", dir, s, err)
		}
	}
	for _, dir := range []string{"", "/", e.secret, filepath.Join(e.logs, "out"), filepath.Join(e.logs, ".."), filepath.Join(e.logs, "app.log"),
		filepath.Join(e.logs, "missing"), e.p.Root, e.p.Keys(), sub + "\x00"} {
		s, err := CheckDir(e.p, e.g, dir)
		if err == nil {
			t.Errorf("%q is accepted: %+v", dir, s)
		} else if strings.Contains(err.Error(), "/") {
			t.Errorf("%q: the error names a path: %v", dir, err)
		}
	}
}

func TestKnownHostsKeys(t *testing.T) {
	e := newEnv(t)
	if k, err := ReadKnownHosts(e.p); err != nil || len(k.Keys("10.0.0.5", 22)) != 0 {
		t.Errorf("no file: %+v %v", k, err)
	}
	a, b, c := newSigner(t, "").PublicKey(), newSigner(t, "ecdsa").PublicKey(), newSigner(t, "").PublicKey()
	line := func(k HostKey) string { return k.Line + "\n" }
	e.write(e.p.KnownHosts(), line(hostKey("10.0.0.5", 22, a))+"# note\n"+line(hostKey("10.0.0.5", 22, b))+line(hostKey("shop.example", 2222, c))+
		"@revoked "+line(hostKey("10.0.0.5", 22, c))+"@cert-authority * "+string(ssh.MarshalAuthorizedKey(c)))
	k, err := ReadKnownHosts(e.p)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := k.Keys("10.0.0.5", 0), []HostKey{hostKey("10.0.0.5", 22, a), hostKey("10.0.0.5", 22, b)}; !reflect.DeepEqual(got, want) {
		t.Errorf("%+v", got)
	}
	if got, want := k.Keys("Shop.Example", 2222), []HostKey{hostKey("shop.example", 2222, c)}; !reflect.DeepEqual(got, want) {
		t.Errorf("%+v", got)
	}
	for _, p := range []int{22, 2223, 70000} {
		if got := k.Keys("shop.example", p); len(got) != 0 {
			t.Errorf("port %d: %+v", p, got)
		}
	}
}
