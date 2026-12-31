//go:build !windows

package hubcli

import (
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/skromesch/mcplogview-go/internal/hub/project"
	"github.com/skromesch/mcplogview-go/internal/hub/store"
)

const apiConfig = `{"plugins": [
  {"name": "orders", "allow": ["http"], "http": {"baseURL": "https://api.example/v1", "tokenFile": "~/tokens/orders-token", "caFile": "/x/ca.pem"}, "opts": {"a": 1}},
  {"name": "stock", "allow": ["http"], "http": {"baseURL": "https://api.example/v2", "tokenFile": "secrets/stock-token"}}]}`

func testCA(t *testing.T) string {
	t.Helper()
	s := httptest.NewTLSServer(http.NotFoundHandler())
	defer s.Close()
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: s.Certificate().Raw}))
}

func TestImportSecrets(t *testing.T) {
	p := newPlace(t, apiConfig)
	ca := testCA(t)
	write(t, p.file("orders-token"), "MARK-orders-token\n")
	write(t, p.file("ca.pem"), ca)
	write(t, p.file("spare"), "MARK-spare")
	// What lies in the folder is not taken unasked.
	write(t, filepath.Join(p.dir, "secrets", "stock-token"), "MARK-stock")
	code, out, errOut := p.imp("--secret", p.file("orders-token"), "--secret", p.file("ca.pem"), "--secret", p.file("spare"), p.dir)
	if code != 0 {
		t.Fatalf("%d %s", code, errOut)
	}
	has(t, "the output", out, "0 sources, 2 plugins", "warning: plugin stock: its token was not given", "a file named stock-token", `warning: secret "spare": no imported plugin uses it`)
	hasNot(t, "the output", out, "MARK", "plugin orders: its token", `"ca.pem"`)
	has(t, "the config", read(t, filepath.Join(p.root(), "mcplogview.json")), `"tokenFile": "secrets/orders-token"`, `"caFile": "secrets/ca.pem"`, `"tokenFile": "secrets/stock-token"`)
	for name, want := range map[string]string{"orders-token": "MARK-orders-token\n", "ca.pem": ca} {
		path := filepath.Join(p.root(), "secrets", name)
		if got := read(t, path); got != want {
			t.Errorf("%s: %q", name, got)
		}
		if st, err := os.Stat(path); err != nil || st.Mode() != 0o600 {
			t.Errorf("%s: %v %v", name, st.Mode(), err)
		}
	}
	if st, err := os.Stat(filepath.Join(p.root(), "secrets")); err != nil || st.Mode().Perm() != 0o700 {
		t.Errorf("%v", err)
	}
	if _, err := os.Lstat(filepath.Join(p.root(), "secrets", "stock-token")); err == nil {
		t.Error("a token was taken unasked")
	}
	if _, issues, err := project.Load(project.Paths{Root: p.root()}, store.Grants{}); err != nil || len(issues) > 0 {
		t.Errorf("%v %v", err, issues)
	}
}

func TestImportSecretProblems(t *testing.T) {
	p := newPlace(t, `{"plugins": [
	  {"name": "orders", "allow": ["http"], "http": {"baseURL": "https://api.example", "caFile": "~/ca.pem"}},
	  {"name": "stock", "allow": ["http"], "http": {"baseURL": "https://api.example", "tokenFile": "~/my token"}}]}`)
	write(t, p.file("text"), "MARK two words")
	write(t, p.file("bad name"), "MARK")
	write(t, filepath.Join(p.base, "more", "text"), "MARK")
	must(t, os.Symlink(p.file("text"), p.file("linked")))
	code, _, errOut := p.imp("--secret", p.file("text"), "--secret", p.file("bad name"), "--secret", filepath.Join(p.base, "more", "text"), "--secret", p.file("linked"), "--secret", p.file("deploy"), "--secret", p.file("none"), p.dir)
	if code != 1 {
		t.Error("accepted")
	}
	has(t, "the output", errOut, "plugin orders: its caFile was not given; add --secret with the PEM file ca.pem", "plugin stock: its tokenFile or caFile is no file name",
		`secret "text": it is neither a token`, `secret "bad name": rename`, `secret "text": two secrets`, `secret "linked": it is a symbolic link`, `secret "deploy": it is neither`, `secret "none": it does not exist`)
	hasNot(t, "the output", errOut, "MARK", "PRIVATE")
	p.wantNothing()
}

// Two files of one name would become one, and the token of one company would go
// to the API of the other.
func TestImportSecretsOfTheSameName(t *testing.T) {
	block := func(name, key, file string) string {
		return `{"name": "` + name + `", "allow": ["http"], "http": {"baseURL": "https://` + name + `.example", "` + key + `": "` + file + `"}}`
	}
	for what, c := range map[string]struct {
		a, b string
		ok   bool
	}{
		"two tokens":              {block("acme", "tokenFile", "~/acme/token"), block("globex", "tokenFile", "~/globex/token"), false},
		"another case":            {block("acme", "tokenFile", "~/acme/token"), block("globex", "tokenFile", "~/acme/Token"), false},
		"one is in place already": {block("acme", "tokenFile", "secrets/token"), block("globex", "tokenFile", "~/globex/token"), false},
		"backslashes":             {block("acme", "tokenFile", `C:\\acme\\token`), block("globex", "tokenFile", `C:\\globex\\token`), false},
		"token and certificate":   {block("acme", "tokenFile", "~/acme/token"), block("globex", "caFile", "~/globex/token"), false},
		"one path":                {block("acme", "tokenFile", "~/acme/token"), block("globex", "tokenFile", "~/acme/./token"), true},
	} {
		p := newPlace(t, `{"plugins": [`+c.a+`, `+c.b+`]}`)
		write(t, p.file("token"), "MARK-token")
		code, out, errOut := p.imp("--secret", p.file("token"), "--skip-disallowed", p.dir)
		if (code == 0) != c.ok {
			t.Errorf("%s: %d %s%s", what, code, out, errOut)
		}
		hasNot(t, "the output", out+errOut, "MARK")
		if !c.ok {
			has(t, what, errOut, "acme", "globex", "rename one")
			p.wantNothing()
		}
	}
	p := newPlace(t, `{"plugins": [`+block("acme", "tokenFile", "~/x/token")+`, `+block("globex", "caFile", "~/x/token")+`]}`)
	write(t, p.file("token"), testCA(t))
	code, _, errOut := p.imp("--secret", p.file("token"), p.dir)
	if code != 1 {
		t.Error("one file as a token and a certificate was accepted")
	}
	has(t, "the output", errOut, "plugin acme: its tokenFile is also a caFile")
}
