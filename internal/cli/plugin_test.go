package cli

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func gitT(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func TestPluginSyncListRemove(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	work := sandbox(t)
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_AUTHOR_NAME", "t")
	t.Setenv("GIT_AUTHOR_EMAIL", "t@example.com")
	t.Setenv("GIT_COMMITTER_NAME", "t")
	t.Setenv("GIT_COMMITTER_EMAIL", "t@example.com")

	src := filepath.Join(t.TempDir(), "src")
	bare := filepath.Join(t.TempDir(), "demo.git")
	gitT(t, work, "init", "-q", "-b", "main", src)
	_ = os.WriteFile(filepath.Join(src, "init.lua"), []byte("return { api_version = 1 }\n"), 0o644)
	gitT(t, src, "add", ".")
	gitT(t, src, "commit", "-q", "-m", "c")
	gitT(t, work, "clone", "-q", "--bare", "--", src, bare)
	head := gitT(t, src, "rev-parse", "HEAD")

	cfg := `{"plugins": [{"name": "demo", "git": "` + bare + `"}, {"name": "local"}]}`
	if err := os.WriteFile(filepath.Join(work, "mcplogview.json"), []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}

	code, out, errOut := run(t, "plugin", "list")
	if code != 0 || !strings.Contains(out, "missing") {
		t.Fatalf("%d %q %q", code, out, errOut)
	}
	code, out, errOut = run(t, "plugin", "sync")
	if code != 0 || !strings.Contains(out, "demo  cloned  "+head[:7]) {
		t.Fatalf("%d %q %q", code, out, errOut)
	}
	if _, err := os.Stat(filepath.Join(work, "plugins.lock.json")); err != nil {
		t.Fatal(err)
	}
	code, out, errOut = run(t, "plugin", "list")
	if code != 0 || !strings.Contains(out, "demo") || !strings.Contains(out, " ok ") || !strings.Contains(out, "load OK") {
		t.Fatalf("%d %q %q", code, out, errOut)
	}
	// the non-git plugin is missing on disk: its load error shows
	if !strings.Contains(out, "local") || !strings.Contains(out, "load error") {
		t.Fatalf("%q", out)
	}
	code, out, errOut = run(t, "plugin", "remove", "demo")
	if code != 0 || !strings.Contains(out, "removed") {
		t.Fatalf("%d %q %q", code, out, errOut)
	}
	if _, err := os.Stat(filepath.Join(work, "plugins", "demo")); !os.IsNotExist(err) {
		t.Fatal("not removed")
	}
}

func TestPluginUsageErrors(t *testing.T) {
	sandbox(t)
	if code, _, errOut := run(t, "plugin"); code != 2 || !strings.Contains(errOut, "sync") {
		t.Fatalf("%d %q", code, errOut)
	}
	if code, _, _ := run(t, "plugin", "frob"); code != 2 {
		t.Fatal(code)
	}
	if code, _, _ := run(t, "plugin", "remove"); code != 2 {
		t.Fatal(code)
	}
	if code, _, errOut := run(t, "plugin", "sync", "ghost"); code != 1 || !strings.Contains(errOut, "not in the config") {
		t.Fatalf("%d %q", code, errOut)
	}
}

func TestPluginTest(t *testing.T) {
	sandbox(t)
	dir := filepath.Join(t.TempDir(), "demo")
	_ = os.MkdirAll(filepath.Join(dir, "tests"), 0o755)
	_ = os.WriteFile(filepath.Join(dir, "init.lua"), []byte(`mcp.tool.register{name="demo_hi", description="hi", handler=function() return "hi" end}
return { api_version = 1 }`), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "tests", "demo_test.lua"), []byte(`
test.case("good", function() local h = test.load{}; test.ok(h:status()); test.eq(h:tool("demo_hi"), "hi") end)
test.case("bad", function() test.eq(1, 2) end)
`), 0o644)

	code, out, errOut := run(t, "plugin", "test", dir)
	if code != 1 || !strings.Contains(out, "ok   demo_test.lua: good") || !strings.Contains(out, "FAIL demo_test.lua: bad") || !strings.Contains(out, "1 passed, 1 failed") {
		t.Fatalf("code=%d out=%q err=%q", code, out, errOut)
	}
	code, out, errOut = run(t, "plugin", "test", "-run", "^good$", dir)
	if code != 0 || strings.Contains(out, "bad") {
		t.Fatalf("code=%d out=%q err=%q", code, out, errOut)
	}
	code, out, _ = run(t, "plugin", "test", dir, "-run", "bad")
	if code != 1 || strings.Contains(out, "good") {
		t.Fatalf("flag after dir: code=%d out=%q", code, out)
	}
	if code, _, _ := run(t, "plugin", "test"); code != 2 {
		t.Fatalf("missing dir: code=%d", code)
	}
	if code, _, _ := run(t, "plugin", "test", "-run", "(", dir); code != 2 {
		t.Fatalf("bad pattern: code=%d", code)
	}
	if code, _, errOut := run(t, "plugin", "test", t.TempDir()); code != 1 || !strings.Contains(errOut, "no tests") {
		t.Fatalf("no tests: code=%d err=%q", code, errOut)
	}
}

