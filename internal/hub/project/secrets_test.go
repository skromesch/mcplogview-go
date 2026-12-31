package project

import (
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/skromesch/mcplogview-go/internal/config"
	"github.com/skromesch/mcplogview-go/internal/hub/store"
)

const secretToken = "MARK-token-0123456789"

var apiPlugin = obj{"name": "bad", "allow": []string{"http"}, "http": apiBlock}
var apiBlock = obj{"baseURL": "https://api.example/v1", "tokenFile": "secrets/token"}

func testCA(t *testing.T) []byte {
	t.Helper()
	s := httptest.NewTLSServer(http.NotFoundHandler())
	defer s.Close()
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: s.Certificate().Raw})
}

func TestPluginHTTPRules(t *testing.T) {
	e := newEnv(t)
	e.must(SetCA(e.p, "ca.pem", testCA(t)))
	e.write(filepath.Join(e.p.Secrets(), "text"), "MARK")
	e.write(filepath.Join(e.other.Secrets(), "token"), "MARK")
	outside := filepath.Join(e.secret, "app.log")
	e.link(outside, filepath.Join(e.p.Secrets(), "out"))
	e.must(os.Mkdir(filepath.Join(e.p.Secrets(), "dir"), 0o700))

	// The token may be missing until somebody sets it.
	c, issues := e.load(obj{"plugins": []any{with(apiPlugin, "http", with(apiBlock, "caFile", "secrets/ca.pem"))}})
	if len(issues) != 0 || len(c.Plugins) != 1 {
		t.Fatalf("%+v %+v", c.Plugins, issues)
	}
	eq(t, *c.Plugins[0].HTTP, config.PluginHTTP{BaseURL: "https://api.example/v1", TokenFile: "token", CAFile: "ca.pem", Folder: filepath.Join(e.real(e.p.Root), "secrets"), HideAddress: true})

	for _, file := range []any{"token", "/etc/passwd", "~/token", "secrets", "secrets/", "secrets//token", "./secrets/token", "secrets/../ssh/keys/id", "secrets/x/y", "secrets/.token", "secrets/a b", `secrets\token`, "SECRETS/token",
		"ssh/keys/id", filepath.Join(e.p.Secrets(), "text"), "../" + filepath.Base(e.other.Root) + "/secrets/token", "secrets/" + strings.Repeat("a", 65), "secrets/out", "secrets/dir", "secrets/a\x00"} {
		e.refusePlugin(with(apiPlugin, "http", with(apiBlock, "tokenFile", file)), "tokenFile")
		e.refusePlugin(with(apiPlugin, "http", with(apiBlock, "caFile", file)), "caFile")
	}
	for _, file := range []string{"secrets/missing", "secrets/text"} {
		e.refusePlugin(with(apiPlugin, "http", with(apiBlock, "caFile", file)), "caFile")
	}
	for _, base := range []any{nil, "", "ftp://api.example", "https://me:MARK@api.example", "https://api.example?x", "https://api.example/../x"} {
		e.refusePlugin(with(apiPlugin, "http", with(apiBlock, "baseURL", base)), "baseURL")
	}
	e.refusePlugin(with(apiPlugin, "http", nil), "http")
	e.refusePlugin(with(apiPlugin, "http", with(apiBlock, "baseURL", 5)))

	// Without the capability the block has no effect.
	c, issues = e.load(obj{"plugins": []any{with(apiPlugin, "allow", nil, "http", obj{"baseURL": "x", "tokenFile": "/etc/passwd"})}})
	if len(issues) != 0 || c.Plugins[0].HTTP != nil {
		t.Errorf("%+v %+v", c.Plugins, issues)
	}

	// A folder that is a link is none of the project's.
	e.must(os.RemoveAll(e.p.Secrets()))
	e.link(e.other.Secrets(), e.p.Secrets())
	e.refusePlugin(apiPlugin, "tokenFile")
	if err := SetToken(e.p, "token", []byte(secretToken)); !errors.Is(err, ErrStorage) {
		t.Errorf("%v", err)
	}
	if err := DeleteToken(e.p, "token"); err == nil {
		t.Error("deleted through a link")
	}
	eq(t, readFile(t, filepath.Join(e.other.Secrets(), "token")), "MARK")
}

