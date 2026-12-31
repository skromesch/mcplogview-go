package project

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"github.com/skromesch/mcplogview-go/internal/config"
	"github.com/skromesch/mcplogview-go/internal/hub/store"
	"github.com/skromesch/mcplogview-go/internal/logs"
)

// env is a data folder with the projects acme and globex, a granted log
// folder and a folder nobody was granted.
type env struct {
	t                    *testing.T
	p, other             Paths
	logs, secret         string // as written
	realLogs, realSecret string
	g                    store.Grants
}

func newEnv(t *testing.T) *env {
	t.Helper()
	base := t.TempDir()
	e := &env{
		t: t,
		// The mux dir depends on the id only: keep clear of a running hub.
		p:      Paths{Root: filepath.Join(base, "data", "projects", fmt.Sprintf("acme-%d", os.Getpid()))},
		other:  Paths{Root: filepath.Join(base, "data", "projects", fmt.Sprintf("globex-%d", os.Getpid()))},
		logs:   filepath.Join(base, "logs", "acme"),
		secret: filepath.Join(base, "secret"),
	}
	for _, p := range []Paths{e.p, e.other} {
		e.write(filepath.Join(p.Keys(), "id"), "key")
		dir := p.MuxDir()
		t.Cleanup(func() { _ = os.Remove(dir) })
	}
	e.write(filepath.Join(e.logs, "app.log"), "x\n")
	e.write(filepath.Join(e.secret, "app.log"), "x\n")
	e.realLogs, e.realSecret = e.real(e.logs), e.real(e.secret)
	e.g = store.Grants{Roots: []string{e.logs}, Containers: []string{"shop-web"}}
	return e
}

func (e *env) write(path, text string) {
	e.t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		e.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) link(target, path string) {
	e.t.Helper()
	if err := os.Symlink(target, path); err != nil {
		e.t.Skip("no symlinks:", err)
	}
}

func (e *env) real(path string) string {
	e.t.Helper()
	r, err := filepath.EvalSymlinks(path)
	if err != nil {
		e.t.Fatal(err)
	}
	return r
}

type obj = map[string]any

func with(o obj, kv ...any) obj {
	c := obj{}
	for k, v := range o {
		c[k] = v
	}
	for i := 0; i < len(kv); i += 2 {
		if kv[i+1] == nil {
			delete(c, kv[i].(string))
			continue
		}
		c[kv[i].(string)] = kv[i+1]
	}
	return c
}

var (
	sshSrc = obj{"type": "ssh", "id": "bad", "label": "Bad", "host": "10.0.0.5", "user": "deploy",
		"identityFile": "ssh/keys/id", "path": "/var/log/app.log"}
	remoteDocker = obj{"type": "docker", "id": "bad", "label": "Bad", "host": "10.0.0.5", "user": "deploy",
		"identityFile": "ssh/keys/id", "container": "web"}
	sibling    = with(sshSrc, "id", "good", "label", "Good")
	sshPlugin  = obj{"name": "bad", "allow": []string{"ssh"}, "ssh": pluginSSH}
	pluginSSH  = obj{"allowedCIDRs": []string{"10.0.0.0/8"}, "user": "deploy", "identityFile": "ssh/keys/id"}
	goodPlugin = with(sshPlugin, "name", "good")
)

func (e *env) load(cfg any) (config.Config, []Issue) {
	e.t.Helper()
	raw, ok := cfg.(string)
	if !ok {
		b, err := json.Marshal(cfg)
		if err != nil {
			e.t.Fatal(err)
		}
		raw = string(b)
	}
	e.write(e.p.Config(), raw)
	c, issues, err := Load(e.p, e.g)
	if err != nil {
		e.t.Fatal(err)
	}
	for _, i := range issues {
		e.noPath(i.Msg)
	}
	return c, issues
}

// noPath fails when a message is empty or shows a server path.
func (e *env) noPath(msg string) {
	e.t.Helper()
	base := filepath.Dir(e.secret)
	if msg == "" || strings.Contains(msg, base) || strings.Contains(msg, e.real(base)) {
		e.t.Errorf("message empty or with a server path: %q", msg)
	}
}

func ids(c config.Config) []string {
	out := []string{}
	for _, s := range c.Sources {
		out = append(out, s.ID)
	}
	return out
}

func names(c config.Config) []string {
	out := []string{}
	for _, p := range c.Plugins {
		out = append(out, p.Name)
	}
	return out
}

