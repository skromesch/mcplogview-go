package configure

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/skromesch/mcplogview-go/internal/config"
)

func TestAddRemovePreservesOtherSettings(t *testing.T) {
	p := filepath.Join(t.TempDir(), "sub", "mcplogview.json")
	_ = os.MkdirAll(filepath.Dir(p), 0o755)
	_ = os.WriteFile(p, []byte(`{
  "custom": {"keep": [1, 2]},
  "transport": {"mode": "http", "port": 4444},
  "sources": [{"id": "old", "label": "Old", "path": "/x.log"}]
}`), 0o644)

	f, err := Open(p)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Add(config.Source{Type: config.SourceDocker, ID: "api", Label: "API", Container: "my-api", Path: "junk"}); err != nil {
		t.Fatal(err)
	}
	if err := f.Add(config.Source{ID: "old", Label: "dup", Path: "/y"}); err == nil {
		t.Fatal("duplicate id must be rejected")
	}
	if err := f.Save(); err != nil {
		t.Fatal(err)
	}

	data, _ := os.ReadFile(p)
	var generic map[string]json.RawMessage
	if err := json.Unmarshal(data, &generic); err != nil {
		t.Fatalf("saved file is not valid JSON: %v\n%s", err, data)
	}
	if !strings.Contains(string(generic["custom"]), `"keep"`) || !strings.Contains(string(generic["transport"]), "4444") {
		t.Fatalf("unmanaged settings lost:\n%s", data)
	}
	if strings.Index(string(data), `"transport"`) > strings.Index(string(data), `"sources"`) {
		t.Fatalf("sources should come after transport:\n%s", data)
	}
	if strings.Contains(string(data), `"junk"`) || strings.Contains(string(data), `"port"`) && strings.Contains(string(data), `"container": "my-api"`) && strings.Count(string(data), `"port"`) > 1 {
		t.Fatalf("inapplicable fields must be dropped:\n%s", data)
	}

	// the result must load through the real loader
	cfg, err := config.Load(p)
	if err != nil {
		t.Fatalf("saved config does not load: %v\n%s", err, data)
	}
	ids := []string{}
	for _, s := range cfg.Sources {
		ids = append(ids, s.ID)
	}
	if strings.Join(ids, ",") != "mcplogview-self,old,api" {
		t.Fatalf("sources: %v", ids)
	}

	f2, _ := Open(p)
	if err := f2.Remove("old"); err != nil {
		t.Fatal(err)
	}
	if err := f2.Remove("nope"); err == nil {
		t.Fatal("removing an unknown id must fail")
	}
	_ = f2.Save()
	if f3, _ := Open(p); len(f3.Sources) != 1 || f3.Sources[0].ID != "api" {
		t.Fatalf("%+v", f3.Sources)
	}
}

func TestOpenMissingFileAndNormalize(t *testing.T) {
	f, err := Open(filepath.Join(t.TempDir(), "new.json"))
	if err != nil || len(f.Sources) != 0 {
		t.Fatalf("%v %+v", err, f)
	}
	if err := f.Add(config.Source{ID: "a", Label: "A", Path: "/a.log", Port: 99, Host: "stale"}); err != nil {
		t.Fatal(err)
	}
	if s := f.Sources[0]; s.Port != 0 || s.Host != "" || s.Type != config.SourceLocal {
		t.Fatalf("local source not normalized: %+v", s)
	}
	if err := f.Add(config.Source{Type: config.SourceSSH, ID: "s", Label: "S", Host: "h", User: "u", IdentityFile: "/k", Path: "/p"}); err != nil {
		t.Fatal(err)
	}
	if f.Sources[1].Port != 22 {
		t.Fatalf("ssh default port: %+v", f.Sources[1])
	}
	if err := f.Add(config.Source{Type: config.SourceDocker, ID: "d", Label: "D", Container: "bad name;"}); err == nil {
		t.Fatal("invalid container must be rejected")
	}
}

