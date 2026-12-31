package project

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/skromesch/mcplogview-go/internal/config"
	"github.com/skromesch/mcplogview-go/internal/pluginmgr"
)

func (e *env) read(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return "error"
	}
	return string(b)
}

func (e *env) must(err error) {
	e.t.Helper()
	if err != nil {
		e.t.Fatal(err)
	}
}

func TestReadPlugins(t *testing.T) {
	e := newEnv(t)
	e.write(e.p.Config(), `{"sources":[],"plugins":[{"name":"a","x-note":1},{"name":"a"},{"name":"b","NAME":"c"},{"name":"b"},{"Name":"d"},{"name":"e","enabled":"no"},{"name":"f","allow":["ssh"]}]}`)
	f, err := ReadPlugins(e.p, e.g)
	e.must(err)
	var got []string
	for _, x := range f.Entries {
		got = append(got, fmt.Sprintf("%s/%s/%t", x.Name, x.Key, x.Refused != ""))
	}
	if want := []string{"a/a/false", "a//true", "c//false", "b//false", "d//false", "e/e/true", "f/f/true"}; !slices.Equal(got, want) {
		t.Errorf("%q, want %q", got, want)
	}
	if !f.Editable || len(f.Digest) != 64 || f.Find("f") != 6 || f.Find("d") != -1 || f.Find("") != -1 {
		t.Errorf("%+v", f)
	}
	for _, text := range []string{`{"plugins":[1]}`, `{"sources":[{"id":1}],"plugins":[]}`} {
		e.write(e.p.Config(), text)
		if f, err := ReadPlugins(e.p, e.g); err != nil || f.Editable {
			t.Errorf("%s: %v %+v", text, err, f)
		}
	}
	e.write(e.p.Config(), `{"plugins":{}}`)
	if _, err := ReadPlugins(e.p, e.g); err == nil {
		t.Error("no error")
	}
}

func TestParsePluginBlock(t *testing.T) {
	raw, r, err := ParsePluginBlock("\n {\"name\": \"a\", \"x-note\": {\"Name\": 1e400}, \"opts\": {\"a\": 1, \"A\": 2}, \"ssh\": {\"user\": \"u\", \"x\": 1}}\n")
	if err != nil || r.Name != "a" || r.SSH.User != "u" || !strings.Contains(string(raw), "1e400") {
		t.Fatalf("%s %+v %v", raw, r, err)
	}
	for text, want := range map[string]string{
		"":                             "hiányzik",
		"{\n\"name\": \"a\",\n}":       "(3. sor)",
		`{"name":"a"} {}`:              "hibás JSON",
		`{"name":"a"} x`:               "hibás JSON",
		`[]`:                           "objektum",
		`null`:                         "objektum",
		`{"name":"a","name":"b"}`:      "többször",
		`{"name":"a","n\u0061me":"b"}`: "többször",
		`{"name":"a","opts":{"x":[{"y":1,"y":2}]}}`: "többször",
		`{"name":"a","Git":"x"}`:                    "„git”",
		`{"name":"a","\u017fsh":{}}`:                "„ssh”",
		`{"name":"a","ssh":{"USER":""}}`:            "„user”",
		`{"name":"a","fs":{"Roots":[]}}`:            "„roots”",
		`{"name":"a","enabled":"yes"}`:              "enabled",
		`{"name":1}`:                                "name",
		"{\"name\":\"\xff\"}":                       "karakter",
	} {
		if _, _, err := ParsePluginBlock(text); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want %s", text, err, want)
		}
	}
}

