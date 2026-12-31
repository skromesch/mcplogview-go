package project

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/skromesch/mcplogview-go/internal/config"
	"github.com/skromesch/mcplogview-go/internal/hub/lang"
)

// export returns the entries of the zip by name, without the project's folder.
func (e *env) export(plugins bool) (Export, map[string]string) {
	e.t.Helper()
	return e.exportIn(lang.Hungarian, plugins)
}

func (e *env) exportIn(l lang.Lang, plugins bool) (Export, map[string]string) {
	e.t.Helper()
	ex, err := ReadExport(e.p, plugins, 200, l)
	e.must(err)
	data, err := ex.Zip(time.Now())
	e.must(err)
	z, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	e.must(err)
	out := map[string]string{}
	for _, f := range z.File {
		name, ok := strings.CutPrefix(f.Name, filepath.Base(e.p.Root)+"/")
		if !ok || !fs.ValidPath(f.Name) || !f.Mode().IsRegular() || f.Mode().Perm() != 0o600 || out[name] != "" {
			e.t.Errorf("entry %q %v", f.Name, f.Mode())
		}
		r, err := f.Open()
		e.must(err)
		b, err := io.ReadAll(r)
		e.must(err)
		out[name] = string(b)
	}
	return ex, out
}

func (e *env) config(cfg any) {
	e.t.Helper()
	b, err := json.Marshal(cfg)
	e.must(err)
	e.write(e.p.Config(), string(b))
}

func entries(files map[string]string) (out []string) {
	for n := range files {
		out = append(out, n)
	}
	slices.Sort(out)
	return out
}

func holds(t *testing.T, text string, want ...string) {
	t.Helper()
	for _, w := range want {
		if absent, no := strings.CutPrefix(w, "!"); strings.Contains(text, absent) == no {
			t.Errorf("%s: %s", w, text)
		}
	}
}

// load writes the files into a new folder and opens the config like mcplogview.
func (e *env) unpacked(files map[string]string) config.Config {
	e.t.Helper()
	dir := e.t.TempDir()
	for n, text := range files {
		e.write(filepath.Join(dir, filepath.FromSlash(n)), text)
	}
	c, err := config.Load(filepath.Join(dir, "mcplogview.json"))
	if err != nil {
		e.t.Fatalf("%v: %s", err, files["mcplogview.json"])
	}
	return c
}

var exported = obj{
	"transport": obj{"authToken": "MARK-TOKEN-0123456789"}, "skillsDir": "MARK-DIR", "futureTop": "MARK-TOP",
	"sources": []any{
		with(sshSrc, "id", "web", "identityFile", "/data/MARK-PATH/ssh/keys/id", "futureSource", "MARK-SOURCE", "hint", "Look <here>"),
		with(remoteDocker, "id", "api", "port", 2222, "disabled", true),
		obj{"type": "local", "id": "hubfile", "label": "L", "path": "/logs/MARK-LOCAL/app.log"},
		obj{"id": "untyped", "label": "L", "path": "/logs/MARK-LOCAL/app.log"},
		obj{"type": "docker", "id": "hubbox", "label": "L", "container": "MARK-BOX"},
		with(sshSrc, "id", "web", "path", "/second"),
		with(sshSrc, "id", "nouser", "user", nil),
		with(sshSrc, "id", "badkey", "identityFile", "ssh/keys/MARK KEY"),
		with(sshSrc, "id", "pasted", "description", "-----BEGIN OPENSSH PRIVATE KEY----- MARK-PASTED"),
		with(sshSrc, "id", "config", "identityFile", "ssh/keys/config"),
		3,
	},
	"plugins": []any{
		obj{"name": "kit", "allow": []string{"ssh"}, "futurePlugin": "MARK-PLUGIN", "opts": obj{"password": "MARK-OPT", "n": json.Number("12345678901234567890")},
			"ssh": obj{"allowedCIDRs": []string{"10.77.0.0/16"}, "user": "logs", "identityFile": "ssh/keys/id", "futureSSH": 1}, "fs": obj{"roots": []string{"/srv/MARK-UNUSED"}}},
		obj{"name": "reader", "allow": []string{"fs"}, "fs": obj{"roots": []string{"/srv/MARK-ROOT"}}},
		obj{"name": "lost", "git": "https://git.example/lost.git", "ref": "v1"},
		obj{"name": "leaky", "git": "https://me:MARK-GIT@git.example/x.git", "ref": "v1"},
		obj{"name": "query", "git": "https://git.example/x.git?token=MARK-GIT"},
		obj{"name": "holder", "opts": obj{"key": "-----BEGIN RSA PRIVATE KEY----- MARK-PASTED"}},
		obj{"name": "kit"}, obj{"name": "../up"},
	},
}