func TestOpenRejectsBrokenJSON(t *testing.T) {
	p := filepath.Join(t.TempDir(), "c.json")
	_ = os.WriteFile(p, []byte(`{ not json`), 0o644)
	if _, err := Open(p); err == nil {
		t.Fatal("expected error; a broken file must never be silently overwritten")
	}
}

func TestParseSSHG(t *testing.T) {
	home, _ := os.UserHomeDir()
	_ = home
	out := []byte("host prod\nhostname 10.0.0.12\nuser ubuntu\nport 2222\nidentityfile ~/.ssh/definitely-not-here\nidentityfile /etc/hosts\n")
	h := parseSSHG("prod", out)
	if h.HostName != "10.0.0.12" || h.User != "ubuntu" || h.Port != 2222 {
		t.Fatalf("%+v", h)
	}
	if h.IdentityFile != "/etc/hosts" {
		t.Fatalf("must pick the first identity file that exists: %q", h.IdentityFile)
	}
}

func TestSetDisabledRoundTrip(t *testing.T) {
	p := filepath.Join(t.TempDir(), "c.json")
	f, _ := Open(p)
	_ = f.Add(config.Source{ID: "a", Label: "A", Path: "/a"})
	_ = f.Add(config.Source{ID: "b", Label: "B", Path: "/b"})
	if err := f.SetDisabled("b", true); err != nil {
		t.Fatal(err)
	}
	if err := f.SetDisabled("zzz", true); err == nil {
		t.Fatal("unknown id must fail")
	}
	_ = f.Save()

	data, _ := os.ReadFile(p)
	if strings.Count(string(data), `"disabled"`) != 1 {
		t.Fatalf("only the disabled source carries the flag:\n%s", data)
	}
	g, _ := Open(p)
	_ = g.SetDisabled("b", false)
	_ = g.Save()
	data, _ = os.ReadFile(p)
	if strings.Contains(string(data), "disabled") {
		t.Fatalf("re-enabling removes the key again:\n%s", data)
	}
}

func TestUpdateTransportKeepsOtherKeysAndLocksDownTokenFiles(t *testing.T) {
	p := filepath.Join(t.TempDir(), "c.json")
	_ = os.WriteFile(p, []byte(`{"transport":{"mode":"stdio","httpsKey":"/k.pem","futureKey":{"a":1}},"sources":[]}`), 0o644)

	f, _ := Open(p)
	if err := f.UpdateTransport(map[string]any{"mode": "http", "port": 4000, "authToken": "0123456789abcdef0123"}); err != nil {
		t.Fatal(err)
	}
	if err := f.Save(); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(p)
	for _, want := range []string{`"futureKey"`, `"httpsKey"`, `"port": 4000`, `"mode": "http"`} {
		if !strings.Contains(string(data), want) {
			t.Fatalf("%s lost:\n%s", want, data)
		}
	}
	if st, _ := os.Stat(p); st.Mode().Perm() != 0o600 {
		t.Fatalf("a file with a token must be owner-only, got %v", st.Mode().Perm())
	}
	g, _ := Open(p)
	tr, _ := g.Transport()
	if tr.Mode != "http" || tr.Port != 4000 || tr.AuthToken == "" || tr.Host != "127.0.0.1" {
		t.Fatalf("Transport(): %+v", tr)
	}

	// removing the token (nil) deletes the key; permissions are never widened
	_ = g.UpdateTransport(map[string]any{"authToken": nil})
	_ = g.Save()
	data, _ = os.ReadFile(p)
	if strings.Contains(string(data), "authToken") {
		t.Fatalf("token key should be gone:\n%s", data)
	}
	if st, _ := os.Stat(p); st.Mode().Perm() != 0o600 {
		t.Fatalf("existing restrictive permissions must be kept, got %v", st.Mode().Perm())
	}
}