func eq(t *testing.T, got, want any) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %#v, want %#v", got, want)
	}
}

// because checks that an entry was refused for the expected reason.
func (e *env) because(msg string, want []string) {
	e.t.Helper()
	for _, w := range want {
		if !strings.Contains(msg, w) {
			e.t.Errorf("message %q does not contain %q", msg, w)
		}
	}
}

// Distinctive parts of the messages.
const (
	whyKey       = "identityFile"
	whyUser      = "felhasználónév hiányzik"
	whyHost      = "hoszt"
	whyPort      = "port"
	whyGrant     = "engedélyezett mappában"
	whyNoGrant   = "helyi konténer nincs engedélyezve"
	whyContainer = "konténer neve"
	whyPath      = "útvonala"
	whyNotFile   = "nem olvasható fájlra"
)

// refuseSource expects an issue for the source, with the wanted parts in its
// message, and an untouched sibling.
func (e *env) refuseSource(src obj, want ...string) {
	e.t.Helper()
	c, issues := e.load(obj{"sources": []any{src, sibling}})
	eq(e.t, ids(c), []string{"good"})
	if len(issues) != 1 || issues[0].Kind != "source" {
		e.t.Errorf("issues = %+v", issues)
		return
	}
	e.because(issues[0].Msg, want)
}

func (e *env) refusePlugin(pl obj, want ...string) {
	e.t.Helper()
	c, issues := e.load(obj{"plugins": []any{pl, goodPlugin}, "sources": []any{sibling}})
	eq(e.t, names(c), []string{"good"})
	eq(e.t, ids(c), []string{"good"})
	if len(issues) != 1 || issues[0].Kind != "plugin" {
		e.t.Errorf("issues = %+v", issues)
		return
	}
	e.because(issues[0].Msg, want)
}

// Point 1.
func TestServerSettingsAreIgnored(t *testing.T) {
	e := newEnv(t)
	c, issues := e.load(obj{
		"transport":  obj{"mode": "http", "host": "0.0.0.0", "port": 1, "authToken": "x", "httpsKey": "/etc/key"},
		"logging":    obj{"enabled": true, "path": "/etc/passwd", "selfSourceId": "self"},
		"pluginDirs": []string{e.other.Plugins(), "/"},
		"sources":    []any{sibling},
	})
	eq(t, len(issues), 0)
	eq(t, ids(c), []string{"good"})
	eq(t, c.Transport, config.Defaults().Transport)
	eq(t, c.Logging.Enabled, false)
	eq(t, c.Logging.SelfSourceID, "")
	eq(t, c.Logging.Path, "")
	eq(t, c.PluginDirs, []string{e.p.Plugins()})
	eq(t, c.SkillsDir, e.p.Skills())
	eq(t, c.ConfineSkills, true)

	// Even values of the wrong type there are not an error.
	c, issues = e.load(`{"transport": 1, "logging": "x", "pluginDirs": 5, "sources": null}`)
	eq(t, len(issues), 0)
	eq(t, len(c.Sources), 0)
}

func TestSkillsDir(t *testing.T) {
	e := newEnv(t)
	e.link(e.other.Root, filepath.Join(e.p.Root, "out"))
	for _, dir := range []any{"../other", "..", "/", e.other.Skills(), "out", "out/log-skills", "ssh", "ssh/keys", "SSH/keys", "./ssh/keys/x", "secrets", "Secrets/x", 5} {
		c, issues := e.load(obj{"skillsDir": dir, "sources": []any{sibling}})
		eq(t, c.SkillsDir, e.p.Skills())
		eq(t, ids(c), []string{"good"})
		if len(issues) != 1 || issues[0].Kind != "config" {
			t.Errorf("%v: issues = %+v", dir, issues)
		}
	}
	for dir, want := range map[string]string{
		"":                                    e.p.Skills(),
		"docs/skills":                         filepath.Join(e.p.Root, "docs", "skills"),
		filepath.Join(e.p.Root, "x"):          filepath.Join(e.p.Root, "x"),
		"../" + filepath.Base(e.p.Root) + "/": e.p.Root,
	} {
		c, issues := e.load(obj{"skillsDir": dir})
		eq(t, c.SkillsDir, want)
		eq(t, len(issues), 0)
	}
	// A default folder that leads out is not used either.
	e.link(e.secret, e.p.Skills())
	c, issues := e.load(obj{})
	eq(t, c.SkillsDir, "")
	eq(t, len(issues), 1)
}

