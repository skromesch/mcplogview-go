//go:build !windows

package hubcli

import (
	"crypto/ed25519"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/skromesch/mcplogview-go/internal/hub/project"
	"github.com/skromesch/mcplogview-go/internal/hub/store"
)

func newKey(t *testing.T, passphrase string) (private, public string) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	must(t, err)
	var block *pem.Block
	if passphrase == "" {
		block, err = ssh.MarshalPrivateKey(priv, "")
	} else {
		block, err = ssh.MarshalPrivateKeyWithPassphrase(priv, "", []byte(passphrase))
	}
	must(t, err)
	p, err := ssh.NewPublicKey(pub)
	must(t, err)
	return string(pem.EncodeToMemory(block)), strings.TrimSpace(string(ssh.MarshalAuthorizedKey(p)))
}

// place is a data folder with the group acme, and a folder to import.
type place struct {
	t               *testing.T
	base, data, dir string
	key             string // the text of the private key deploy
}

func newPlace(t *testing.T, cfg string) *place {
	t.Helper()
	base := t.TempDir()
	p := &place{t: t, base: base, data: filepath.Join(base, "data"), dir: filepath.Join(base, "old")}
	withStore(t, p.data, func(st *store.Store) { must(t, st.CreateGroup(store.Group{ID: "acme", Name: "Acme"})) })
	t.Setenv("HUB_DATA", p.data)
	t.Setenv("HUB_PLUGIN_GIT_HOSTS", "")
	write(t, filepath.Join(p.dir, "mcplogview.json"), cfg)
	var public string
	p.key, public = newKey(t, "")
	write(t, p.file("deploy"), p.key)
	write(t, p.file("known"), "10.0.0.5 "+public+"\n")
	return p
}

func (p *place) file(name string) string { return filepath.Join(p.base, "keys", name) }

func (p *place) root() string { return filepath.Join(p.data, "projects", "shop") }

func (p *place) imp(args ...string) (int, string, string) {
	return run(append([]string{"import", "--group", "acme", "--id", "shop"}, args...)...)
}

// tree lists what is below a folder, with the mode and content.
func tree(t *testing.T, dir string) string {
	t.Helper()
	var b strings.Builder
	must(t, filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		st, err := d.Info()
		if err != nil {
			return err
		}
		fmt.Fprintf(&b, "%s %v %v", path, st.Mode(), st.ModTime().UnixNano())
		if st.Mode().IsRegular() {
			fmt.Fprintf(&b, " %q", read(t, path))
		}
		b.WriteByte('\n')
		return nil
	}))
	return b.String()
}

// wantNothing checks that a failed import left no trace.
func (p *place) wantNothing(also ...string) {
	p.t.Helper()
	if entries, err := os.ReadDir(filepath.Join(p.data, "projects")); err == nil && len(entries) != len(also) {
		p.t.Errorf("left in projects: %v", entries)
	}
	withStore(p.t, p.data, func(st *store.Store) {
		ps, err := st.Projects()
		must(p.t, err)
		rows, _, err := st.AuditLog("", 10, 0)
		must(p.t, err)
		if len(ps) > 0 || len(rows) > 0 {
			p.t.Errorf("left in the database: %v %v", ps, rows)
		}
	})
}

func has(t *testing.T, what, text string, want ...string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(text, w) {
			t.Errorf("%s has no %q:\n%s", what, w, text)
		}
	}
}

func hasNot(t *testing.T, what, text string, not ...string) {
	t.Helper()
	for _, w := range not {
		if strings.Contains(text, w) {
			t.Errorf("%s has %q:\n%s", what, w, text)
		}
	}
}