func TestNewTokenIsRandomAndLongEnough(t *testing.T) {
	a, _ := NewToken()
	b, _ := NewToken()
	if a == b || len(a) < 16 || strings.ContainsAny(a, "+/= ") {
		t.Fatalf("%q %q", a, b)
	}
}

func writeCfg(t *testing.T, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "mcplogview.json")
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

// rawSources returns the saved sources as generic objects.
func rawSources(t *testing.T, p string) []map[string]any {
	t.Helper()
	data, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Sources []map[string]any `json:"sources"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatalf("%v\n%s", err, data)
	}
	return doc.Sources
}

func reopen(t *testing.T, f *File) *File {
	t.Helper()
	if err := f.Save(); err != nil {
		t.Fatal(err)
	}
	g, err := Open(f.Path)
	if err != nil {
		t.Fatal(err)
	}
	return g
}

func TestSaveKeepsUnknownSourceKeys(t *testing.T) {
	p := writeCfg(t, `{"sources":[{"id":"a","label":"A","path":"/x","team":"ops","Multiplex":true}]}`)
	f, _ := Open(p)
	if err := f.SetDisabled("a", true); err != nil {
		t.Fatal(err)
	}
	f = reopen(t, f)
	s := rawSources(t, p)[0]
	if s["team"] != "ops" || s["disabled"] != true || s["Multiplex"] != true {
		t.Fatalf("%v", s)
	}
	_ = f.SetDisabled("a", false)
	f = reopen(t, f)
	s = rawSources(t, p)[0]
	if _, ok := s["disabled"]; ok || s["team"] != "ops" {
		t.Fatalf("%v", s)
	}
	if err := f.Update("a", config.Source{ID: "b", Label: "B", Path: "/y"}); err != nil {
		t.Fatal(err)
	}
	f = reopen(t, f)
	s = rawSources(t, p)[0]
	if s["id"] != "b" || s["team"] != "ops" {
		t.Fatalf("%v", s)
	}
	if err := f.Remove("b"); err != nil {
		t.Fatal(err)
	}
	if err := f.Add(config.Source{ID: "b", Label: "B", Path: "/y"}); err != nil {
		t.Fatal(err)
	}
	reopen(t, f)
	if s = rawSources(t, p)[0]; s["team"] != nil {
		t.Fatalf("re-added source kept team: %v", s)
	}
}

func TestUnknownKeysFollowTheirSource(t *testing.T) {
	p := writeCfg(t, `{"sources":[{"id":"a","label":"A","path":"/a","t":1},{"id":"b","label":"B","path":"/b","t":2},{"id":"c","label":"C","path":"/c"}]}`)
	f, _ := Open(p)
	f.Sources[0], f.Sources[2] = f.Sources[2], f.Sources[0] // c, b, a
	f.Sources = f.Sources[1:]                               // b, a
	reopen(t, f)
	got := rawSources(t, p)
	if len(got) != 2 || got[0]["id"] != "b" || got[0]["t"] != float64(2) || got[1]["id"] != "a" || got[1]["t"] != float64(1) {
		t.Fatalf("%v", got)
	}
}

func TestOddCaseKnownKeyNotDuplicated(t *testing.T) {
	p := writeCfg(t, `{"sources":[{"id":"a","Label":"A","Path":"/x","team":"ops"}]}`)
	f, _ := Open(p)
	_ = f.SetDisabled("a", true)
	reopen(t, f)
	data, _ := os.ReadFile(p)
	if strings.Count(strings.ToLower(string(data)), `"path"`) != 1 || strings.Count(strings.ToLower(string(data)), `"label"`) != 1 {
		t.Fatalf("%s", data)
	}
}

func TestSaveWithoutUnknownKeysIsUnchanged(t *testing.T) {
	p := writeCfg(t, `{"sources":[{"id":"a","label":"A","path":"/x"}]}`)
	f, _ := Open(p)
	f.Sources[0].Hint = "h"
	want, _ := json.Marshal(f.Sources)
	if err := f.Save(); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(p)
	var indented bytes.Buffer
	_ = json.Indent(&indented, want, "  ", "  ")
	if exp := "{\n  \"sources\": " + indented.String() + "\n}\n"; string(data) != exp {
		t.Fatalf("got %s want %s", data, exp)
	}
}

func TestUpdateRejectsTakenID(t *testing.T) {
	p := writeCfg(t, `{"sources":[{"id":"a","label":"A","path":"/a"},{"id":"b","label":"B","path":"/b"}]}`)
	f, _ := Open(p)
	if err := f.Update("a", config.Source{ID: "b", Label: "A", Path: "/a"}); err == nil {
		t.Fatal("taken id must fail")
	}
	if err := f.Update("zz", config.Source{ID: "zz", Label: "A", Path: "/a"}); err == nil {
		t.Fatal("unknown id must fail")
	}
	if err := f.Update("a", config.Source{ID: "a", Label: "A2", Path: "/a2"}); err != nil {
		t.Fatal(err)
	}
	if f.Sources[0].Label != "A2" || f.Sources[1].ID != "b" {
		t.Fatalf("%+v", f.Sources)
	}
}

func TestDigestChangesWithContent(t *testing.T) {
	p := writeCfg(t, `{"sources":[]}`)
	f, _ := Open(p)
	d1 := f.Digest()
	if len(d1) != 64 {
		t.Fatalf("digest %q", d1)
	}
	if err := os.WriteFile(p, []byte(`{"sources":[],"x":1}`), 0o644); err != nil {
		t.Fatal(err)
	}
	g, _ := Open(p)
	if g.Digest() == d1 {
		t.Fatal("digest must change")
	}
	n, _ := Open(filepath.Join(t.TempDir(), "new.json"))
	if n.Digest() != "" {
		t.Fatal("new file digest must be empty")
	}
}

// After a power cut the file must have the old or the new content, so the new
// one has to be on the disk before it takes the place of the old one.
func TestSaveSyncsBeforeTheRename(t *testing.T) {
	defer func() { syncFile = (*os.File).Sync }()
	path := filepath.Join(t.TempDir(), "mcplogview.json")
	const old = `{"sources":[]}`
	for _, c := range []struct {
		err   error
		saved bool
	}{
		{nil, true},
		{&os.PathError{Op: "sync", Path: "x", Err: errors.ErrUnsupported}, true}, // some network file systems
		{&os.PathError{Op: "sync", Path: "x", Err: syscall.EINVAL}, true},
		{&os.PathError{Op: "sync", Path: "x", Err: syscall.EIO}, false},
	} {
		if err := os.WriteFile(path, []byte(old), 0o600); err != nil {
			t.Fatal(err)
		}
		f, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := f.Add(config.Source{ID: "web", Label: "Web", Path: "/var/log/a.log"}); err != nil {
			t.Fatal(err)
		}
		synced := ""
		syncFile = func(tmp *os.File) error {
			b, _ := os.ReadFile(tmp.Name())
			synced = string(b)
			if now, _ := os.ReadFile(path); string(now) != old {
				t.Error("the file was replaced before the sync")
			}
			return c.err
		}
		if err := f.Save(); (err == nil) != c.saved {
			t.Errorf("%v: Save returned %v", c.err, err)
		}
		now, _ := os.ReadFile(path)
		if !strings.Contains(synced, `"web"`) {
			t.Errorf("%v: synced %q", c.err, synced)
		}
		if want := map[bool]string{true: synced, false: old}[c.saved]; string(now) != want {
			t.Errorf("%v: the file has %q", c.err, now)
		}
		if ents, _ := os.ReadDir(filepath.Dir(path)); len(ents) != 1 {
			t.Errorf("left behind: %v", ents)
		}
	}
}