// Point 2.
func TestIdentityFile(t *testing.T) {
	e := newEnv(t)
	e.write(filepath.Join(e.p.Root, "ssh", "keys-old", "id"), "key")
	e.write(filepath.Join(e.secret, "id"), "key")
	e.link(filepath.Join(e.secret, "id"), filepath.Join(e.p.Keys(), "out"))
	e.link(e.other.Keys(), filepath.Join(e.p.Keys(), "outdir"))
	for _, key := range []any{
		nil, "", "id", "ssh/keys", "ssh/keys/", "ssh/keys/missing", "ssh/keys/../keys-old/id", "ssh/keys-old/id",
		"ssh/keys/out", "ssh/keys/outdir/id", "../" + filepath.Base(e.other.Root) + "/ssh/keys/id", filepath.Join(e.other.Keys(), "id"),
		filepath.Join(e.secret, "id"), "~/.ssh/id_rsa", "ssh/keys/id\x00", "none",
	} {
		t.Run(fmt.Sprint(key), func(t *testing.T) {
			e.t = t
			e.refuseSource(with(sshSrc, "identityFile", key), whyKey)
			e.refuseSource(with(remoteDocker, "identityFile", key), whyKey)
			e.refusePlugin(with(sshPlugin, "ssh", with(pluginSSH, "identityFile", key)), whyKey)
		})
	}
	e.t = t
	want := e.real(filepath.Join(e.p.Keys(), "id"))
	e.link("id", filepath.Join(e.p.Keys(), "alias"))
	for _, key := range []string{"ssh/keys/id", "./ssh/keys/../keys/id", "ssh/keys/alias", filepath.Join(e.p.Keys(), "id"), want} {
		c, issues := e.load(obj{
			"sources": []any{with(sshSrc, "identityFile", key), with(remoteDocker, "id", "d", "identityFile", key)},
			"plugins": []any{with(sshPlugin, "ssh", with(pluginSSH, "identityFile", key))},
		})
		if len(issues) != 0 {
			t.Fatalf("%s: %+v", key, issues)
		}
		eq(t, c.Sources[0].IdentityFile, want)
		eq(t, c.Sources[1].IdentityFile, want)
		eq(t, c.Plugins[0].SSH.IdentityFile, want)
	}
}

func TestKeysFolderLeadingOut(t *testing.T) {
	e := newEnv(t)
	if err := os.RemoveAll(e.p.Keys()); err != nil {
		t.Fatal(err)
	}
	e.link(e.other.Keys(), e.p.Keys())
	c, issues := e.load(obj{"sources": []any{sshSrc}, "plugins": []any{sshPlugin}})
	eq(t, len(c.Sources)+len(c.Plugins), 0)
	eq(t, len(issues), 2)
}

// Points 2 and 3.
func TestRemoteTarget(t *testing.T) {
	e := newEnv(t)
	for _, v := range []any{nil, "", " ", "-oProxyCommand=x", "a b", "a@b", "a\nb", "$(x)"} {
		e.refuseSource(with(sshSrc, "host", v), whyHost)
		e.refuseSource(with(sshSrc, "user", v), whyUser)
		e.refuseSource(with(remoteDocker, "host", v), whyHost)
		e.refuseSource(with(remoteDocker, "user", v), whyUser)
		e.refusePlugin(with(sshPlugin, "ssh", with(pluginSSH, "user", v)), whyUser)
	}
	e.refuseSource(with(sshSrc, "port", 70000), whyPort)
	e.refuseSource(with(remoteDocker, "port", -1), whyPort)
	// Without a host this would silently become a local container.
	e.refuseSource(with(remoteDocker, "host", nil, "container", "shop-web"), whyHost)
	local := obj{"type": "docker", "id": "bad", "label": "Bad", "container": "shop-web"}
	e.refuseSource(with(local, "port", 2222), whyHost)
	e.refuseSource(with(local, "user", "deploy"), whyHost)
	e.refuseSource(with(local, "identityFile", "ssh/keys/id"), whyHost)
}