const goodConfig = `{
  "future": {"b": 1, "a": 12345678901234567890},
  "transport": {"type": "http", "token": "old-server-token"},
  "sources": [
    {"type": "ssh", "id": "web", "label": "Web", "host": "10.0.0.5", "user": "logs", "identityFile": "~/.ssh/deploy", "path": "/var/log/app.log", "note": 1.50},
    {"type": "docker", "id": "api", "label": "Api", "host": "10.0.0.6", "user": "logs", "identityFile": "/home/x/deploy", "container": "api"}
  ],
  "plugins": [
    {"name": "kit", "allow": ["ssh"], "ssh": {"allowedCIDRs": ["10.0.0.0/24"], "user": "logs", "identityFile": "~/.ssh/deploy"}, "opts": {"z": 1, "a": 2}}
  ]
}`

func TestImport(t *testing.T) {
	p := newPlace(t, goodConfig)
	write(t, filepath.Join(p.dir, "log-skills", "web.md"), "# Web\n")
	write(t, filepath.Join(p.dir, "plugins", "kit", "init.lua"), "return {}\n")
	write(t, filepath.Join(p.dir, "plugins", "kit", "lib", "x.lua"), "return 1\n")
	write(t, filepath.Join(p.dir, "plugins", "kit", ".git", "config"), "url = https://me:pass@git.example\n")
	write(t, filepath.Join(p.dir, "unrelated.txt"), "x")
	before := tree(t, p.dir) + tree(t, filepath.Join(p.base, "keys"))

	code, out, errOut := p.imp("--name", "Web shop", "--key", p.file("deploy"), "--known-hosts", p.file("known"), p.dir)
	if code != 0 {
		t.Fatalf("exit code %d: %s", code, errOut)
	}
	has(t, "the output", out, "2 sources, 1 plugins, 1 keys", "transport", "warning: the host key of these sources is not known yet", ": api\n")
	hasNot(t, "the output", out+errOut, "PRIVATE", "old-server-token", strings.Split(p.key, "\n")[1])
	if after := tree(t, p.dir) + tree(t, filepath.Join(p.base, "keys")); after != before {
		t.Errorf("the source was changed:\n%s\nbefore:\n%s", after, before)
	}

	cfg := read(t, filepath.Join(p.root(), "mcplogview.json"))
	has(t, "the config", cfg, `"a": 12345678901234567890`, `"note": 1.50`)
	hasNot(t, "the config", cfg, "transport", "old-server-token", "~", "/home/x")
	if n := strings.Count(cfg, `"identityFile": "ssh/keys/deploy"`); n != 3 {
		t.Errorf("%d identity files were rewritten:\n%s", n, cfg)
	}
	if strings.Index(cfg, `"z"`) > strings.Index(cfg, `"a": 2`) {
		t.Error("the order of unknown keys changed")
	}
	for path, want := range map[string]string{"log-skills/web.md": "# Web\n", "plugins/kit/init.lua": "return {}\n",
		"plugins/kit/lib/x.lua": "return 1\n", "ssh/keys/deploy": p.key, "ssh/known_hosts": read(t, p.file("known"))} {
		if got := read(t, filepath.Join(p.root(), path)); got != want {
			t.Errorf("%s: %q", path, got)
		}
	}
	for _, no := range []string{"unrelated.txt", "plugins/kit/.git"} {
		if _, err := os.Lstat(filepath.Join(p.root(), no)); err == nil {
			t.Error("copied: ", no)
		}
	}
	must(t, filepath.WalkDir(p.root(), func(path string, d fs.DirEntry, err error) error {
		must(t, err)
		st, err := d.Info()
		must(t, err)
		if want := map[bool]fs.FileMode{true: 0o700 | fs.ModeDir, false: 0o600}[d.IsDir()]; st.Mode() != want {
			t.Errorf("%s: mode %v", path, st.Mode())
		}
		return nil
	}))
	if entries, _ := os.ReadDir(filepath.Dir(p.root())); len(entries) != 1 {
		t.Errorf("projects: %v", entries)
	}
	if _, issues, err := project.Load(project.Paths{Root: p.root()}, store.Grants{}); err != nil || len(issues) > 0 {
		t.Errorf("the hub refuses: %v %v", err, issues)
	}
	withStore(t, p.data, func(st *store.Store) {
		if pr, err := st.Project("shop"); err != nil || pr.Name != "Web shop" || pr.GroupID != "acme" {
			t.Errorf("%+v %v", pr, err)
		}
		rows, _, err := st.AuditLog("", 10, 0)
		must(t, err)
		if len(rows) != 2 || rows[0].Action != store.ActionProjectCreate || rows[1].Project != "shop" {
			t.Errorf("audit rows: %+v", rows)
		}
	})
	if code, _, errOut := p.imp("--key", p.file("deploy"), p.dir); code != 1 || !strings.Contains(errOut, `there is a project "shop" already`) {
		t.Errorf("a second import: %d %s", code, errOut)
	}
}

