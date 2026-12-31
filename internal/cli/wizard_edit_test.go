package cli

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/skromesch/mcplogview-go/internal/config"
	"github.com/skromesch/mcplogview-go/internal/configure"
)

func writeSources(t *testing.T, dir, sources string) string {
	t.Helper()
	p := filepath.Join(dir, config.LocalConfigName)
	if err := os.WriteFile(p, []byte(`{"sources":[`+sources+`]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func sourceByID(t *testing.T, path, id string) config.Source {
	t.Helper()
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range cfg.Sources {
		if s.ID == id {
			return s
		}
	}
	t.Fatalf("no source %q in %+v", id, cfg.Sources)
	return config.Source{}
}

// The fields of a local source: 1 file, 2 id, 3 label, 4 description, 5 hint,
// 6 switched; then 7 save, 8 back (7 back without changes).
func TestWizardEditsASource(t *testing.T) {
	work := sandbox(t)
	root := browseFixture(t)
	p := writeSources(t, work, `{"id":"a","label":"A","path":"/etc/hosts","description":"old","hint":"h","owner":"kept"},
		{"id":"b","label":"B","path":"/etc/hosts"}`)

	code, out := runWizard(t, answers(
		"2", "1", // edit, source a
		"1", "2", filepath.Join(root, "a.log"), // file: type the path
		"2", "b", "c", // id: b is taken, c is free
		"4", "new text", // description
		"5", "-", // hint: clear
		"6", // switch off
		"7", // save
		"9", // quit
	))
	if code != 0 || !strings.Contains(out, `id "b" is already used`) || !strings.Contains(out, "✓ reachable and readable") {
		t.Fatalf("exit %d\n%s", code, out)
	}
	if !strings.Contains(out, "skill file (a.md)") {
		t.Fatalf("the new id must mention the skill file:\n%s", out)
	}
	got := sourceByID(t, p, "c")
	want := config.Source{Type: "local", ID: "c", Label: "A", Description: "new text", Path: filepath.Join(root, "a.log"), Disabled: true}
	if got != want {
		t.Fatalf("got  %+v\nwant %+v", got, want)
	}
	if data, _ := os.ReadFile(p); !strings.Contains(string(data), `"owner": "kept"`) || strings.Index(string(data), `"c"`) > strings.Index(string(data), `"b"`) {
		t.Fatalf("unknown keys and the order must stay:\n%s", data)
	}
}

func TestWizardEditLeavesTheFileAloneUnlessSaved(t *testing.T) {
	work := sandbox(t)
	p := writeSources(t, work, `{"id":"a","label":"A","path":"/etc/hosts"}`)
	orig, _ := os.ReadFile(p)

	for name, in := range map[string][]string{
		"only looked":   {"2", "1", "7", "9"},
		"dropped":       {"2", "1", "3", "B", "8", "9"},
		"check refused": {"2", "1", "1", "2", "/definitely/not/here", "7", "n", "8", "9"},
	} {
		code, out := runWizard(t, answers(in...))
		if code != 0 {
			t.Fatalf("%s: exit %d\n%s", name, code, out)
		}
		if data, _ := os.ReadFile(p); string(data) != string(orig) {
			t.Fatalf("%s: the file changed:\n%s\n%s", name, data, out)
		}
	}
}

func TestWizardEditChecksOnlyWhatIsRead(t *testing.T) {
	work := sandbox(t)
	p := writeSources(t, work, `{"id":"a","label":"A","path":"/definitely/not/here"}`)
	code, out := runWizard(t, answers("2", "1", "3", "New", "7", "9"))
	if code != 0 || strings.Contains(out, "Checking") {
		t.Fatalf("a new label needs no connection, exit %d\n%s", code, out)
	}
	if got := sourceByID(t, p, "a").Label; got != "New" {
		t.Fatalf("label %q", got)
	}
}

// Relative paths belong to the folder of the config file, not to the current one.
func TestWizardChecksRelativePathsFromTheConfigFile(t *testing.T) {
	sandbox(t)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "x.log"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	p := writeSources(t, dir, `{"id":"a","label":"A","path":"gone.log"}`)
	code, out := runWizard(t, answers("2", "1", "1", "2", "x.log", "7", "9"), "--config", p)
	if code != 0 || !strings.Contains(out, "✓ reachable and readable") {
		t.Fatalf("exit %d\n%s", code, out)
	}
	if data, _ := os.ReadFile(p); !strings.Contains(string(data), `"path": "x.log"`) {
		t.Fatalf("the path must stay as typed:\n%s", data)
	}
}

func TestEditChoicesFitTheType(t *testing.T) {
	keys := func(s config.Source) string {
		var out []string
		for _, c := range editChoices(s, true) {
			out = append(out, c.value)
		}
		return strings.Join(out, " ")
	}
	const tail = " id label description hint disabled save back"
	for want, s := range map[string]config.Source{
		"path" + tail:                                {Type: "local", Path: "/x"},
		"container" + tail:                           {Type: "docker", Container: "c"},
		"path host user port key strict" + tail:      {Type: "ssh", Host: "h"},
		"container host user port key strict" + tail: {Type: "docker", Host: "h"},
	} {
		if got := keys(s); got != want {
			t.Errorf("%s: got %q, want %q", s.Type, got, want)
		}
	}
}

func TestMenuListsFewSourcesAndCountsMany(t *testing.T) {
	work := sandbox(t)
	var src []string
	for i := 0; i < maxMenuSources; i++ {
		src = append(src, fmt.Sprintf(`{"id":"s%02d","label":"S","path":"/x"}`, i))
	}
	writeSources(t, work, strings.Join(src, ","))
	if _, out := runWizard(t, answers("9")); !strings.Contains(out, "[x] s11") {
		t.Fatalf("%d sources should be listed:\n%s", maxMenuSources, out)
	}
	src = append(src, `{"type":"docker","id":"off","label":"S","container":"c","disabled":true}`)
	writeSources(t, work, strings.Join(src, ","))
	_, out := runWizard(t, answers("9"))
	if strings.Contains(out, "s11") || !strings.Contains(out, "13 sources (12 local, 1 docker), 12 on, 1 off") {
		t.Fatalf("many sources should only be counted:\n%s", out)
	}
}

// A server mode that could not be saved must not come along with a later save.
func TestWizardForgetsAServerModeItCouldNotSave(t *testing.T) {
	dir := t.TempDir()
	p := writeSources(t, dir, `{"id":"a","label":"A","path":"/etc/hosts"}`)
	f, err := configure.Open(p)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	if tmp, err := os.CreateTemp(dir, "x"); err == nil {
		tmp.Close()
		os.Remove(tmp.Name())
		t.Skip("this user can write to a read-only folder")
	}
	var out bytes.Buffer
	in := newEOFReader(answers("2", "2", "", "", "1")) // HTTP, all interfaces, port, path, new token
	w := &wizard{ui: &ui{in: in, out: &out, plain: true}, file: f, stderr: &out}
	if err := w.serverMode(); err != nil || !strings.Contains(out.String(), "✗") {
		t.Fatalf("%v\n%s", err, out.String())
	}
	if tr, err := w.file.Transport(); err != nil || tr.Mode != config.TransportStdio || tr.AuthToken != "" {
		t.Fatalf("the refused transport stayed: %+v %v", tr, err)
	}
}