func TestPluginGitHost(t *testing.T) {
	hosts := []string{"git.example", "alt.example:8443"}
	// Fine when there is no list.
	elsewhere := map[string]string{"https://alt.example/a": "alt.example", "https://git.example:443/a": "git.example:443", "https://git.example./a": "git.example.",
		"https://git.example.evil.test/a": "git.example.evil.test", "https://evil.test/git.example/a": "evil.test", "https://10.0.0.5:8443/a": "10.0.0.5:8443", "https://[::1]/a": "[::1]"}
	for address, want := range map[string]string{
		"https://git.example/a/b.git":       "git.example",
		"https://GIT.Example/a":             "git.example",
		"https://alt.example:8443/a":        "alt.example:8443",
		"https://alt.example/a":             "",
		"https://git.example:443/a":         "",
		"https://git.example:/a":            "",
		"https://git.example./a":            "",
		"https://git.example.evil.test/a":   "",
		"https://evil.test/git.example/a":   "",
		"https://git.example@evil.test/a":   "",
		"https://u:p@git.example/a":         "",
		"https://u@git.example/a":           "",
		`https://git.example\@evil.test/a`:  "",
		`https://evil.test\.git.example/a`:  "",
		"https://git.example?x=/a":          "",
		"https://git.example/a?token=x":     "",
		"https://git.example/a?":            "",
		"https://git.example/a#b":           "",
		"https://git.example/a b":           "",
		"https://git.example/a\nb":          "",
		"http://git.example/a":              "",
		"HTTPS://git.example/a":             "",
		"ssh://git@git.example/a":           "",
		"git@git.example:a/b":               "",
		"ext::sh -c x https://git.example/": "",
		"file:///srv/x":                     "",
		"/srv/x":                            "",
		"https://git.example":               "",
		"https://git.example/":              "",
		"https://git.example//":             "",
		"https://alt.example:8443/":         "",
		"https://10.0.0.5:8443/a":           "",
		"https://[::1]/a":                   "",
		"https://git%2eexample/a":           "",
		"https://-git.example/a":            "",
		"https://gït.example/a":             "",
		"":                                  "",
	} {
		got, err := PluginGitHost(address, hosts)
		if got != want || (err == nil) != (want != "") {
			t.Errorf("%q: %q %v", address, got, err)
		}
		if err != nil && strings.Contains(err.Error(), "example/") {
			t.Errorf("%q is in the error %v", address, err)
		}
		if want == "" {
			want = elsewhere[address]
		}
		if got, err := PluginGitHost(address, nil); got != want || (err == nil) != (want != "") {
			t.Errorf("%q without a list: %q %v", address, got, err)
		}
	}
}

func filesOf(commit string, files map[string]string) PluginFetch {
	return func(_ context.Context, _ pluginmgr.Repo, dir string) (string, error) {
		for name, text := range files {
			path := filepath.Join(dir, name)
			if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o700), os.WriteFile(path, []byte(text), 0o600)); err != nil {
				return "", err
			}
		}
		return commit, nil
	}
}

func yes() error { return nil }

// installGit installs what fetch gets, without a trial.
func installGit(ctx context.Context, p Paths, r config.PluginRef, replace bool, fetch PluginFetch, allowed func() error) (string, error) {
	e, err := InstallPlugin(ctx, p, PluginInstall{Name: r.Name, Replace: replace, Allowed: allowed,
		Try: func(context.Context, string) error { return nil },
		Get: func(ctx context.Context, dir string) (pluginmgr.LockEntry, error) {
			commit, err := fetch(ctx, pluginmgr.Repo{URL: r.Git, Ref: r.Ref, Subdir: r.Subdir}, dir)
			return pluginmgr.LockEntry{Git: r.Git, Ref: r.Ref, Subdir: r.Subdir, Commit: commit}, err
		}})
	return e.Commit, err
}

// hidden lists what a sync may have left behind.
func (e *env) hidden() (out []string) {
	entries, _ := os.ReadDir(e.p.Plugins())
	for _, x := range entries {
		if strings.HasPrefix(x.Name(), ".") {
			out = append(out, x.Name())
		}
	}
	return out
}

