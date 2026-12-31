//go:build !windows

package hubcli

import (
	"archive/zip"
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/skromesch/mcplogview-go/internal/config"
	"github.com/skromesch/mcplogview-go/internal/hub/lang"
	"github.com/skromesch/mcplogview-go/internal/hub/project"
	"github.com/skromesch/mcplogview-go/internal/hub/store"
)

// What one hub gives out another one takes, with the keys supplied separately,
// and mcplogview loads it.
func TestDownloadedProjectImports(t *testing.T) {
	for _, plugins := range []bool{false, true} {
		p := newPlace(t, `{"sources": [
			{"type": "ssh", "id": "web", "label": "Web", "host": "10.0.0.5", "user": "logs", "identityFile": "ssh/keys/deploy", "path": "/var/log/app.log"},
			{"type": "docker", "id": "api", "label": "Api", "host": "10.0.0.6", "port": 2222, "user": "logs", "identityFile": "ssh/keys/deploy", "container": "api"},
			{"type": "local", "id": "own", "label": "Own", "path": "/logs/app.log"}],
			"plugins": [{"name": "kit", "allow": ["ssh"], "opts": {"a": 1}, "ssh": {"allowedCIDRs": ["10.0.0.0/24"], "user": "logs", "identityFile": "ssh/keys/deploy"}},
			{"name": "files", "allow": ["fs"], "fs": {"roots": ["/logs"]}}]}`)
		// The folder of a project in the first hub.
		from := project.Paths{Root: filepath.Join(p.base, "first", "projects", "shop")}
		must(t, os.MkdirAll(filepath.Dir(from.Root), 0o700))
		must(t, os.Rename(p.dir, from.Root))
		write(t, from.KnownHosts(), read(t, p.file("known")))
		write(t, filepath.Join(from.Keys(), "deploy"), p.key)
		write(t, filepath.Join(from.Skills(), "web.md"), "# Web\n")
		write(t, filepath.Join(from.Plugins(), "kit", "init.lua"), "return {}\n")
		write(t, filepath.Join(from.Plugins(), "files.lua"), "return {}\n")

		ex, err := project.ReadExport(from, plugins, 200, lang.English)
		must(t, err)
		data, err := ex.Zip(time.Now())
		must(t, err)
		z, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
		must(t, err)
		must(t, os.CopyFS(filepath.Join(p.base, "unpacked"), z))
		dir := filepath.Join(p.base, "unpacked", "shop")

		c, err := config.Load(filepath.Join(dir, "mcplogview.json"))
		must(t, err)
		if len(c.Sources) != 3 || c.Sources[1].ID != "web" || c.Sources[2].ID != "api" || !filepath.IsAbs(c.Sources[1].IdentityFile) || strings.Contains(c.Sources[1].IdentityFile, "~") {
			t.Errorf("mcplogview loads %+v", c.Sources)
		}

		code, out, errOut := p.imp("--key", p.file("deploy"), "--known-hosts", filepath.Join(dir, "known_hosts"), dir)
		if code != 0 {
			t.Fatalf("exit code %d: %s", code, errOut)
		}
		want := "2 sources, 0 plugins, 1 keys"
		if plugins {
			want = "2 sources, 2 plugins, 1 keys"
		}
		has(t, "the output", out, want, "not known yet", ": api\n")
		cfg, issues, err := project.Load(project.Paths{Root: p.root()}, store.Grants{})
		if err != nil || len(issues) > 0 || len(cfg.Sources) != 2 {
			t.Errorf("%v %v %v", cfg.Sources, issues, err)
		}
		if got := read(t, filepath.Join(p.root(), "log-skills", "web.md")); got != "# Web\n" {
			t.Errorf("the skill: %q", got)
		}
		if got := read(t, filepath.Join(p.root(), "ssh", "known_hosts")); got != read(t, p.file("known")) {
			t.Errorf("known_hosts: %q", got)
		}
	}
}