func newExport(t *testing.T) *env {
	e := newEnv(t)
	e.config(exported)
	e.write(filepath.Join(e.p.Keys(), "id"), "MARK-KEYFILE")
	for n, text := range map[string]string{"web.md": "# Web", "api.md": "# Api", "hubfile.md": "MARK-SKILL", "gone.md": "MARK-SKILL"} {
		e.write(filepath.Join(e.p.Skills(), n), text)
	}
	for n, text := range map[string]string{"kit/init.lua": "return {}", "kit/lib/a.lua": "return 1", "kit/.git/config": "MARK-GIT", "kit/._x": "MARK-MAC",
		"kit/key.pem": "-----BEGIN EC PRIVATE KEY-----\nMARK-PASTED", "reader.lua": "return 2", "stray/init.lua": "MARK-STRAY", ".old-kit.X/init.lua": "MARK-STRAY"} {
		e.write(filepath.Join(e.p.Plugins(), n), text)
	}
	return e
}

func TestExportForAProjectAdmin(t *testing.T) {
	e := newExport(t)
	ex, files := e.export(false)
	eq(t, entries(files), []string{"OLVASSEL.md", "log-skills/api.md", "log-skills/web.md", "mcplogview.json"})
	for n, text := range files {
		holds(t, n+text, "!MARK", "!"+e.p.dataDir(), "!10.77.", "!future", "!transport")
	}
	holds(t, files["mcplogview.json"], "!plugins", "Look <here>", `"disabled": true`)
	readme := files["OLVASSEL.md"]
	holds(t, readme, "pluginjei kimaradtak", "- hubfile: ", "- untyped: ", "- hubbox: ", "- nouser: ", "- pasted: ", "- badkey: ", "!kit",
		"~/.ssh/id", "~/.ssh/hub-config", "web, api", "olyan mező", "10.0.0.5:2222", "másik mappát")
	eq(t, []int{ex.Sources, ex.Skills, ex.Plugins, ex.Hosts}, []int{3, 2, 0, 0})

	home, err := os.UserHomeDir()
	e.must(err)
	c := e.unpacked(files)
	eq(t, ids(c), []string{"mcplogview-self", "web", "api", "config"})
	eq(t, c.Sources[1], config.Source{Type: "ssh", ID: "web", Label: "Bad", Hint: "Look <here>", Host: "10.0.0.5", Port: 22, User: "deploy",
		IdentityFile: filepath.Join(home, ".ssh", "id"), Path: "/var/log/app.log", StrictHostKeyChecking: true})
	eq(t, c.Sources[3].IdentityFile, filepath.Join(home, ".ssh", "hub-config"))
}

func TestExportForASystemAdministrator(t *testing.T) {
	e := newExport(t)
	ex, files := e.export(true)
	eq(t, entries(files), []string{"OLVASSEL.md", "log-skills/api.md", "log-skills/web.md", "mcplogview.json", "plugins/kit/init.lua", "plugins/kit/lib/a.lua", "plugins/reader.lua"})
	cfg := files["mcplogview.json"]
	holds(t, cfg, "MARK-OPT", "12345678901234567890", "10.77.0.0/16", "https://git.example/lost.git")
	for n, text := range files {
		holds(t, n+strings.ReplaceAll(text, "MARK-OPT", ""), "!MARK", "!"+e.p.dataDir())
	}
	readme := files["OLVASSEL.md"]
	holds(t, readme, "jelszó", "- reader: ", "- lost", "futureTop", "futureSource", "futurePlugin", "futureSSH", "transport", "- holder: ", "plugins/kit/key.pem", "leaky", "query", "!pluginjei kimaradtak", "kit: fs", "--config mcplogview.json lost\n")
	eq(t, ex.Plugins, 5)

	c := e.unpacked(files)
	eq(t, names(c), []string{"kit", "reader", "lost", "leaky", "query"})
	kit, reader := c.Plugins[0], c.Plugins[1]
	if home, _ := os.UserHomeDir(); kit.SSH.IdentityFile != filepath.Join(home, ".ssh", "id") || kit.FS != nil {
		t.Errorf("%+v", kit)
	}
	if reader.IsEnabled() || reader.FS != nil || len(reader.Allow) > 0 {
		t.Errorf("%+v", reader)
	}
	if c.Plugins[3].Git+c.Plugins[3].Ref+c.Plugins[4].Git != "" {
		t.Errorf("%+v", c.Plugins[3:])
	}
}