func TestHTTPBlockKeys(t *testing.T) {
	for _, text := range []string{
		`{"name":"p","http":{"baseurl":"x"}}`, `{"name":"p","http":{"tokenFile":"a","tokenFile":"b"}}`, `{"name":"p","HTTP":{}}`, `{"name":"p","http":{"tokenfile":"x"}}`,
	} {
		if _, _, err := ParsePluginBlock(text); err == nil {
			t.Errorf("%s was accepted", text)
		}
	}
	if _, _, err := ParsePluginBlock(`{"name":"p","http":{"baseURL":"x"},"opts":{"baseurl":1}}`); err != nil {
		t.Error(err)
	}
}

func TestTokens(t *testing.T) {
	e := newEnv(t)
	file := filepath.Join(e.p.Secrets(), "token")
	since := func() time.Time {
		t.Helper()
		at, err := TokenSince(e.p, "token")
		e.must(err)
		return at
	}
	if !since().IsZero() {
		t.Error("a token that nobody set")
	}
	if err := DeleteToken(e.p, "token"); !errors.Is(err, ErrNoToken) {
		t.Errorf("%v", err)
	}
	e.must(SetToken(e.p, "token", []byte("  "+secretToken+"\r\n")))
	eq(t, readFile(t, file), secretToken+"\n")
	perm(t, e.p.Secrets(), 0o700)
	perm(t, file, 0o600)
	if d := time.Since(since()); d < -time.Minute || d > time.Minute {
		t.Errorf("set %s ago", d)
	}
	for _, text := range []string{"", " \n", "MARK a", "MARK\nb", "MARKé", strings.Repeat("a", 8<<10+1)} {
		if err := SetToken(e.p, "token", []byte(text)); err == nil || strings.Contains(err.Error(), "MARK") {
			t.Errorf("%q: %v", text, err)
		}
	}
	eq(t, readFile(t, file), secretToken+"\n")
	for _, name := range []string{"", "../token", "a/b", ".x", "a b"} {
		if SetToken(e.p, name, []byte(secretToken)) == nil || DeleteToken(e.p, name) == nil {
			t.Errorf("the name %q was accepted", name)
		}
		if _, err := TokenSince(e.p, name); err == nil {
			t.Errorf("the name %q was accepted", name)
		}
	}
	e.must(SetToken(e.p, "token", []byte("another-token")))
	eq(t, readFile(t, file), "another-token\n")
	e.must(DeleteToken(e.p, "token"))
	if !since().IsZero() {
		t.Error("still there")
	}

	// A link is replaced and removed, never followed.
	outside := filepath.Join(e.secret, "app.log")
	e.link(outside, file)
	if _, err := TokenSince(e.p, "token"); err == nil {
		t.Error("a link counts as a token")
	}
	e.must(SetToken(e.p, "token", []byte(secretToken)))
	e.must(DeleteToken(e.p, "token"))
	e.link(outside, file)
	e.must(DeleteToken(e.p, "token"))
	eq(t, readFile(t, outside), "x\n")
	entries, err := os.ReadDir(e.p.Secrets())
	e.must(err)
	eq(t, len(entries), 0)
}

func TestExportHasNoToken(t *testing.T) {
	e := newEnv(t)
	e.must(SetToken(e.p, "token", []byte(secretToken)))
	e.must(SetCA(e.p, "ca.pem", testCA(t)))
	e.config(obj{"plugins": []any{
		with(apiPlugin, "name", "orders", "http", with(apiBlock, "caFile", "secrets/ca.pem", "x", 1)), with(apiPlugin, "name", "stock"),
		with(apiPlugin, "name", "open", "http", obj{"baseURL": "https://api.example"}),
		with(apiPlugin, "name", "unnamed", "http", with(apiBlock, "tokenFile", "secrets/a b")),
		with(apiPlugin, "name", "login", "http", with(apiBlock, "baseURL", "https://me:MARK@api.example")),
		with(apiPlugin, "name", "unused", "allow", nil),
		obj{"name": "data", "allow": []string{"http"}, "http": with(apiBlock, "tokenFile", filepath.Join(e.p.Root, "secrets", "token"))},
	}})
	for _, all := range []bool{false, true} {
		_, files := e.export(all)
		eq(t, entries(files), []string{"OLVASSEL.md", "mcplogview.json"})
		for n, text := range files {
			holds(t, n+text, "!MARK", "!CERTIFICATE", "!"+e.p.dataDir())
		}
		if !all {
			holds(t, files["OLVASSEL.md"]+files["mcplogview.json"], "!api.example", "!token\"", "!orders", "!mcplogview/secrets")
			continue
		}
		readme := files["OLVASSEL.md"]
		place := "~/.config/mcplogview/secrets/" + filepath.Base(e.p.Root) // two downloads must not share a token
		holds(t, readme, "- `"+place+"/token`, ehhez: orders (token), stock (token), data (token)", "- `"+place+"/ca.pem`, ehhez: orders (tanúsítvány, PEM)",
			"mkdir -p "+place+" && chmod 700 "+place+"\n", "cat > "+place+"/token)", "--secret "+place+"/token \\", "orders, http: x", "unused: http (az allow", "- unnamed: ", "- login: ", "!titkosítatlanul")
		c := e.unpacked(files)
		eq(t, names(c), []string{"orders", "stock", "open", "unused", "data"})
		home, _ := os.UserHomeDir()
		eq(t, *c.Plugins[0].HTTP, config.PluginHTTP{BaseURL: "https://api.example/v1", TokenFile: filepath.Join(home, strings.TrimPrefix(place, "~/"), "token"), CAFile: filepath.Join(home, strings.TrimPrefix(place, "~/"), "ca.pem")})
	}
	e.config(obj{"plugins": []any{with(apiPlugin, "http", with(apiBlock, "baseURL", "HTTP://api.example"))}})
	_, files := e.export(true)
	holds(t, files["OLVASSEL.md"], "titkosítatlanul")
}