const badConfig = `{"sources": [
  {"type": "ssh", "id": "web", "label": "Web", "host": "10.0.0.5", "user": "logs", "identityFile": "/x/deploy", "path": "/var/log/a.log"},
  {"type": "ssh", "id": "nokey", "label": "N", "host": "10.0.0.5", "user": "logs", "identityFile": "~/.ssh/other", "path": "/var/log/a.log"},
  {"type": "local", "id": "file", "label": "F", "path": "/var/log/a.log"},
  {"type": "docker", "id": "box", "label": "B", "container": "c"},
  {"type": "ssh", "id": "alias", "label": "A", "host": "shop-prod", "path": "/var/log/a.log"},
  {"type": "ssh", "id": "alias2", "label": "A", "host": "shop-prod", "user": "logs", "identityFile": "deploy", "path": "/var/log/a.log"},
  {"type": "ssh", "id": "web", "label": "Twice", "host": "10.0.0.5", "user": "logs", "identityFile": "/x/deploy", "path": "/var/log/b.log"}
], "plugins": [
  {"name": "roots", "allow": ["fs"], "fs": {"roots": ["/var/log"]}},
  {"name": "fine"}
]}`

var badEntries = []string{"source nokey: its key was not given", "source file: it reads a file of this server",
	"source box: it reads a container of this server", "source alias: it has no user", "source alias2: its host is an alias",
	"source web: an earlier source has the same id", "plugin roots: it reads folders of this server"}

func sshAlias(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	write(t, filepath.Join(os.Getenv("HOME"), ".ssh", "config"), "Host shop-prod\n  HostName 10.0.0.9\n")
}

func TestImportProblems(t *testing.T) {
	sshAlias(t)
	p := newPlace(t, badConfig)
	locked, _ := newKey(t, "a passphrase")
	write(t, p.file("locked"), locked)
	write(t, p.file("junk"), "this-is-not-a-key")
	code, out, errOut := run("import", "--group", "globex", "--id", "shop", "--key", p.file("deploy"), "--key", p.file("locked"),
		"--key", p.file("junk"), "--key", p.file("missing"), "--known-hosts", p.file("deploy"), p.dir)
	if code != 1 || out != "" {
		t.Errorf("exit code %d, output %q", code, out)
	}
	has(t, "the output", errOut, append(badEntries, `there is no group "globex"`, `key "locked": it has a passphrase`,
		`key "junk": it is not a private key`, `key "missing": it does not exist`, "known hosts: it has no host key")...)
	hasNot(t, "the output", errOut, "PRIVATE", "this-is-not-a-key", strings.Split(p.key, "\n")[1])
	p.wantNothing()

	for what, id := range map[string]string{"an id that is no id": "../x", "an empty group": "shop"} {
		if code, _, _ := run("import", "--group", "globex", "--id", id, p.dir); code != 1 {
			t.Error("accepted: ", what)
		}
	}
	p.wantNothing()
}

// A name that the hub does not take is in the config as well.
func TestImportKeyNameNotAllowed(t *testing.T) {
	p := newPlace(t, `{"sources": [{"type": "ssh", "id": "web", "label": "Web", "host": "10.0.0.5", "user": "logs", "identityFile": "~/.ssh/logs@web", "path": "/x"}]}`)
	must(t, os.Rename(p.file("deploy"), p.file("logs@web")))
	code, _, errOut := p.imp("--key", p.file("logs@web"), p.dir)
	if code != 1 {
		t.Error("accepted")
	}
	has(t, "the output", errOut, `key "logs@web": rename the copy of the file, and change identityFile in the copied mcplogview.json to the new name`,
		"source web: ", "change identityFile to match, and add --key with the new name")
	p.wantNothing()
}