// Point 4.
func TestAcceptedRemoteIsIsolated(t *testing.T) {
	e := newEnv(t)
	c, issues := e.load(obj{
		"sources": []any{with(sshSrc, "strictHostKeyChecking", false), with(remoteDocker, "id", "d")},
		"plugins": []any{sshPlugin, with(sshPlugin, "name", "strict", "ssh", with(pluginSSH, "strictHostKeyChecking", true))},
	})
	eq(t, len(issues), 0)
	mux := logs.PrepareMuxDir(e.p.MuxDir())
	if runtime.GOOS != "windows" && mux == "" {
		t.Fatal("no mux dir")
	}
	for _, s := range c.Sources {
		eq(t, s.Isolated, true)
		eq(t, s.KnownHostsFile, e.p.KnownHosts())
		eq(t, s.StrictHostKeyChecking, true)
		eq(t, s.MuxDir, mux)
	}
	eq(t, c.Sources[0].Port, 22)
	for i, p := range c.Plugins {
		eq(t, p.SSH.Isolated, true)
		eq(t, p.SSH.KnownHostsFile, e.p.KnownHosts())
		eq(t, p.SSH.StrictHostKeyChecking, i == 1)
		eq(t, p.SSH.MuxDir, mux)
	}
}

func TestUnusableMuxDirMeansNoMultiplexing(t *testing.T) {
	e := newEnv(t)
	e.link(e.secret, e.p.MuxDir())
	c, issues := e.load(obj{"sources": []any{sshSrc}, "plugins": []any{sshPlugin}})
	eq(t, len(issues), 0)
	eq(t, c.Sources[0].MuxDir, "")
	eq(t, c.Plugins[0].SSH.MuxDir, "")
}

// Point 5.
func TestMuxDir(t *testing.T) {
	a := Paths{Root: "/data/projects/" + strings.Repeat("a", 63)}
	b := Paths{Root: "/data/projects/" + strings.Repeat("a", 62) + "b"}
	if a.MuxDir() == b.MuxDir() {
		t.Error("two projects share a mux dir")
	}
	eq(t, a.MuxDir(), Paths{Root: a.Root + "/"}.MuxDir())
	if n := len(a.MuxDir() + "/" + strings.Repeat("f", 40)); n >= 100 {
		t.Errorf("socket path has %d bytes", n)
	}
	// SHA-256("acme") starts with these 12 hex digits.
	eq(t, Paths{Root: "/data/projects/acme"}.MuxDir(), "/tmp/mlvhub-"+sha12("acme"))
}

// Point 6.
func TestLocalSource(t *testing.T) {
	e := newEnv(t)
	local := func(path string) obj { return obj{"id": "bad", "label": "Bad", "path": path} }
	e.write(e.logs+"-old/app.log", "x")
	e.link(e.secret, filepath.Join(e.logs, "out"))
	e.link(filepath.Join(e.secret, "later.log"), filepath.Join(e.logs, "dangling.log"))
	for _, path := range []string{
		"", "app.log", "/etc/passwd", e.logs, filepath.Join(e.secret, "app.log"), e.logs + "-old/app.log",
		e.logs + "/../../secret/app.log", e.logs + "/out/app.log", e.logs + "/out/new.log", e.logs + "/dangling.log",
		e.logs + "/app.log/x", e.logs + "/a\x00b", e.p.Config(), "mcplogview.json", "~/x.log",
	} {
		t.Run(path, func(t *testing.T) {
			e.t = t
			why := whyGrant
			switch path {
			case "", e.logs + "/a\x00b":
				why = whyPath
			case e.logs:
				why = whyNotFile
			}
			e.refuseSource(local(path), why)
		})
	}
	e.t = t

	e.link("app.log", filepath.Join(e.logs, "current.log"))
	e.link(e.logs, filepath.Join(e.secret, "in"))
	for path, want := range map[string]string{
		e.logs + "/app.log":       e.logs + "/app.log",
		e.logs + "/current.log":   e.logs + "/current.log", // the link is followed at each read
		e.logs + "/new/later.log": e.logs + "/new/later.log",
		e.realLogs + "/app.log":   e.logs + "/app.log",
		e.secret + "/in/app.log":  e.logs + "/app.log",
	} {
		c, issues := e.load(obj{"sources": []any{local(path)}})
		if len(issues) != 0 {
			t.Fatalf("%s: %+v", path, issues)
		}
		eq(t, c.Sources[0].Root, e.logs)
		eq(t, c.Sources[0].Path, want)
		if !strings.Contains(path, "/new/") {
			if err := logs.Probe(c.Sources[0]); err != nil {
				t.Errorf("%s: %v", path, err)
			}
		}
	}

	// Without a grant nothing is readable; a relative or missing root grants nothing.
	for _, roots := range [][]string{nil, {""}, {"."}, {e.logs + "/none"}} {
		e.g.Roots = roots
		e.refuseSource(local(e.logs+"/app.log"), whyGrant)
		e.refuseSource(local(e.logs+"/none/app.log"), whyGrant)
	}
}

