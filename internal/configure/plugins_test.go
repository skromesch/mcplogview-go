package configure

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSetPluginEnabledKeepsTheRestOfTheFile(t *testing.T) {
	p := filepath.Join(t.TempDir(), "c.json")
	orig := `{"custom": 1, "sources": [], "plugins": [
		{"name": "b", "git": "https://x/b.git", "ref": "v1", "zz": true},
		{"name": "a", "enabled": false, "allow": ["fs"], "fs": {"roots": ["/var/log"]}}]}`
	if err := os.WriteFile(p, []byte(orig), 0o644); err != nil {
		t.Fatal(err)
	}
	f, err := Open(p)
	if err != nil {
		t.Fatal(err)
	}
	if !f.HasPlugin("a") || f.HasPlugin("nope") {
		t.Fatal("HasPlugin")
	}
	if err := f.SetPluginEnabled("b", false); err != nil {
		t.Fatal(err)
	}
	if err := f.SetPluginEnabled("a", true); err != nil {
		t.Fatal(err)
	}
	if err := f.SetPluginEnabled("nope", true); err == nil {
		t.Fatal("unknown plugin must fail")
	}
	if err := f.Save(); err != nil {
		t.Fatal(err)
	}
	f, _ = Open(p)
	ps, err := f.Plugins()
	if err != nil || len(ps) != 2 || ps[0] != (PluginState{"b", false}) || ps[1] != (PluginState{"a", true}) {
		t.Fatalf("%+v %v", ps, err)
	}
	data, _ := os.ReadFile(p)
	s := string(data)
	// key order inside each entry is kept; "enabled" stays where it was
	if !strings.Contains(s, `"custom": 1`) ||
		!(strings.Index(s, `"ref"`) < strings.Index(s, `"zz"`) && strings.Index(s, `"zz"`) < strings.Index(s, `"enabled": false`)) ||
		!(strings.Index(s, `"enabled": true`) < strings.Index(s, `"allow"`)) {
		t.Fatalf("file not preserved:\n%s", s)
	}
}

func TestSetPluginKeepsOtherPlugins(t *testing.T) {
	p := filepath.Join(t.TempDir(), "c.json")
	orig := `{"sources": [], "plugins": [{"name": "b",   "x": [1,  2]}, {"name": "a", "v": 1}]}`
	_ = os.WriteFile(p, []byte(orig), 0o644)
	f, _ := Open(p)
	if err := f.SetPlugin("a", json.RawMessage(`{"name":"a","v":2}`)); err != nil {
		t.Fatal(err)
	}
	if err := f.SetPlugin("c", json.RawMessage(`{"name":"c"}`)); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{`{"name":"zz"}`, `{"v":1}`, `[1]`, `nope`} {
		if err := f.SetPlugin("a", json.RawMessage(bad)); err == nil {
			t.Fatalf("%s must be rejected", bad)
		}
	}
	if err := f.Save(); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(p)
	var doc struct {
		Plugins []json.RawMessage `json:"plugins"`
	}
	if err := json.Unmarshal(data, &doc); err != nil || len(doc.Plugins) != 3 {
		t.Fatalf("%v %s", err, data)
	}
	if compactJSON(t, doc.Plugins[0]) != `{"name":"b","x":[1,2]}` {
		t.Fatalf("%s", data)
	}
	var names []string
	ps, _ := f.Plugins()
	for _, pl := range ps {
		names = append(names, pl.Name)
	}
	if strings.Join(names, ",") != "b,a,c" || !strings.Contains(compactJSON(t, doc.Plugins[1]), `"v":2`) {
		t.Fatalf("%v %s", names, doc.Plugins[1])
	}
}