func TestImportSkip(t *testing.T) {
	sshAlias(t)
	p := newPlace(t, badConfig)
	code, out, errOut := p.imp("--key", p.file("deploy"), "--skip-disallowed", p.dir)
	if code != 0 {
		t.Fatalf("%d %s", code, errOut)
	}
	for _, e := range badEntries {
		has(t, "the output", out, "left out: "+e)
	}
	src, err := project.ReadSources(project.Paths{Root: p.root()}, store.Grants{})
	must(t, err)
	plug, err := project.ReadPlugins(project.Paths{Root: p.root()}, store.Grants{})
	must(t, err)
	if len(src.Entries) != 1 || src.Entries[0].Source.Label != "Web" || len(plug.Entries) != 1 || plug.Entries[0].Name != "fine" {
		t.Errorf("imported: %+v %+v", src.Entries, plug.Entries)
	}
}

// Links could bring any file of the server into the project, and one that
// stays could later lead its admins out of it.
func TestImportRefusesLinks(t *testing.T) {
	p := newPlace(t, `{"sources": []}`)
	secret := filepath.Join(p.base, "secret")
	write(t, filepath.Join(secret, "s.md"), "server secret")
	must(t, os.MkdirAll(filepath.Join(p.dir, "plugins", "kit"), 0o700))
	must(t, os.Symlink(secret, filepath.Join(p.dir, "log-skills")))
	must(t, os.Symlink(filepath.Join(secret, "s.md"), filepath.Join(p.dir, "plugins", "kit", "init.lua")))
	must(t, os.Symlink(p.file("deploy"), p.file("linked")))
	code, _, errOut := p.imp("--skip-disallowed", "--key", p.file("linked"), p.dir)
	if code != 1 {
		t.Error("links were accepted")
	}
	has(t, "the output", errOut, `"log-skills" is not a folder, or it is a link`, `"plugins/kit/init.lua" cannot be copied`, `key "linked": it is a symbolic link`)
	p.wantNothing()

	p = newPlace(t, `{}`)
	must(t, os.Rename(filepath.Join(p.dir, "mcplogview.json"), filepath.Join(p.dir, "real.json")))
	must(t, os.Symlink("real.json", filepath.Join(p.dir, "mcplogview.json")))
	if code, _, _ := p.imp(p.dir); code != 1 {
		t.Error("a linked config was accepted")
	}
	p.wantNothing()

	p = newPlace(t, `{"skillsDir": "../secret"}`)
	if code, _, errOut := p.imp(p.dir); code != 1 || !strings.Contains(errOut, "skillsDir") {
		t.Errorf("skills from outside: %d %s", code, errOut)
	}
	p.wantNothing()
}

// Without a list every host is fine.
func TestImportPluginAddressWithoutAList(t *testing.T) {
	p := newPlace(t, `{"plugins": [{"name": "c", "git": "https://git.example/c.git"}]}`)
	write(t, filepath.Join(p.dir, "plugins", "c", "init.lua"), "return {}\n")
	code, out, errOut := p.imp(p.dir)
	if code != 0 {
		t.Fatal(errOut)
	}
	hasNot(t, "the output", out, "warning")
}