func TestPluginRoots(t *testing.T) {
	e := newEnv(t)
	fs := func(roots ...string) obj {
		return obj{"name": "bad", "allow": []string{"fs"}, "fs": obj{"roots": roots}}
	}
	e.write(e.logs+"/sub/a.log", "x")
	e.link(e.secret, filepath.Join(e.logs, "out"))
	for _, roots := range [][]string{
		{}, {""}, {"/"}, {"."}, {e.secret}, {e.logs, e.secret}, {e.logs + "/out"}, {e.logs + "/.."},
		{e.logs + "/missing"}, {e.logs + "/app.log"}, {e.p.Root}, {filepath.Dir(e.logs)},
	} {
		e.refusePlugin(fs(roots...))
	}
	c, issues := e.load(obj{"plugins": []any{fs(e.logs, e.logs+"/sub")}})
	eq(t, len(issues), 0)
	eq(t, *c.Plugins[0].FS, config.PluginFS{Roots: []string{e.realLogs, e.realLogs + "/sub"}, Within: []string{e.logs, e.logs}, Forbidden: e.p.dataDir()})
}

// Point 7.
func TestDockerGrants(t *testing.T) {
	e := newEnv(t)
	local := func(name string) obj {
		return obj{"type": "docker", "id": "bad", "label": "Bad", "container": name}
	}
	for _, name := range []string{"", "other", "shop", "SHOP-WEB", "shop-web ", "-f", "shop-web;id"} {
		e.refuseSource(local(name), whyNoGrant)
	}
	c, issues := e.load(obj{"sources": []any{local("shop-web"), with(remoteDocker, "id", "r")}})
	eq(t, len(issues), 0)
	eq(t, ids(c), []string{"bad", "r"})
	e.g.Containers = append(e.g.Containers, "-f")
	e.refuseSource(local("-f"), whyContainer)
}

// Point 9.
func TestIDs(t *testing.T) {
	e := newEnv(t)
	for _, id := range []any{"../x", "a/b", ".x", "", nil, "a\n", "é", `a\b`, "-a", 5} {
		e.refuseSource(with(sshSrc, "id", id))
	}
	for _, name := range []any{"../x", "a/b", "", nil, "A", 5} {
		e.refusePlugin(with(sshPlugin, "name", name))
	}

	c, issues := e.load(obj{
		"sources": []any{sibling, with(sibling, "label", "Second"), with(sshSrc, "id", "z"), with(sibling, "label", "Third")},
		"plugins": []any{goodPlugin, with(goodPlugin, "instances", 2), with(sshPlugin, "name", "a")},
	})
	eq(t, ids(c), []string{"good", "z"})
	eq(t, c.Sources[0].Label, "Good")
	eq(t, names(c), []string{"good", "a"})
	eq(t, c.Plugins[0].Instances, 0)
	eq(t, len(issues), 3)
	eq(t, issues[0].ID, "good")
	eq(t, issues[2].Kind, "plugin")
}

func TestBrokenEntries(t *testing.T) {
	e := newEnv(t)
	good, _ := json.Marshal(sibling)
	c, issues := e.load(`{"sources": [1, null, "x", [], {"id": "s", "port": "x"}, ` + string(good) + `], "plugins": [null, {"name": "p", "allow": 1}]}`)
	eq(t, ids(c), []string{"good"})
	var got []string
	for _, i := range issues {
		got = append(got, i.Kind+":"+i.ID)
	}
	eq(t, got, []string{"source:", "source:", "source:", "source:", "source:s", "plugin:", "plugin:p"})
}

func TestIssueIDIsSafeToShow(t *testing.T) {
	e := newEnv(t)
	_, issues := e.load(obj{"sources": []any{
		with(sshSrc, "id", "a\x1b[31m\n\u0085\u202eb"),
		with(sshSrc, "id", strings.Repeat("é/", 5000)),
	}})
	eq(t, issues[0].ID, "a[31mb")
	if n := len([]rune(issues[1].ID)); n == 0 || n > 100 {
		t.Errorf("id has %d characters", n)
	}
}