func TestDeletedProjectLeavesNoToken(t *testing.T) {
	h := newHub(t)
	h.must(h.m.Create(store.Project{ID: acme, GroupID: "all", Name: "A"}))
	p := Paths{Root: h.root(acme)}
	perm(t, p.Secrets(), 0o700)
	h.must(SetToken(p, "token", []byte(secretToken)))
	h.must(h.m.Delete(acme))
	if _, err := os.Lstat(p.Root); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("%v", err)
	}
}

// A new token would replace the certificate, and the certificate be sent as one.
func TestTokenFileIsNoCAFile(t *testing.T) {
	e := newEnv(t)
	ca := testCA(t)
	e.must(SetCA(e.p, "ca.pem", ca))
	good := with(apiPlugin, "name", "good", "http", with(apiBlock, "caFile", "secrets/ca.pem"))
	both := with(apiPlugin, "http", with(apiBlock, "tokenFile", "secrets/ca.pem", "caFile", "secrets/ca.pem"))
	other := with(apiPlugin, "http", with(apiBlock, "tokenFile", "secrets/CA.pem"))
	for what, plugins := range map[string][]any{"the same block": {both}, "a later block": {good, other}, "an earlier block": {other, good}, "a disabled one": {with(good, "enabled", false), other}} {
		c, issues := e.load(obj{"plugins": plugins})
		if len(issues) != 1 || issues[0].ID != "bad" || !strings.Contains(issues[0].Msg, "caFile") || len(c.Plugins) != len(plugins)-1 {
			t.Errorf("%s: %+v %+v", what, names(c), issues)
		}
		for _, name := range []string{"ca.pem", "CA.pem"} {
			if err := SetToken(e.p, name, []byte(secretToken)); err == nil || strings.Contains(err.Error(), "MARK") {
				t.Errorf("%s: a token in place of the certificate: %v", what, err)
			}
			if err := DeleteToken(e.p, name); err == nil {
				t.Errorf("%s: the certificate was deleted as a token", what)
			}
		}
		e.must(SetToken(e.p, "token", []byte(secretToken)))
	}
	eq(t, readFile(t, filepath.Join(e.p.Secrets(), "ca.pem")), string(ca))
	e.write(e.p.Config(), "{")
	if SetToken(e.p, "token", []byte(secretToken)) == nil {
		t.Error("stored though the use of the file is unknown")
	}

	entry := func(o obj) PluginEntry {
		raw, ref, err := ParsePluginBlock(mustJSON(t, o))
		e.must(err)
		return PluginEntry{Raw: raw, Ref: ref}
	}
	for _, c := range [][2]obj{{both, nil}, {good, other}, {other, good}} {
		var rest []PluginEntry
		if c[1] != nil {
			rest = append(rest, entry(c[1]))
		}
		if CheckSecretUse(entry(c[0]).Ref, rest) == nil {
			t.Errorf("%v was accepted beside %v", c[0], c[1])
		}
	}
	e.must(CheckSecretUse(entry(good).Ref, []PluginEntry{entry(with(good, "name", "x"))}))
}