func TestImportPluginAddress(t *testing.T) {
	p := newPlace(t, `{"plugins": [
	  {"name": "a", "git": "git@git.example:x/a.git", "ref": "v1", "subdir": "x/y", "opts": {"k": 1}},
	  {"name": "b", "git": "https://me:hunter2@git.example/b.git"},
	  {"name": "c", "git": "https://git.example/c.git", "ref": "v2", "subdir": "tools/logs"},
	  {"name": "d", "git": "https://ok.example/d.git"},
	  {"name": "e", "git": "https://ok.example/e.git?x=hunter3"}]}`)
	t.Setenv("HUB_PLUGIN_GIT_HOSTS", "ok.example")
	for _, n := range []string{"a", "b", "c", "d", "e"} {
		write(t, filepath.Join(p.dir, "plugins", n, "init.lua"), "return {}\n")
	}
	write(t, filepath.Join(p.dir, "plugins.lock.json"),
		`{"b":{"git":"https://me:hunter2@git.example/b.git","commit":"1"},"d":{"git":"https://ok.example/d.git","commit":"2"},"gone":{"git":"https://ok.example/g.git"}}`)
	code, out, errOut := p.imp(p.dir)
	if code != 0 {
		t.Fatal(errOut)
	}
	has(t, "the output", out, `warning: plugin "a": its git address was left out`, `warning: plugin "b": its git address was left out`, `warning: plugin "c": it cannot be synced from its git address; its files were copied: The host of the plugin's git address is not on the list HUB_PLUGIN_GIT_HOSTS.`,
		`warning: plugin "e": it cannot be synced from its git address; its files were copied: The git address of the plugin is invalid`)
	hasNot(t, "the output", out, "hunter", `plugin "d"`)
	cfg, lock := read(t, filepath.Join(p.root(), "mcplogview.json")), read(t, filepath.Join(p.root(), "plugins", "plugins.lock.json"))
	hasNot(t, "the project", cfg+lock, "hunter2", "git@", "gone", "x/y")
	has(t, "the config", cfg, "tools/logs")
	has(t, "the config", cfg, `"k": 1`, "https://git.example/c.git")
	has(t, "the lock file", lock, `"d"`)
	if _, issues, err := project.Load(project.Paths{Root: p.root()}, store.Grants{}); err != nil || len(issues) > 0 {
		t.Errorf("the hub refuses: %v %v", err, issues)
	}
}

// The hub has no use for the path of a plugin, but its files are copied.
func TestImportPluginPath(t *testing.T) {
	p := newPlace(t, `{"plugins": [{"name": "a", "path": "~/src/a.zip", "opts": {"path": "stays"}}]}`)
	write(t, filepath.Join(p.dir, "plugins", "a", "init.lua"), "return { api_version = 1 }")
	code, out, errOut := p.imp(p.dir)
	if code != 0 {
		t.Fatal(errOut)
	}
	has(t, "the output", out, `warning: plugin "a": its path was left out`)
	cfg := read(t, filepath.Join(p.root(), "mcplogview.json"))
	hasNot(t, "the config", cfg, "src/a.zip")
	has(t, "the config", cfg, `"stays"`)
	read(t, filepath.Join(p.root(), "plugins", "a", "init.lua"))
}

func TestImportBadConfig(t *testing.T) {
	for _, c := range [][2]string{
		{"{\n\"sources\": [}", "line 2"}, {`[]`, "not one JSON object"}, {`{"sources": {}}`, "wrong type"},
		{`{"sources": [], "Sources": []}`, "more than once"}, {`null`, "not one JSON object"},
	} {
		p := newPlace(t, c[0])
		if code, _, errOut := p.imp(p.dir); code != 1 || !strings.Contains(errOut, c[1]) {
			t.Errorf("%s: %d %s", c[0], code, errOut)
		}
		p.wantNothing()
	}
}

// A folder that belongs to no project is not taken over or replaced.
func TestImportKeepsAnUnlistedFolder(t *testing.T) {
	p := newPlace(t, `{}`)
	write(t, filepath.Join(p.root(), "mine"), "x")
	if code, _, errOut := p.imp("--skip-disallowed", p.dir); code != 1 || !strings.Contains(errOut, "there is a folder projects/shop") {
		t.Errorf("%d %s", code, errOut)
	}
	p.wantNothing("shop")
	if read(t, filepath.Join(p.root(), "mine")) != "x" {
		t.Error("the folder was changed")
	}
}