// A field that the config gets in future is a decision here, too.
func TestExportKnowsAllFields(t *testing.T) {
	eq(t, jsonKeys(config.Source{}), []string{"type", "id", "label", "description", "hint", "path", "container", "host", "port", "user", "identityFile", "strictHostKeyChecking", "disabled"})
	eq(t, jsonKeys(config.PluginRef{}), []string{"name", "enabled", "allow", "ssh", "fs", "http", "timeoutSeconds", "instances", "opts", "git", "ref", "subdir", "path"})
	eq(t, jsonKeys(config.PluginSSH{}), []string{"allowedCIDRs", "user", "identityFile", "port", "strictHostKeyChecking"})
	eq(t, jsonKeys(config.PluginFS{}), []string{"roots"})
	eq(t, jsonKeys(config.PluginHTTP{}), []string{"baseURL", "tokenFile", "caFile"})
	eq(t, jsonKeys(config.Config{}), []string{"sources", "skillsDir", "transport", "logging", "pluginDirs", "plugins"})
}

func TestExportKeepsAllKnownPluginFields(t *testing.T) {
	e := newEnv(t)
	block := obj{"name": "kit", "description": "Orders\nof the <shop>", "enabled": false, "allow": []any{"ssh", "http"}, "timeoutSeconds": 7.0, "instances": 2.0, "opts": obj{"a": "<b>"}, "git": "https://git.example/kit.git", "ref": "v1", "subdir": "tools/logs",
		"ssh":  obj{"allowedCIDRs": []any{"10.0.0.0/8"}, "user": "logs", "identityFile": "ssh/keys/id", "port": 2222.0, "strictHostKeyChecking": true},
		"http": obj{"baseURL": "http://api.example/v1", "tokenFile": "secrets/kit-token", "caFile": "secrets/nul"}}
	e.config(obj{"plugins": []any{block}})
	_, files := e.export(true)
	var got struct{ Plugins []obj }
	e.must(json.Unmarshal([]byte(files["mcplogview.json"]), &got))
	block["ssh"].(obj)["identityFile"] = "~/.ssh/id"
	block["http"].(obj)["tokenFile"], block["http"].(obj)["caFile"] = "~/.config/mcplogview/secrets/"+filepath.Base(e.p.Root)+"/kit-token", "~/.config/mcplogview/secrets/"+filepath.Base(e.p.Root)+"/hub-nul"
	eq(t, got.Plugins, []obj{block})
}

// What is no text cannot be shown, so it is like a field nobody knows.
func TestExportDescriptions(t *testing.T) {
	e := newEnv(t)
	e.config(obj{"plugins": []any{obj{"name": "odd", "description": obj{"x": "MARK"}}, obj{"name": "leaky", "description": "-----BEGIN OPENSSH PRIVATE KEY-----"}, obj{"name": "none", "description": nil}}})
	ex, files := e.export(true)
	eq(t, ex.Plugins, 2)
	holds(t, files["mcplogview.json"], "odd", "none", "!MARK", "!description", "!leaky")
	holds(t, files["OLVASSEL.md"], "odd: description", "- leaky", "!MARK")
}