func TestEnableDisablePlugins(t *testing.T) {
	work := sandbox(t)
	p := filepath.Join(work, "mcplogview.json")
	_ = os.WriteFile(p, []byte(`{"sources":[{"id":"s","label":"S","path":"/etc/hosts"},{"id":"both","label":"B","path":"/etc/hosts"}],
		"plugins":[{"name":"demo","ref":"main"},{"name":"both"}]}`), 0o644)

	if code, out, errOut := run(t, "disable", "demo", "s"); code != 0 {
		t.Fatalf("%d %q %q", code, out, errOut)
	}
	data, _ := os.ReadFile(p)
	if !strings.Contains(string(data), `"enabled": false`) || !strings.Contains(string(data), `"disabled": true`) {
		t.Fatalf("%s", data)
	}
	if code, _, errOut := run(t, "enable", "demo"); code != 0 {
		t.Fatalf("%d %q", code, errOut)
	}
	data, _ = os.ReadFile(p)
	if !strings.Contains(string(data), `"enabled": true`) {
		t.Fatalf("%s", data)
	}
	if code, _, errOut := run(t, "disable", "both"); code != 1 || !strings.Contains(errOut, "both a source and a plugin") {
		t.Fatalf("%d %q", code, errOut)
	}
	if code, _, errOut := run(t, "disable", "ghost"); code != 1 || !strings.Contains(errOut, "no source or plugin") {
		t.Fatalf("%d %q", code, errOut)
	}
}

func TestPluginFromAFolder(t *testing.T) {
	work := sandbox(t)
	src := filepath.Join(work, "src")
	_ = os.MkdirAll(src, 0o755)
	_ = os.WriteFile(filepath.Join(src, "init.lua"), []byte("return { api_version = 1 }"), 0o644)
	_ = os.WriteFile(filepath.Join(work, "mcplogview.json"), []byte(`{"plugins": [{"name": "demo", "path": "src"}]}`), 0o644)
	t.Setenv("PATH", "") // git is not needed
	if code, out, errOut := run(t, "plugin", "sync"); code != 0 || !strings.Contains(out, "demo  installed") {
		t.Fatalf("%d %q %q", code, out, errOut)
	}
	if code, out, errOut := run(t, "plugin", "list"); code != 0 || !strings.Contains(out, "src") || !strings.Contains(out, " ok ") || !strings.Contains(out, "load OK") {
		t.Fatalf("%d %q %q", code, out, errOut)
	}
	if code, out, errOut := run(t, "plugin", "remove", "demo"); code != 0 || !strings.Contains(out, "removed") {
		t.Fatalf("%d %q %q", code, out, errOut)
	}
}

// What plugin.json says is told as a warning and changes nothing else.
func TestPluginManifestWarnings(t *testing.T) {
	work := sandbox(t)
	write := func(name, text string) {
		t.Helper()
		p := filepath.Join(work, filepath.FromSlash(name))
		_ = os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	const lua = "return { api_version = 1 }"
	needs := `{"options":{"region":{"type":"string","required":true},"mode":{"type":"string","required":true},"other":{"type":"string"}}}`
	write("src/init.lua", lua)
	write("src/plugin.json", needs)
	write("plugins/bad/init.lua", lua)
	write("plugins/bad/plugin.json", "{\n\u202e")
	write("plugins/set/init.lua", lua)
	write("plugins/set/plugin.json", needs)
	write("plugins/plain/init.lua", lua)
	write("mcplogview.json", `{"logging":{"enabled":true,"path":"self.log"},"plugins": [{"name":"demo","path":"src","opts":{"mode":"x"}},{"name":"bad"},{"name":"set","opts":{"mode":"x","region":"y"}},{"name":"plain"},
		{"name":"off","enabled":false}]}`)
	write("plugins/off/init.lua", lua)
	write("plugins/off/plugin.json", needs)

	missing := `warning: plugin demo: "opts" has no value for: region (required by its plugin.json)`
	malformed := `warning: plugin bad: its plugin.json is ignored: it is not valid JSON (line 2)`
	code, out, errOut := run(t, "plugin", "sync")
	if code != 0 || !strings.Contains(out, "demo  installed") || strings.Contains(out, "plugin.json") || !strings.Contains(errOut, missing) {
		t.Fatalf("%d %q %q", code, out, errOut)
	}
	if code, _, errOut = run(t, "plugin", "sync", "demo"); code != 0 || strings.Count(errOut, "\n") != 1 || !strings.Contains(errOut, missing) {
		t.Fatalf("%d %q", code, errOut)
	}
	code, out, errOut = run(t, "plugin", "list")
	if code != 0 || strings.Count(out, "load OK") != 4 || strings.Contains(out, "warning") {
		t.Fatalf("%d %q", code, out)
	}
	if !strings.Contains(errOut, missing) || !strings.Contains(errOut, malformed) || !strings.Contains(errOut, "plugin off: \"opts\" has no value for: region, mode") || strings.Count(errOut, "\n") != 3 {
		t.Fatalf("%q", errOut)
	}
}