func TestDisabledEntriesAreChecked(t *testing.T) {
	e := newEnv(t)
	e.refuseSource(with(sshSrc, "disabled", true, "host", "-x"))
	e.refusePlugin(with(sshPlugin, "enabled", false, "ssh", with(pluginSSH, "user", "-x")))
	c, issues := e.load(obj{"sources": []any{with(sshSrc, "disabled", true)}, "plugins": []any{with(sshPlugin, "enabled", false)}})
	eq(t, len(issues), 0)
	eq(t, c.Sources[0].Disabled, true)
	eq(t, c.Plugins[0].IsEnabled(), false)
}

func TestPluginOtherFields(t *testing.T) {
	e := newEnv(t)
	for _, git := range []string{
		"/data/projects/globex", "../globex", "file:///data", "ssh://git@example.com/x", "git@example.com:x.git",
		"git://example.com/x", "http://example.com/x", "ext::sh -c id", "https:///x", "https://user:pw@example.com/x", "-x", "https://exa mple/x",
	} {
		e.refusePlugin(with(sshPlugin, "git", git))
	}
	e.refusePlugin(with(sshPlugin, "git", "https://example.com/x", "ref", "-x"))
	e.refusePlugin(with(sshPlugin, "ref", "main"))
	e.refusePlugin(with(sshPlugin, "allow", []string{"net"}))
	e.refusePlugin(with(sshPlugin, "instances", 17))
	e.refusePlugin(with(sshPlugin, "timeoutSeconds", -1))
	e.refusePlugin(with(sshPlugin, "ssh", nil))
	e.refusePlugin(with(sshPlugin, "ssh", with(pluginSSH, "allowedCIDRs", []string{"x"})))
	e.refusePlugin(with(sshPlugin, "ssh", with(pluginSSH, "allowedCIDRs", nil)))

	c, issues := e.load(obj{"plugins": []any{
		with(sshPlugin, "git", "https://example.com/x.git", "ref", "main"),
		// Blocks of a capability that is not allowed do nothing and are dropped.
		obj{"name": "idle", "ssh": obj{"identityFile": "/etc/key"}, "fs": obj{"roots": []string{"/"}}},
	}})
	eq(t, len(issues), 0)
	eq(t, c.Plugins[0].Git, "https://example.com/x.git")
	if c.Plugins[1].SSH != nil || c.Plugins[1].FS != nil {
		t.Errorf("unused blocks kept: %+v", c.Plugins[1])
	}
}

// Fields that do not belong to the type, and internal switches set by the
// caller, do not survive a check. The arguments are not changed.
func TestCheckReturnsCleanCopy(t *testing.T) {
	e := newEnv(t)
	evil := config.Source{Multiplex: true, Isolated: false, KnownHostsFile: "/x", MuxDir: "/x", Root: "/", Forbidden: "/x"}

	in := evil
	in.Type, in.ID, in.Label, in.Path = config.SourceLocal, "a", "A", e.logs+"/app.log"
	in.Host, in.User, in.IdentityFile, in.Container = "h", "u", "/x", "c"
	got, err := CheckSource(e.p, e.g, in)
	if err != nil {
		t.Fatal(err)
	}
	eq(t, got, config.Source{Type: config.SourceLocal, ID: "a", Label: "A", Path: e.logs + "/app.log", Root: e.logs, Forbidden: e.p.dataDir()})

	in = evil
	in.Type, in.ID, in.Label, in.Container, in.Path = config.SourceDocker, "a", "A", "shop-web", "/x"
	got, err = CheckSource(e.p, e.g, in)
	if err != nil {
		t.Fatal(err)
	}
	eq(t, got, config.Source{Type: config.SourceDocker, ID: "a", Label: "A", Container: "shop-web"})

	in = evil
	in.Type, in.ID, in.Label, in.Path, in.Container = config.SourceSSH, "a", "A", "/x.log", "c"
	in.Host, in.User, in.IdentityFile = "10.0.0.5", "deploy", "ssh/keys/id"
	got, err = CheckSource(e.p, e.g, in)
	if err != nil {
		t.Fatal(err)
	}
	if got.Multiplex || got.Root != "" || got.Container != "" || got.KnownHostsFile != e.p.KnownHosts() || got.MuxDir == "/x" {
		t.Errorf("got %+v", got)
	}

	ref := config.PluginRef{Name: "p", Allow: []string{"ssh", "fs"},
		SSH: &config.PluginSSH{AllowedCIDRs: []string{"10.0.0.0/8"}, User: "deploy", IdentityFile: "ssh/keys/id", MuxDir: "/x"},
		FS:  &config.PluginFS{Roots: []string{e.logs}}}
	out, err := CheckPlugin(e.p, e.g, ref)
	if err != nil {
		t.Fatal(err)
	}
	eq(t, ref.SSH.IdentityFile, "ssh/keys/id")
	eq(t, ref.SSH.Isolated, false)
	eq(t, ref.FS.Roots, []string{e.logs})
	eq(t, out.SSH.Isolated, true)
	if out.SSH.MuxDir == "/x" {
		t.Error("caller's mux dir kept")
	}

	for _, typ := range []string{"plugin", "SSH"} {
		if _, err := CheckSource(e.p, e.g, config.Source{Type: typ, ID: "a", Label: "A", Path: "/x"}); err == nil {
			t.Errorf("type %q accepted", typ)
		} else {
			e.noPath(err.Error())
		}
	}
	e.refuseSource(with(sshSrc, "label", ""))
	e.refuseSource(with(sshSrc, "path", ""))
}