func TestExportKnownHosts(t *testing.T) {
	e := newEnv(t)
	line := func(host string) string {
		return host + " " + strings.TrimSpace(string(ssh.MarshalAuthorizedKey(newSigner(t, ssh.KeyAlgoED25519).PublicKey())))
	}
	web, mail, other := line("10.0.0.5"), line("[10.0.0.9]:2222"), line("10.0.0.10")
	e.write(e.p.KnownHosts(), web+" MARK comment\n# MARK\n"+mail+"\n"+other+"\n@revoked "+line("mark.example")+"\n"+line("*.mark.example")+"\n")
	e.config(obj{"sources": []any{sibling, with(sibling, "id", "db", "host", "10.0.0.7")}})
	ex, files := e.export(false)
	eq(t, files["known_hosts"], web+"\n"+mail+"\n"+other+"\n")
	eq(t, ex.Hosts, 3)
	holds(t, files["OLVASSEL.md"], "2 további sor", "- 10.0.0.7:22", "!- 10.0.0.5", "!mark.example")

	known, err := ReadKnownHosts(e.p)
	e.must(err)
	own, others, more, hidden := known.Trusted([]config.Source{{Type: "ssh", Host: "10.0.0.5", Port: 22}}, 1)
	if len(own) != 1 || len(others) != 1 || !more || hidden != 2 {
		t.Errorf("%v %v %v %d", own, others, more, hidden)
	}
	ex, err = ReadExport(e.p, false, 1, lang.Hungarian)
	e.must(err)
	eq(t, ex.Hosts, 2)
}

func TestExportFollowsNoLinks(t *testing.T) {
	e := newEnv(t)
	outside := filepath.Join(e.secret, "app.log")
	e.write(outside, "MARK")
	e.config(obj{"sources": []any{sibling}, "plugins": []any{obj{"name": "kit"}, obj{"name": "file"}, obj{"name": "dir"}}})
	e.write(filepath.Join(e.p.Plugins(), "kit", "init.lua"), "return {}")
	e.write(filepath.Join(e.p.Skills(), "x.md"), "x")
	e.link(outside, filepath.Join(e.p.Plugins(), "kit", "a.lua"))
	e.link(e.secret, filepath.Join(e.p.Plugins(), "kit", "lib"))
	e.link(filepath.Join(e.p.Keys(), "id"), filepath.Join(e.p.Plugins(), "kit", "inside"))
	e.link(outside, filepath.Join(e.p.Plugins(), "file.lua"))
	e.link(e.secret, filepath.Join(e.p.Plugins(), "dir"))
	e.link(outside, filepath.Join(e.p.Skills(), "good.md"))
	_, files := e.export(true)
	eq(t, entries(files), []string{"OLVASSEL.md", "mcplogview.json", "plugins/kit/init.lua"})
	for _, text := range files {
		holds(t, text, "!MARK", "!"+e.secret)
	}
	holds(t, files["OLVASSEL.md"], "plugins/kit/a.lua", "plugins/kit/lib", "plugins/kit/inside", "plugins/file.lua", "plugins/dir", "log-skills/good.md")

	// Folders and files that must be plain refuse the whole download.
	for _, path := range []string{e.p.Skills(), e.p.Plugins(), e.p.KnownHosts(), e.p.Config()} {
		e.must(os.RemoveAll(path))
		e.link(e.secret, path)
		if _, err := ReadExport(e.p, true, 200, lang.Hungarian); err == nil || strings.Contains(err.Error(), e.secret) {
			t.Errorf("%s: %v", path, err)
		}
		e.must(os.Remove(path))
	}
	_, files = e.export(true) // without any file
	eq(t, entries(files), []string{"OLVASSEL.md", "mcplogview.json"})
	eq(t, ids(e.unpacked(files)), []string{"mcplogview-self"})
}