func TestInstallPlugin(t *testing.T) {
	e := newEnv(t)
	r := config.PluginRef{Name: "demo", Git: "https://git.example/demo", Ref: "v1"}
	live := filepath.Join(e.p.Plugins(), "demo", "init.lua")
	install := func(replace bool, f PluginFetch, ok func() error) (string, error) {
		return installGit(context.Background(), e.p, r, replace, f, ok)
	}
	commit, err := install(false, filesOf("c1", map[string]string{"init.lua": "one", "lib/a.lua": "a"}), yes)
	if err != nil || commit != "c1" || e.read(live) != "one" {
		t.Fatalf("%q %v %q", commit, err, e.read(live))
	}
	// The next version replaces it as a whole.
	commit, err = install(false, filesOf("c2", map[string]string{"init.lua": "two"}), yes)
	if err != nil || commit != "c2" || e.read(live) != "two" || e.read(filepath.Join(e.p.Plugins(), "demo", "lib", "a.lua")) != "error" {
		t.Fatalf("%q %v %q", commit, err, e.read(live))
	}
	sum, _ := NewLiveFiles().Digest(e.p, "demo", 5*time.Second)
	second := pluginmgr.LockEntry{Git: r.Git, Ref: r.Ref, Commit: "c2", SHA256: sum}
	if got, err := InstalledPlugins(e.p); err != nil || len(got) != 1 || got["demo"] != second || sum == "" {
		t.Errorf("%v %v", got, err)
	}

	outside := filepath.Join(e.secret, "app.log")
	link := func(name, to string) PluginFetch {
		return func(ctx context.Context, r pluginmgr.Repo, dir string) (string, error) {
			_, _ = filesOf("", map[string]string{"init.lua": "bad"})(ctx, r, dir)
			_ = os.Remove(filepath.Join(dir, name))
			return "c3", errors.Join(os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0o700), os.Symlink(to, filepath.Join(dir, name)))
		}
	}
	failed := errors.New("failed")
	done, cancel := context.WithCancel(context.Background())
	for name, c := range map[string]struct {
		fetch PluginFetch
		ok    func() error
		want  error
	}{
		"fetch":          {func(context.Context, pluginmgr.Repo, string) (string, error) { return "", failed }, yes, failed},
		"not allowed":    {filesOf("c3", map[string]string{"init.lua": "bad"}), func() error { return failed }, failed},
		"no init.lua":    {filesOf("c3", map[string]string{"main.lua": "bad"}), yes, ErrPluginFiles},
		"init.lua a dir": {filesOf("c3", map[string]string{"init.lua/x": "bad"}), yes, ErrPluginFiles},
		"link":           {link("init.lua", outside), yes, ErrPluginFiles},
		"deep link":      {link("a/b", outside), yes, ErrPluginFiles},
		"folder link":    {link("a", e.secret), yes, ErrPluginFiles},
		"inner link":     {link("a", "init.lua"), yes, ErrPluginFiles},
	} {
		if _, err := install(true, c.fetch, c.ok); !errors.Is(err, c.want) {
			t.Errorf("%s: %v, want %v", name, err, c.want)
		}
		if got, _ := InstalledPlugins(e.p); e.read(live) != "two" || got["demo"] != second || len(e.hidden()) != 0 {
			t.Errorf("%s: %q, %v, left %q", name, e.read(live), got, e.hidden())
		}
	}
	if _, err := installGit(done, e.p, r, false, filesOf("c3", map[string]string{"init.lua": "bad"}), func() error { cancel(); return nil }); !errors.Is(err, context.Canceled) || e.read(live) != "two" {
		t.Errorf("%v %q", err, e.read(live))
	}
	if e.read(outside) != "x\n" {
		t.Error("a file outside changed")
	}
}

func TestInstallKeepsWhatIsNotItsOwn(t *testing.T) {
	e := newEnv(t)
	r := config.PluginRef{Name: "demo", Git: "https://git.example/demo"}
	fetch := filesOf("c1", map[string]string{"init.lua": "new"})
	place := filepath.Join(e.p.Plugins(), "demo")
	e.write(filepath.Join(place, "init.lua"), "mine")
	asked := false
	if _, err := installGit(context.Background(), e.p, r, false, func(ctx context.Context, r pluginmgr.Repo, dir string) (string, error) {
		asked = true
		return fetch(ctx, r, dir)
	}, yes); !errors.Is(err, ErrPluginFolder) || asked {
		t.Errorf("%v, asked %t", err, asked)
	}
	eq(t, e.read(filepath.Join(place, "init.lua")), "mine")
	_, err := installGit(context.Background(), e.p, r, true, fetch, yes)
	e.must(err)
	eq(t, e.read(filepath.Join(place, "init.lua")), "new")

	// A file has precedence over the folder, so a sync would be without effect.
	e.write(place+".lua", "file")
	if _, err := installGit(context.Background(), e.p, r, true, fetch, yes); err == nil {
		t.Error("no error")
	}
	e.must(os.Remove(place + ".lua"))

	// Links are neither followed nor replaced.
	e.must(os.RemoveAll(place))
	e.must(os.Symlink(e.secret, place))
	if _, err := installGit(context.Background(), e.p, r, true, fetch, yes); err == nil {
		t.Error("no error")
	}
	e.must(os.RemoveAll(e.p.Plugins()))
	e.must(os.Symlink(e.secret, e.p.Plugins()))
	if _, err := installGit(context.Background(), e.p, r, true, fetch, yes); !errors.Is(err, ErrStorage) || strings.Contains(err.Error(), e.secret) {
		t.Errorf("%v", err)
	}
	entries, _ := os.ReadDir(e.secret)
	if len(entries) != 1 {
		t.Errorf("the folder outside has %v", entries)
	}
}

func TestInstallCleansUpAfterACrash(t *testing.T) {
	e := newEnv(t)
	e.write(filepath.Join(e.p.Plugins(), ".sync-"+"OLD", "x"), "")
	_, err := installGit(context.Background(), e.p, config.PluginRef{Name: "demo", Git: "https://git.example/demo"}, false, filesOf("c1", map[string]string{"init.lua": ""}), yes)
	e.must(err)
	if len(e.hidden()) != 0 {
		t.Errorf("left %q", e.hidden())
	}
}