// What fails after the checks takes the database row back.
func TestImportUndoes(t *testing.T) {
	p := newPlace(t, `{}`)
	im := importer{dataDir: p.data, project: store.Project{ID: "shop", GroupID: "acme", Name: "Shop"}}
	remove, err := im.makeStage()
	must(t, err)
	write(t, filepath.Join(p.root(), "came-meanwhile"), "x")
	withStore(t, p.data, func(st *store.Store) {
		if err := im.putInPlace(st); err == nil {
			t.Error("replaced a folder with files")
		}
	})
	remove()
	p.wantNothing("shop")
}

// raw changes the database behind the back of the store.
func raw(t *testing.T, data, query string) {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(data, "hub.db"))
	must(t, err)
	defer db.Close()
	_, err = db.Exec(query)
	must(t, err)
}

// An audit row must not tell of an import that was taken back.
func TestImportUndoesAfterAnAuditFailure(t *testing.T) {
	const noRow = `CREATE TRIGGER a BEFORE INSERT ON audit WHEN NEW.project = '%s' BEGIN SELECT RAISE(ABORT, 'disk full'); END`
	for what, project := range map[string]string{"the first row": "shop", "the second row": ""} {
		t.Run(what, func(t *testing.T) {
			p := newPlace(t, `{}`)
			raw(t, p.data, fmt.Sprintf(noRow, project))
			code, out, errOut := p.imp("--key", p.file("deploy"), p.dir)
			if code != 1 || out != "" || !strings.Contains(errOut, "the audit row cannot be written") {
				t.Errorf("%d %q %q", code, out, errOut)
			}
			p.wantNothing()
			raw(t, p.data, "DROP TRIGGER a")
			if code, _, errOut := p.imp("--key", p.file("deploy"), p.dir); code != 0 {
				t.Error("the import cannot be repeated: ", errOut)
			}
		})
	}
	t.Run("the undo fails, too", func(t *testing.T) {
		p := newPlace(t, `{}`)
		raw(t, p.data, fmt.Sprintf(noRow, ""))
		raw(t, p.data, `CREATE TRIGGER d BEFORE DELETE ON projects BEGIN SELECT RAISE(ABORT, 'disk full'); END`)
		if code, _, errOut := p.imp("--key", p.file("deploy"), p.dir); code != 1 || !strings.Contains(errOut, "could not be removed again") {
			t.Errorf("%d %q", code, errOut)
		}
		if left, _ := os.ReadDir(filepath.Dir(p.root())); len(left) > 0 {
			t.Errorf("the project without an audit row has files: %v", left)
		}
		withStore(t, p.data, func(st *store.Store) {
			if rows, _, err := st.AuditLog("", 10, 0); err != nil || len(rows) > 0 {
				t.Errorf("audit rows of a failed import: %+v %v", rows, err)
			}
		})
	})
}

// After a power cut a project that is there must be complete.
func TestImportSyncsBeforeTheProjectIsThere(t *testing.T) {
	defer func() { syncFile = (*os.File).Sync }()
	p := newPlace(t, strings.Replace(goodConfig, `"name": "kit"`, `"name": "kit", "git": "https://git.example/kit.git"`, 1))
	write(t, filepath.Join(p.dir, "log-skills", "web.md"), "# Web\n")
	write(t, filepath.Join(p.dir, "plugins", "kit", "init.lua"), "return {}\n")
	write(t, filepath.Join(p.dir, "plugins", "plugins.lock.json"), `{"kit":{"git":"https://git.example/kit.git","commit":"1"}}`)
	stage := regexp.MustCompile(`.*/\.import-[A-Z0-9]+`)
	synced := map[string]string{}
	var last string
	syncFile = func(f *os.File) error {
		last = f.Name()
		name := stage.ReplaceAllString(last, "STAGE")
		b, _ := os.ReadFile(last)
		synced[name] = string(b)
		if _, err := os.Lstat(p.root()); err == nil && strings.HasPrefix(name, "STAGE") {
			t.Errorf("%s is synced only when the project is there", name)
		}
		return f.Sync()
	}
	if code, _, errOut := p.imp("--key", p.file("deploy"), "--known-hosts", p.file("known"), p.dir); code != 0 {
		t.Fatal(errOut)
	}
	for _, name := range []string{"mcplogview.json", "ssh/known_hosts", "plugins/plugins.lock.json", "plugins/kit/init.lua", "log-skills/web.md"} {
		if got, ok := synced["STAGE/"+name]; !ok || got != read(t, filepath.Join(p.root(), name)) {
			t.Errorf("%s was not synced as it is: %q %t", name, got, ok)
		}
	}
	for _, dir := range []string{"", "/ssh", "/ssh/keys", "/plugins", "/plugins/kit", "/log-skills"} {
		if _, ok := synced["STAGE"+dir]; !ok {
			t.Errorf("the folder %q was not synced", dir)
		}
	}
	if last != filepath.Dir(p.root()) {
		t.Errorf("the last sync is of %s, not of the folder with the new project", last)
	}
}