func TestExportNamesAndLimits(t *testing.T) {
	e := newEnv(t)
	e.config(obj{"plugins": []any{obj{"name": "big"}, obj{"name": "kit"}}})
	list := []string{"init.lua", "UP.lua"}
	if runtime.GOOS != "windows" {
		list = append(list, "a\\..\\b.lua", "a:b", "a\nb")
	}
	for _, n := range list {
		e.write(filepath.Join(e.p.Plugins(), "kit", n), "x")
	}
	e.must(os.MkdirAll(filepath.Join(e.p.Plugins(), "big"), 0o700))
	for i := range MaxTreeFiles + 1 {
		e.must(os.WriteFile(filepath.Join(e.p.Plugins(), "big", fmt.Sprint(i)), nil, 0o600))
	}
	_, files := e.export(true)
	eq(t, entries(files), []string{"OLVASSEL.md", "mcplogview.json", "plugins/kit/UP.lua", "plugins/kit/init.lua"})
	eq(t, names(e.unpacked(files)), []string{"kit"})
	holds(t, files["OLVASSEL.md"], "- big: ", "!a\nb")

	var ex Export
	if !ex.add("log-skills/web.md", nil) || ex.add("log-skills/Web.md", nil) || ex.add("log-skills/web.md", nil) {
		t.Error("names that differ in case only would overwrite each other")
	}
	for _, bad := range []string{"", "/a", "a/../b", "../a", "a\\b", "a:b", "a\nb", "a./b", "a /b", "a\u202eb", "a\xffb"} {
		if safeEntry(bad) {
			t.Errorf("%q is accepted", bad)
		}
	}
	for _, good := range []string{"plugins/kit/init.lua", "log-skills/a.b_c-1.md", "plugins/kit/ő.lua"} {
		if !safeEntry(good) {
			t.Errorf("%q is refused", good)
		}
	}
}

func TestExportOfABrokenConfig(t *testing.T) {
	e := newEnv(t)
	for _, cfg := range []string{"{\n\"sources\": MARK }", "[]", `{"sources": "MARK"}`, "null"} {
		e.write(e.p.Config(), cfg)
		if _, err := ReadExport(e.p, true, 200, lang.Hungarian); err == nil || strings.Contains(err.Error(), "MARK") || errors.Is(err, ErrStorage) {
			t.Errorf("%s: %v", cfg, err)
		}
	}
}

// The counts before a download are those of the download.
func TestCountExport(t *testing.T) {
	e := newExport(t)
	for _, plugins := range []bool{false, true} {
		ex, _ := e.export(plugins)
		n, err := CountExport(e.p, plugins)
		e.must(err)
		eq(t, n, ExportCounts{Sources: ex.Sources, AllSources: 11, Skills: ex.Skills, Plugins: ex.Plugins, AllPlugins: 8})
	}
	e.write(e.p.Config(), "MARK")
	if _, err := CountExport(e.p, true); err == nil || strings.Contains(err.Error(), "MARK") {
		t.Error(err)
	}
}

// The readme must not promise more than it does.
func TestExportReadmeOnWhatIsNotNamed(t *testing.T) {
	e := newExport(t)
	for _, plugins := range []bool{false, true} {
		_, files := e.export(plugins)
		holds(t, files["OLVASSEL.md"], "Nincs külön felsorolva", "gazdátlan", "leírások", "tippek", "ahogy beírták", "!stray", "!gone.md")
	}
	e.config(obj{})
	_, files := e.export(true)
	holds(t, files["OLVASSEL.md"], "Nincs külön felsorolva", "!A fentieken kívül semmi")
}

// Counting obeys the limits of a download without holding its files.
func TestCountingKeepsNoText(t *testing.T) {
	ex := Export{counting: true}
	half := make([]byte, MaxTreeSize/2)
	if !ex.add("a.md", half) || !ex.add("b.md", half) || ex.add("c.md", []byte("x")) || ex.add("A.md", nil) {
		t.Error("other limits than those of a download")
	}
	for _, f := range ex.files {
		if f.data != nil {
			t.Errorf("%s is kept", f.name)
		}
	}
}

// The readme is in the language of the page.
func TestEnglishExport(t *testing.T) {
	for _, plugins := range []bool{true, false} {
		e := newEnv(t)
		e.write(e.p.Config(), `{"sources":[{"type":"local","id":"files","label":"F","path":"/var/log/x"}],"plugins":[{"name":"none"}],"other":1}`)
		_, files := e.exportIn(lang.English, plugins)
		readme := files["README.md"]
		if readme == "" || files["OLVASSEL.md"] != "" || strings.ContainsAny(readme, "áéíóöőúüű"+lang.T("", "")) || !strings.Contains(readme, "a project from the hub") || !strings.Contains(readme, "only the hub can reach") {
			t.Errorf("plugins %t: %s", plugins, readme)
		}
	}
}