// A project that is deleted while its plugin is fetched does not come back.
func TestInstallIntoADeletedProject(t *testing.T) {
	e := newEnv(t)
	_, err := installGit(context.Background(), e.p, config.PluginRef{Name: "demo", Git: "https://git.example/demo"}, false, func(ctx context.Context, r pluginmgr.Repo, dir string) (string, error) {
		commit, err := filesOf("c1", map[string]string{"init.lua": ""})(ctx, r, dir)
		return commit, errors.Join(err, os.RemoveAll(e.p.Root))
	}, yes)
	if err == nil {
		t.Error("no error")
	}
	if _, err := os.Lstat(e.p.Root); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the folder is back: %v", err)
	}
}

// A crash between the two renames of a sync leaves the running version under
// another name only.
func TestOldPluginComesBackAfterACrash(t *testing.T) {
	r := config.PluginRef{Name: "demo", Git: "https://git.example/demo"}
	failed := errors.New("failed")
	crash := func(t *testing.T) (*env, string) {
		e := newEnv(t)
		_, err := installGit(context.Background(), e.p, r, false, filesOf("c1", map[string]string{"init.lua": "one"}), yes)
		e.must(err)
		e.must(os.Rename(filepath.Join(e.p.Plugins(), "demo"), filepath.Join(e.p.Plugins(), ".old-"+"demo.X")))
		e.write(filepath.Join(e.p.Plugins(), ".sync-"+"Y", "init.lua"), "half")
		return e, filepath.Join(e.p.Plugins(), "demo", "init.lua")
	}
	t.Run("by the next sync", func(t *testing.T) {
		e, live := crash(t)
		_, err := installGit(context.Background(), e.p, r, false, func(context.Context, pluginmgr.Repo, string) (string, error) { return "", failed }, yes)
		if !errors.Is(err, failed) || e.read(live) != "one" || len(e.hidden()) != 0 {
			t.Errorf("%v %q, left %q", err, e.read(live), e.hidden())
		}
	})
	t.Run("by the start of the project", func(t *testing.T) {
		e, live := crash(t)
		restorePlugins(e.p, nil)
		eq(t, e.read(live), "one")
	})
	t.Run("by the manager", func(t *testing.T) {
		h := newHub(t)
		h.add(acme)
		h.config(acme, `{"plugins":[{"name":"demo"}]}`)
		h.write(filepath.Join(h.root(acme), "plugins", ".old-"+"demo.X", "init.lua"), "return { api_version = 1, setup = function() end }")
		h.must(h.m.Refresh(acme))
		if st := h.m.Status(acme); st.Plugins != 1 {
			t.Errorf("%+v", st)
		}
	})
	t.Run("not over a new version", func(t *testing.T) {
		e, live := crash(t)
		e.write(live, "two")
		restorePlugins(e.p, nil)
		eq(t, e.read(live), "two")
	})
	t.Run("only a folder with a plugin's name", func(t *testing.T) {
		e := newEnv(t)
		e.write(filepath.Join(e.p.Plugins(), ".old-"+"..x", "init.lua"), "")
		e.write(filepath.Join(e.p.Plugins(), ".old-"+"file.x"), "")
		e.link(e.secret, filepath.Join(e.p.Plugins(), ".old-"+"link.x"))
		restorePlugins(e.p, nil)
		for _, name := range []string{"file", "link"} {
			if _, err := os.Lstat(filepath.Join(e.p.Plugins(), name)); err == nil {
				t.Errorf("%s was put into place", name)
			}
		}
	})
}

func TestDetailHasTheCause(t *testing.T) {
	e := newEnv(t)
	e.must(os.RemoveAll(filepath.Join(e.p.Root, "ssh")))
	e.write(filepath.Join(e.p.Root, "ssh"), "")
	_, err := GenerateKey(e.p, "k")
	if !errors.Is(err, ErrStorage) || strings.Contains(err.Error(), "directory") || err.Error() != errSSHDir.Error() {
		t.Errorf("%v", err)
	}
	if d := Detail(err).Error(); !strings.HasPrefix(d, err.Error()) || !strings.Contains(d, "not a directory") || strings.Contains(d, "\n") {
		t.Errorf("%q", d)
	}
	plain := errors.New("plain")
	if Detail(plain) != plain || Detail(nil) != nil {
		t.Error("another error was changed")
	}
}

// Only the sync needs the path: a block that is there already goes on working.
func TestPluginGitHostWithoutAPath(t *testing.T) {
	for _, address := range []string{"https://git.example", "https://git.example/", "https://git.example//", "https://git.example:8443/"} {
		_, err := PluginGitHost(address, nil)
		if err == nil || !strings.Contains(err.Error(), "only names a host") || !strings.Contains(err.Error(), "csak a hoszt van") {
			t.Errorf("%s: %v", address, err)
		}
		e := newEnv(t)
		if _, err := CheckPlugin(e.p, e.g, config.PluginRef{Name: "x", Git: address}); err != nil {
			t.Errorf("%s keeps the plugin from loading: %v", address, err)
		}
	}
}
