//go:build unix

package project

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/skromesch/mcplogview-go/internal/hub/store"
	"github.com/skromesch/mcplogview-go/internal/logs"
)

const readerPlugin = `return { api_version = 1, setup = function()
  mcp.tool.register{ name = "peek", handler = function(a)
    if a.list then
      local n = {}
      for _, e in ipairs(mcp.fs.list(a.p)) do n[#n+1] = e.name end
      return { v = table.concat(n, ",") }
    end
    return { v = mcp.fs.read(a.p).data }
  end }
end }`

// swap puts a link to target in the place of dir.
func (e *env) swap(dir, target string) {
	e.t.Helper()
	if err := os.Rename(dir, dir+".old"); err != nil {
		e.t.Fatal(err)
	}
	e.link(target, dir)
}

// A granted folder that becomes a link into the data folder must not count
// from that moment on, not only from the next poll.
func TestGrantedRootSwappedForTheDataFolder(t *testing.T) {
	for _, to := range []string{"another project", "the data folder", "its parent"} {
		t.Run(to, func(t *testing.T) {
			h := newHub(t)
			h.add(acme, "app")
			h.add(globex, "app")
			dir := h.logs(acme)
			h.plugin(acme, "peek", readerPlugin)
			cfg := strings.TrimSuffix(h.sources(acme, "app"), "}") + `, "plugins": [{"name": "peek", "allow": ["fs"], "fs": {"roots": ["` + dir + `"]}}]}`
			h.config(acme, cfg)
			h.must(h.m.Refresh(acme)) // no poll runs in this test
			peek := func(path string, list bool) string {
				return call(h.client(acme), "peek", obj{"p": path, "list": list})
			}
			if got := h.read(acme, "app") + peek(dir+"/app.log", false) + peek(dir, true); strings.Count(got, "line of") != 2 || !strings.Contains(got, `"v":"app.log"`) {
				t.Fatalf("before: %s", got)
			}
			checked, err := CheckDir(Paths{Root: h.root(acme)}, mustGrants(h, acme), dir)
			h.must(err)

			target := map[string]string{"another project": h.root(globex), "the data folder": h.data, "its parent": filepath.Dir(h.data)}[to]
			h.write(filepath.Join(target, "app.log"), "stolen\n")
			h.swap(dir, target)
			for what, got := range map[string]string{"source": h.read(acme, "app"), "plugin read": peek(dir+"/app.log", false),
				"plugin list": peek(dir, true), "plugin read of the real path": peek(filepath.Join(h.real(target), "app.log"), false)} {
				if strings.Contains(got, "stolen") || strings.Contains(got, `"v":`) || !strings.Contains(got, "rror") {
					t.Errorf("%s: %s", what, got)
				}
			}
			// No difference between a file that exists there and one that does not.
			a, b := peek(dir+"/app.log", false), peek(dir+"/nope.log", false)
			if !strings.Contains(a, "outside the allowed roots") || strings.ReplaceAll(b, "nope", "app") != a {
				t.Errorf("tells what exists: %s / %s", a, b)
			}
			if l, err := logs.ListDirContext(context.Background(), checked, dir); err == nil {
				t.Errorf("listed: %v", l)
			}
		})
	}
}

// A plugin's root lies in a granted folder, whose writers must not be able to
// point it somewhere else.
func TestPluginRootSwappedForALink(t *testing.T) {
	h := newHub(t)
	h.add(acme)
	sub := filepath.Join(h.logs(acme), "sub")
	h.write(filepath.Join(sub, "a.log"), "mine\n")
	h.write(filepath.Join(h.secret, "a.log"), "stolen\n")
	h.plugin(acme, "peek", readerPlugin)
	h.config(acme, `{"plugins": [{"name": "peek", "allow": ["fs"], "fs": {"roots": ["`+sub+`"]}}]}`)
	h.must(h.m.Refresh(acme))
	peek := func() string { return call(h.client(acme), "peek", obj{"p": sub + "/a.log"}) }
	if got := peek(); !strings.Contains(got, "mine") {
		t.Fatal(got)
	}
	h.swap(sub, h.secret)
	if got := peek(); !strings.Contains(got, "outside the allowed roots") {
		t.Error(got)
	}
	// Elsewhere in the granted folder is fine, as it would be at the next poll.
	h.must(os.Remove(sub))
	h.link("sub.old", sub)
	if got := peek(); !strings.Contains(got, "mine") {
		t.Error(got)
	}
}

func TestLocalSourceThatBecomesAFifo(t *testing.T) {
	h := newHub(t)
	h.add(acme, "app")
	h.must(h.m.Refresh(acme))
	path := filepath.Join(h.logs(acme), "app.log")
	h.must(os.Remove(path))
	h.must(syscall.Mkfifo(path, 0o600))
	if got := h.ends(func() chan string {
		c := make(chan string, 1)
		cs := h.client(acme)
		go func() { c <- call(cs, "read_log_chunk", obj{"sourceId": "app"}) }()
		return c
	}()); !strings.Contains(got, "rror") {
		t.Error(got)
	}
}

func mustGrants(h *hub, id string) store.Grants {
	h.t.Helper()
	g, err := h.st.Grants(id)
	h.must(err)
	return g
}
