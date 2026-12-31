package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/skromesch/mcplogview-go/internal/config"
	"github.com/skromesch/mcplogview-go/internal/configure"
)

func TestAddSavesWhatItChecked(t *testing.T) {
	sandbox(t)
	home, _ := os.UserHomeDir()
	if err := os.MkdirAll(home, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "x.log"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(t.TempDir(), "c.json")
	if code, _, e := run(t, "add", "local", "--id", "a", "--path", "~/x.log", "--config", p); code != 0 {
		t.Fatalf("%d %s", code, e)
	}
	if got := sourceByID(t, p, "a").Path; got != filepath.Join(home, "x.log") {
		t.Errorf("path %q", got)
	}
	cwd, _ := os.Getwd()
	for key, want := range map[string]string{"keys/k": filepath.Join(cwd, "keys/k"), "~/k": filepath.Join(home, "k")} {
		id := "s" + filepath.Base(filepath.Dir(key))
		id = strings.ReplaceAll(id, "~", "home")
		if code, _, e := run(t, "add", "ssh", "--no-check", "--id", id, "--host", "h", "--user", "u", "--identity-file", key, "--path", "/x", "--config", p); code != 0 {
			t.Fatalf("%d %s", code, e)
		}
		if got := sourceByID(t, p, id).IdentityFile; got != want {
			t.Errorf("identity file %q, want %q", got, want)
		}
	}
}

func TestEditFileStartsAgainWhenTheFileChanges(t *testing.T) {
	p := writeSources(t, sandbox(t), "")
	src := func(id string) config.Source { return config.Source{ID: id, Label: "L", Path: "/x"} }
	tries := 0
	err := editFile(p, func(f *configure.File) error {
		if tries++; tries == 1 {
			writeSources(t, filepath.Dir(p), `{"id":"theirs","label":"L","path":"/x"}`)
		}
		return f.Add(src("mine"))
	})
	if err != nil || tries != 2 {
		t.Fatalf("%v after %d tries", err, tries)
	}
	sourceByID(t, p, "mine")
	sourceByID(t, p, "theirs")
}

// steps hands out one answer per read and calls the hook of an answer before.
type steps struct {
	answers []string
	before  map[int]func()
	n       int
}

func (s *steps) Read(p []byte) (int, error) {
	if h := s.before[s.n]; h != nil {
		h()
	}
	s.n++
	return copy(p, s.answers[s.n-1]+"\n"), nil
}

func TestWizardKeepsChangesOfOthers(t *testing.T) {
	work := sandbox(t)
	const a, b = `{"id":"a","label":"A","path":"/etc/hosts"}`, `{"id":"b","label":"B","path":"/etc/hosts"}`
	p := writeSources(t, work, a)
	in := &steps{
		answers: []string{"4", "1", "y", "4", "1", "y", "9"}, // remove a, twice; quit
		before:  map[int]func(){2: func() { writeSources(t, work, a+","+b) }},
	}
	code, out := runWizard(t, in)
	if code != 0 || !strings.Contains(out, "not saved") || !strings.Contains(out, "repeat") || !strings.Contains(out, "✓ removed a") {
		t.Fatalf("exit %d\n%s", code, out)
	}
	if data, _ := os.ReadFile(p); strings.Contains(string(data), `"a"`) || !strings.Contains(string(data), `"b"`) {
		t.Errorf("%s", data)
	}
}

func TestWizardKeepsATokenChangedMeanwhile(t *testing.T) {
	work := sandbox(t)
	p := filepath.Join(work, config.LocalConfigName)
	const theirs = `{"transport":{"mode":"http","authToken":"their-token-0123456789"},"sources":[]}`
	if err := os.WriteFile(p, []byte(`{"sources":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	in := &steps{
		answers: []string{"2", "1", "5"}, // server mode, stdio; quit
		before:  map[int]func(){1: func() { _ = os.WriteFile(p, []byte(theirs), 0o600) }},
	}
	code, out := runWizard(t, in)
	if data, _ := os.ReadFile(p); code != 0 || string(data) != theirs || !strings.Contains(out, "not saved") {
		t.Fatalf("exit %d\n%s\n%s", code, data, out)
	}
}

func TestWizardRegisterBeforeTheFileExists(t *testing.T) {
	work := sandbox(t)
	code, out := runWizard(t, answers("1", "3", "5")) // this project, register, quit
	if code != 0 || strings.Contains(out, "not found") || !strings.Contains(out, "claude mcp add") ||
		!strings.Contains(out, "add a source first") || !strings.Contains(out, filepath.Base(work)+"/"+config.LocalConfigName) {
		t.Fatalf("exit %d\n%s", code, out)
	}
}

func TestRegisterNamesTheConfigOfAnHTTPServer(t *testing.T) {
	sandbox(t)
	p := filepath.Join(t.TempDir(), "my conf.json")
	_, out, _ := run(t, "transport", "--mode", "http", "--config", p)
	if want := "mcplogview serve --config '" + p + "'"; !strings.Contains(out, want) {
		t.Errorf("%q is missing:\n%s", want, out)
	}
	if _, out, _ = run(t, "register", "--config", p); !strings.Contains(out, "serve --config '"+p+"'") {
		t.Errorf("register:\n%s", out)
	}
	run(t, "transport", "--mode", "http")
	if _, out, _ = run(t, "register"); !strings.Contains(out, "  mcplogview serve\n") {
		t.Errorf("without --config:\n%s", out)
	}
}

func TestPluginFlagsAfterTheName(t *testing.T) {
	sandbox(t)
	p := filepath.Join(t.TempDir(), "c.json")
	if err := os.WriteFile(p, []byte(`{"plugins":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"sync", "demo", "--update", "--config", p}, {"sync", "--update", "demo", "--config", p},
		{"remove", "demo", "--config", p}, {"remove", "--config", p, "demo"},
	} {
		code, _, e := run(t, append([]string{"plugin"}, args...)...)
		if code != 1 || !strings.Contains(e, "demo") || strings.Contains(e, "Usage") || strings.Contains(e, "--update") {
			t.Errorf("%v: %d %s", args, code, e)
		}
	}
}

// Somebody is in the middle of editing: the wizard waits for a valid file.
func TestWizardSurvivesABrokenChangeOfOthers(t *testing.T) {
	work := sandbox(t)
	const a, b = `{"id":"a","label":"A","path":"/etc/hosts"}`, `{"id":"b","label":"B","path":"/etc/hosts"}`
	p := writeSources(t, work, a)
	const broken = `{"sources":[`
	in := &steps{
		// remove a: the file is broken; again: it is fine by now, but new; again
		answers: []string{"4", "1", "y", "4", "1", "y", "4", "1", "y", "9"},
		before: map[int]func(){
			2: func() { _ = os.WriteFile(p, []byte(broken), 0o600) },
			5: func() {
				if data, _ := os.ReadFile(p); string(data) != broken {
					t.Errorf("overwritten: %s", data)
				}
				writeSources(t, work, a+","+b)
			},
		},
	}
	code, out := runWizard(t, in)
	if code != 0 || strings.Count(out, "not saved") != 2 || !strings.Contains(out, "parse ") || !strings.Contains(out, "✓ removed a") {
		t.Fatalf("exit %d\n%s", code, out)
	}
	if data, _ := os.ReadFile(p); strings.Contains(string(data), `"a"`) || !strings.Contains(string(data), `"b"`) {
		t.Errorf("%s", data)
	}
}