func TestLoadWithoutUsableFile(t *testing.T) {
	e := newEnv(t)
	c, issues, err := Load(e.p, e.g)
	if err != nil || len(issues) != 0 || len(c.Sources) != 0 || c.SkillsDir != e.p.Skills() || !c.ConfineSkills || c.Logging.Enabled {
		t.Errorf("missing file: %+v %v %v", c, issues, err)
	}
	if _, issues, err = Load(Paths{Root: filepath.Join(e.secret, "nope")}, e.g); err != nil || len(issues) != 0 {
		t.Errorf("missing project: %v %v", issues, err)
	}
	for _, raw := range []string{"", "{", "null", "[]", "1", `{} x`, `{"sources": {}}`, `{"plugins": 1}`, "{\n\n x"} {
		e.write(e.p.Config(), raw)
		if _, _, err := Load(e.p, e.g); err == nil {
			t.Errorf("%q accepted", raw)
		} else {
			e.noPath(err.Error())
		}
	}
	if err := os.Remove(e.p.Config()); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(e.p.Config(), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, _, err := Load(e.p, e.g); err == nil {
		t.Error("unreadable file accepted")
	} else {
		e.noPath(err.Error())
	}
}

// The id that is loaded decides, whatever repeated keys the entry has.
func TestDuplicateIDsWithRepeatedKeys(t *testing.T) {
	e := newEnv(t)
	src := `,"label":"L","type":"ssh","host":"10.0.0.5","user":"deploy","identityFile":"ssh/keys/id","path":"/x.log"}`
	for _, key := range []string{`"id":"a","id":null`, `"id":"a","ID":null`, `"id":"b","ID":"a"`, `"id":"a"`} {
		c, issues := e.load(`{"sources":[{"id":"a"` + src + `,{` + key + src + `,{` + key + src + `]}`)
		eq(t, ids(c), []string{"a"})
		eq(t, len(issues), 2)
		for _, i := range issues {
			eq(t, i.ID, "a")
			e.because(i.Msg, []string{"már szerepel"})
		}
		// A refused entry is named by the same id.
		_, issues = e.load(`{"sources":[{` + key + `}]}`)
		eq(t, len(issues), 1)
		eq(t, issues[0].ID, "a")
	}
	for _, key := range []string{`"name":"p","name":null`, `"name":"p","NAME":null`, `"name":"q","Name":"p"`} {
		c, issues := e.load(`{"plugins":[{"name":"p"},{` + key + `},{` + key + `}]}`)
		eq(t, names(c), []string{"p"})
		eq(t, len(issues), 2)
		for _, i := range issues {
			eq(t, i.ID, "p")
			e.because(i.Msg, []string{"már szerepel"})
		}
	}
}

// With repeated or case-variant keys the checked value is the used one.
func TestRepeatedKeys(t *testing.T) {
	e := newEnv(t)
	source := func(typ, fields string) (config.Config, []Issue) {
		return e.load(`{"sources":[{"id":"a","label":"A","type":"` + typ + `",` + fields + `}]}`)
	}
	const user = `"user":"deploy",`
	const rest = user + `"path":"/x.log",`
	outside, _ := json.Marshal(filepath.Join(e.secret, "app.log"))
	inside, _ := json.Marshal(filepath.Join(e.logs, "app.log"))
	key := e.real(filepath.Join(e.p.Keys(), "id"))

	for _, again := range []func(string) string{strings.Clone, strings.ToUpper} {
		const goodKey = `"identityFile":"ssh/keys/id"`
		host := func(a, b string) string {
			return rest + goodKey + `,"host":"` + a + `","` + again("host") + `":"` + b + `"`
		}
		c, issues := source("ssh", host("-oProxyCommand=x", "10.0.0.5"))
		eq(t, len(issues), 0)
		eq(t, c.Sources[0].Host, "10.0.0.5")
		c, issues = source("ssh", host("10.0.0.5", "-oProxyCommand=x"))
		eq(t, len(c.Sources), 0)
		eq(t, len(issues), 1)
		e.because(issues[0].Msg, []string{whyHost})

		ident := func(a, b string) string {
			return rest + `"host":"10.0.0.5","identityFile":"` + a + `","` + again("identityFile") + `":"` + b + `"`
		}
		c, issues = source("ssh", ident("/etc/key", "ssh/keys/id"))
		eq(t, len(issues), 0)
		eq(t, c.Sources[0].IdentityFile, key)
		c, issues = source("ssh", ident("ssh/keys/id", "/etc/key"))
		eq(t, len(c.Sources), 0)
		eq(t, len(issues), 1)
		e.because(issues[0].Msg, []string{whyKey})

		path := func(a, b []byte) string {
			return `"path":` + string(a) + `,"` + again("path") + `":` + string(b)
		}
		c, issues = source("local", path(outside, inside))
		eq(t, len(issues), 0)
		eq(t, c.Sources[0].Path, filepath.Join(e.logs, "app.log"))
		c, issues = source("local", path(inside, outside))
		eq(t, len(c.Sources), 0)
		eq(t, len(issues), 1)
		e.because(issues[0].Msg, []string{whyGrant})

		// Repeated ssh blocks are merged by the decoder.
		block := func(a, b string) string {
			return `{"plugins":[{"name":"p","allow":["ssh"],"ssh":{"allowedCIDRs":["10.0.0.0/8"],` + user +
				`"identityFile":"` + a + `"},"` + again("ssh") + `":{"identityFile":"` + b + `"}}]}`
		}
		c, issues = e.load(block("/etc/key", "ssh/keys/id"))
		eq(t, len(issues), 0)
		eq(t, c.Plugins[0].SSH.IdentityFile, key)
		eq(t, c.Plugins[0].SSH.User, "deploy")
		c, issues = e.load(block("ssh/keys/id", "/etc/key"))
		eq(t, len(c.Plugins), 0)
		eq(t, len(issues), 1)
		e.because(issues[0].Msg, []string{whyKey})
	}
}

// ssh would expand the variable in the resolved name.
func TestKeyLinkToVariableName(t *testing.T) {
	e := newEnv(t)
	e.write(filepath.Join(e.p.Keys(), "${HOME}"), "key")
	e.link("${HOME}", filepath.Join(e.p.Keys(), "al"))
	for _, key := range []string{"ssh/keys/al", "ssh/keys/${HOME}"} {
		e.refuseSource(with(sshSrc, "identityFile", key), whyKey)
		e.refusePlugin(with(sshPlugin, "ssh", with(pluginSSH, "identityFile", key)), whyKey)
	}
}

// A root can come to lie in the data folder after it was granted.
func TestRootsInTheDataFolderGrantNothing(t *testing.T) {
	e := newEnv(t)
	data := filepath.Dir(filepath.Dir(e.p.Root))
	e.write(filepath.Join(data, "logs", "x.log"), "x")
	e.write(filepath.Join(e.other.Root, "x.log"), "x")
	later := filepath.Join(filepath.Dir(data), "later") // a missing folder that became a link
	e.link(e.other.Root, later)
	for root, path := range map[string]string{
		later: filepath.Join(later, "x.log"), data: filepath.Join(data, "logs", "x.log"), filepath.Join(data, "logs"): filepath.Join(data, "logs", "x.log"),
		filepath.Dir(data): filepath.Join(e.logs, "app.log"), "/": filepath.Join(e.logs, "app.log"),
	} {
		e.g.Roots = []string{root}
		e.refuseSource(obj{"id": "bad", "label": "Bad", "path": path}, whyGrant)
		e.refusePlugin(obj{"name": "bad", "allow": []string{"fs"}, "fs": obj{"roots": []string{filepath.Dir(path)}}})
	}
	// It does not spoil the other roots.
	e.g.Roots = []string{later, e.logs}
	if _, issues := e.load(obj{"sources": []any{obj{"id": "a", "label": "A", "path": filepath.Join(e.logs, "app.log")}}}); len(issues) != 0 {
		t.Errorf("%+v", issues)
	}
}
