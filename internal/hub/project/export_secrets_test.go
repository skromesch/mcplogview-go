package project

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/skromesch/mcplogview-go/internal/config"
)

// What the hub can recognise as its own secret or path is left out wherever
// somebody wrote it, and the readme tells where without repeating it.
func TestExportLeavesOutWhatIsTheHubs(t *testing.T) {
	e := newEnv(t)
	token := "mlv_" + strings.Repeat("aB3-_", 8) + "xyz"
	dir := e.p.dataDir()
	real, err := filepath.EvalSymlinks(dir)
	e.must(err)
	e.config(obj{"sources": []any{
		with(sshSrc, "id", "hinted", "hint", "use "+token),
		with(sshSrc, "id", "labelled", "label", "see "+dir+"/projects"),
		with(sshSrc, "id", "resolved", "description", real),
		with(sshSrc, "id", "fine", "hint", "a token starts with mlv_ and is long"),
		with(sshSrc, "id", token),
		with(sshSrc, "id", "skilled"),
	}, "plugins": []any{
		obj{"name": "described", "description": token},
		obj{"name": "keyed", "opts": obj{token: 1}},
		obj{"name": "nested", "opts": obj{"a": []any{obj{"b": dir}}}},
		obj{"name": "kit", token: 1},
	}})
	e.write(filepath.Join(e.p.Skills(), "skilled.md"), "Use "+token)
	e.write(filepath.Join(e.p.Skills(), "fine.md"), "fine")
	for n, text := range map[string]string{"init.lua": "return {}", "a.lua": "x = '" + token + "'", "b.lua": "x = '" + dir + "/hub.db'", token + ".lua": ""} {
		e.write(filepath.Join(e.p.Plugins(), "kit", n), text)
	}
	ex, files := e.export(true)
	eq(t, entries(files), []string{"OLVASSEL.md", "log-skills/fine.md", "mcplogview.json", "plugins/kit/init.lua"})
	for n, text := range files {
		holds(t, n+text, "!"+token, "!"+dir, "!"+real)
	}
	eq(t, []int{ex.Sources, ex.Plugins}, []int{2, 1})
	holds(t, files["OLVASSEL.md"], "- hinted: a hub egyik tokenje van", "- labelled: a hub adatmappájának", "- resolved: a hub adatmappájának", "- described: ", "- keyed: ", "- nested: ",
		"log-skills/skilled.md: a hub egyik tokenje van", "plugins/kit/a.lua: ", "plugins/kit/b.lua: ")

	_, files = e.export(false)
	for n, text := range files {
		holds(t, n+text, "!"+token, "!"+dir, "!"+real)
	}
}

// The folder of the hub's image has a short name that other servers use, too.
func TestExportKnowsTheDataFolder(t *testing.T) {
	own := newOwn(Paths{Root: "/data/projects/shop"})
	for text, want := range map[string]bool{
		"/data/projects/shop": true, "see /data/hub.db.": true, "file:///data/projects/shop/x": true, "'/data/projects/blog/ssh/keys/id'": true, "/data/hub.log": true,
		"/data": false, "/data/projects": false, "/data/projects/shopper": false, "/data/projects/app/x.log": false, "/data/app/x.log": false, "/srv/data/projects/shop": false, "./data/projects/shop": false,
	} {
		if got := own.in([]byte(text)) != ""; got != want {
			t.Errorf("%s: %v", text, got)
		}
	}
	own = newOwn(Paths{Root: "/srv/hub-data/projects/shop"})
	for text, want := range map[string]bool{"/srv/hub-data": true, "/srv/hub-data, there": true, "/srv/hub-data/x": true, "/srv/hub-database": false, "/x/srv/hub-data": false} {
		if got := own.in([]byte(text)) != ""; got != want {
			t.Errorf("%s: %v", text, got)
		}
	}
}

// The options go out as written, so what an escape or a repeated key hides from
// one look must not get through.
func TestExportChecksTheDecodedOptions(t *testing.T) {
	e := newEnv(t)
	e.write(e.p.Config(), `{"plugins":[
		{"name":"escaped","opts":{"key":"-----BEGIN \u0050RIVATE KEY-----"}},
		{"name":"twice","opts":{"key":"-----BEGIN PRIVATE KEY-----","key":"x"}},
		{"name":"deep","opts":{"a":[{"b":{"-----BEGIN PRIVATE\u0020KEY-----":1}, "b":2}]}},
		{"name":"numbers","opts":{"n":12345678901234567890,"a":"x","a":"y"}}]}`)
	ex, files := e.export(true)
	eq(t, ex.Plugins, 1)
	holds(t, files["mcplogview.json"], "12345678901234567890", "!RIVATE")
	holds(t, files["OLVASSEL.md"], "- escaped: privát kulcs", "- twice: privát kulcs", "- deep: privát kulcs")
}

// The path of a remote source belongs to another server, whatever it is. A
// secret in it stays here, and so does a path of the hub in the other fields.
func TestExportKeepsPathsOfOtherServers(t *testing.T) {
	e := newEnv(t)
	dir := e.p.dataDir()
	token := "mlv_" + strings.Repeat("aB3-_", 8) + "xyz"
	e.config(obj{"sources": []any{
		with(sshSrc, "id", "app", "path", dir+"/app.log"),
		with(sshSrc, "id", "project", "path", e.p.Root+"/app.log"),
		with(sshSrc, "id", "token", "path", "/srv/"+token+"/app.log"),
		with(sshSrc, "id", "key", "path", "/srv/PRIVATE KEY-----"),
		with(sshSrc, "id", "hinted", "path", dir+"/app.log", "hint", "like "+dir+"/app.log"),
	}})
	_, files := e.export(false)
	eq(t, ids(e.unpacked(files)), []string{"mcplogview-self", "app", "project"})
	holds(t, files["OLVASSEL.md"], "- token: a hub egyik tokenje", "- key: privát kulcs", "- hinted: a hub adatmappájának", "!"+token)

	x := exporter{own: newOwn(Paths{Root: "/data/projects/shop"})}
	for _, path := range []string{"/srv/logs/app.log", "/data/projects/shop/app.log"} {
		s := config.Source{Type: "ssh", ID: "app", Label: "App", Host: "10.0.0.5", User: "app", IdentityFile: "ssh/keys/id", Path: path}
		if got, why := x.source(s); why != "" || got.Path != path {
			t.Errorf("%s: %q %s", path, got.Path, why)
		}
	}
}