// What a killed import leaves has copies of keys. The hub removes it when it
// starts, but not the work of an import that is running.
func TestHubRemovesWhatAKilledImportLeft(t *testing.T) {
	p := newPlace(t, `{}`)
	left := func(im *importer) string {
		_, err := im.makeStage()
		must(t, err)
		write(t, filepath.Join(im.stage.Keys(), "deploy"), p.key)
		return im.stage.Root
	}
	var dead, running importer
	dead.dataDir, running.dataDir = p.data, p.data
	old, busy := left(&dead), left(&running)
	dead.unlock() // the system does this for a process that ends
	write(t, filepath.Join(p.data, "projects", "stray", "f"), "x")

	start := func() string {
		h := startHub(t, p.data)
		must(t, h.cmd.Process.Signal(os.Interrupt))
		must(t, <-h.done)
		return h.out.String()
	}
	out := start()
	if _, err := os.Lstat(old); err == nil {
		t.Error("the copies of the keys are still there")
	}
	if _, err := os.Lstat(filepath.Join(busy, "ssh", "keys", "deploy")); err != nil {
		t.Error("the running import has lost its files: ", err)
	}
	has(t, "the output", out, "an import that did not finish")

	running.unlock()
	if code, _, errOut := p.imp(p.dir); code != 0 { // an import does the same
		t.Fatal(errOut)
	}
	if entries, _ := os.ReadDir(filepath.Join(p.data, "projects")); len(entries) != 2 {
		t.Errorf("projects: %v", entries)
	}
	hasNot(t, "the output", start(), "an import that did not finish")
}

func TestImportNeedsTheHubsDatabase(t *testing.T) {
	p := newPlace(t, `{}`)
	empty := filepath.Join(p.base, "empty")
	must(t, os.Mkdir(empty, 0o700))
	t.Setenv("HUB_DATA", empty)
	if code, _, errOut := p.imp(p.dir); code != 1 || !strings.Contains(errOut, "HUB_DATA") {
		t.Errorf("%d %s", code, errOut)
	}
	if left, _ := os.ReadDir(empty); len(left) > 0 {
		t.Errorf("made in a wrong folder: %v", left)
	}
}

func TestImportIntoARunningHub(t *testing.T) {
	p := newPlace(t, goodConfig)
	write(t, filepath.Join(p.dir, "log-skills", "web.md"), "# How to read web\n")
	h := startHub(t, p.data)
	secret := h.adminToken()
	if code, _, errOut := p.imp("--key", p.file("deploy"), p.dir); code != 0 {
		t.Fatal(errOut)
	}
	begin := time.Now()
	eventually(t, "the hub to serve the project", 10*time.Second, func() bool {
		status, body, err := h.call(t.Context(), secret, "shop", "list_logs", `{}`)
		return err == nil && status == 200 && strings.Contains(body, "web") && strings.Contains(body, "api")
	})
	t.Logf("served after %v", time.Since(begin).Round(time.Millisecond))
	// Nothing in the project may be unusable for the running hub.
	info, err := project.Keys(project.Paths{Root: p.root()})
	must(t, err)
	if b, _ := json.Marshal(info); len(info) != 1 || len(info[0].UsedBy) != 3 {
		t.Errorf("keys: %s", b)
	}
}