func TestRemovePlugin(t *testing.T) {
	p := filepath.Join(t.TempDir(), "c.json")
	_ = os.WriteFile(p, []byte(`{"plugins": [{"name": "b"}, {"name": "a"}]}`), 0o644)
	f, _ := Open(p)
	if err := f.RemovePlugin("zz"); err == nil {
		t.Fatal("unknown plugin must fail")
	}
	if err := f.RemovePlugin("b"); err != nil {
		t.Fatal(err)
	}
	if f.HasPlugin("b") || !f.HasPlugin("a") {
		t.Fatal("wrong plugin removed")
	}
}

func compactJSON(t *testing.T, b []byte) string {
	t.Helper()
	var buf bytes.Buffer
	if err := json.Compact(&buf, b); err != nil {
		t.Fatal(err)
	}
	return buf.String()
}

func TestSetPluginGitKeepsTheRestOfTheBlock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mcplogview.json")
	text := `{"plugins":[{"name":"a","git":"https://git.example/a"},{"opts":{"n":12345678901234567890},"git":"https://git.example/old","name":"b","ref":"v1","x":1}]}`
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range [][4]string{
		{"https://git.example/new", "", "tools/logs", `{"opts":{"n":12345678901234567890},"git":"https://git.example/new","name":"b","x":1,"subdir":"tools/logs"}`},
		{"https://git.example/new", "v2", "", `{"opts":{"n":12345678901234567890},"git":"https://git.example/new","name":"b","x":1,"ref":"v2"}`},
	} {
		if err := f.SetPluginGit("b", c[0], c[1], c[2]); err != nil {
			t.Fatal(err)
		}
		items, err := f.pluginItems()
		if err != nil || len(items) != 2 || string(items[1]) != c[3] || string(items[0]) != `{"name":"a","git":"https://git.example/a"}` {
			t.Errorf("%s %v", items, err)
		}
	}
	if f.SetPluginGit("none", "x", "", "") == nil {
		t.Error("a plugin that is not there")
	}
}

func TestSetKey(t *testing.T) {
	const obj = `{"b": 12345678901234567890, "a": {"z": 1, "y": 2}, "c": null}`
	for _, c := range []struct{ obj, key, val, want string }{
		{obj, "a", `[1]`, `{"b":12345678901234567890,"a":[1],"c":null}`},
		{obj, "d", `"x"`, `{"b":12345678901234567890,"a":{"z": 1, "y": 2},"c":null,"d":"x"}`},
		{obj, "b", "", `{"a":{"z": 1, "y": 2},"c":null}`},
		{obj, "none", "", `{"b":12345678901234567890,"a":{"z": 1, "y": 2},"c":null}`},
		{"", "a", "1", `{"a":1}`},
		{"[]", "a", "1", ""},
	} {
		var o, v json.RawMessage
		if c.obj != "" {
			o = json.RawMessage(c.obj)
		}
		if c.val != "" {
			v = json.RawMessage(c.val)
		}
		if got, err := SetKey(o, c.key, v); string(got) != c.want || (err != nil) != (c.want == "") {
			t.Errorf("%+v: %s %v", c, got, err)
		}
	}
}

// The characters of HTML have no meaning in the file, so people read them as typed.
func TestPluginsKeepTheCharactersOfHTML(t *testing.T) {
	path := filepath.Join(t.TempDir(), "c.json")
	if err := os.WriteFile(path, []byte(`{"plugins":[{"name":"a","opts":{"q":"<x> & y"}},{"name":"b"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, err := range []error{f.SetPlugin("b", []byte(`{"name":"b","opts":{"<k>":"1&2"}}`)), f.SetPluginEnabled("b", false), f.SetPluginGit("a", "https://git.example/x?a&b", "", ""), f.Save()} {
		if err != nil {
			t.Fatal(err)
		}
	}
	got, _ := os.ReadFile(path)
	if s := string(got); strings.Contains(s, `\u00`) || !strings.Contains(s, "<x> & y") || !strings.Contains(s, "<k>") || !strings.Contains(s, "a&b") {
		t.Error(s)
	}
}
