package project

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/skromesch/mcplogview-go/internal/hub/store"
)

func TestDeleteDuringFollow(t *testing.T) {
	h := newHub(t)
	h.add(acme, "app")
	h.run()
	h.eventually("start", func() bool { return h.m.Status(acme).OK })
	cs, running := h.client(acme), h.follow(acme, "app")
	deleted := make(chan error, 1)
	go func() { deleted <- h.m.Delete(acme) }()
	h.ends(running)
	h.must(<-deleted)
	if got := call(cs, "list_logs", nil); !strings.Contains(got, "rpc error") {
		t.Error("the old server still answers:", got)
	}
	h.ticks(3)
	if _, err := os.Lstat(h.root(acme)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("folder: %v", err)
	}
	if _, ok := h.m.Server(acme); ok {
		t.Error("still served")
	}
	if u, err := h.m.Unlisted(); err != nil || len(u) != 0 {
		t.Error(u, err)
	}
}

func TestDeletedByOtherProcess(t *testing.T) {
	h := newHub(t)
	h.add(acme, "app")
	h.run()
	h.eventually("start", func() bool { return h.m.Status(acme).OK })
	running := h.follow(acme, "app")
	h.must(h.st.DeleteProject(acme))
	h.ends(running)
	h.eventually("the stop", func() bool { _, ok := h.m.Server(acme); return !ok })
	u, err := h.m.Unlisted()
	h.must(err)
	eq(t, u, []string{acme})
}

func TestDeleteFailures(t *testing.T) {
	h := newHub(t)
	h.add(acme, "app")
	h.must(h.m.Refresh(acme))

	// The row stays: not served until the register can be read again.
	h.st.noDelete.Store(true)
	if err := h.m.Delete(acme); !errors.Is(err, errDown) {
		t.Errorf("Delete: %v", err)
	}
	if _, ok := h.m.Server(acme); ok {
		t.Error("served after a failed Delete")
	}
	if _, err := os.Stat(h.root(acme)); err != nil {
		t.Error(err)
	}
	h.st.noDelete.Store(false)
	h.must(h.m.Refresh(acme))
	eq(t, h.list(acme), []string{"app"})

	if runtime.GOOS == "windows" || os.Getuid() == 0 {
		return
	}
	h.must(os.MkdirAll(filepath.Join(h.root(acme), "stuck", "x"), 0o700))
	h.must(os.Chmod(filepath.Join(h.root(acme), "stuck"), 0o500))
	defer os.Chmod(filepath.Join(h.root(acme), "stuck"), 0o700)
	err := h.m.Delete(acme)
	if err == nil {
		t.Fatal("no error for a folder that stays")
	}
	h.noPath(err.Error())
	u, err := h.m.Unlisted()
	h.must(err)
	eq(t, u, []string{acme})
}

func TestDeleteFollowsNoLinks(t *testing.T) {
	h := newHub(t)
	keep := filepath.Join(h.secret, "keep")
	h.write(keep, "x")
	h.add(acme, "app")
	h.link(h.secret, filepath.Join(h.root(acme), "out"))
	h.must(h.m.Delete(acme))

	// The project folder itself is a link: never served, only the link goes.
	h.write(filepath.Join(h.secret, "mcplogview.json"), "{}")
	h.must(h.st.CreateProject(store.Project{ID: globex, GroupID: "all", Name: "G"}))
	h.link(h.secret, h.root(globex))
	h.must(h.m.Refresh(globex))
	if _, ok := h.m.Server(globex); ok || h.m.Status(globex).Error == "" {
		t.Error("linked folder served")
	}
	if _, err := h.m.Paths(globex); err == nil {
		t.Error("Paths of a linked folder")
	}
	h.must(h.m.Delete(globex))
	if _, err := os.Lstat(h.root(globex)); !errors.Is(err, os.ErrNotExist) {
		t.Error(err)
	}

	// The projects folder leads out of the data folder.
	h.must(h.st.CreateProject(store.Project{ID: acme, GroupID: "all", Name: "A"}))
	outside := filepath.Join(filepath.Dir(h.data), "outside")
	h.write(filepath.Join(outside, acme, "keep"), "x")
	h.must(os.RemoveAll(filepath.Join(h.data, "projects")))
	h.link(outside, filepath.Join(h.data, "projects"))
	if err := h.m.Delete(acme); err == nil {
		t.Error("no error")
	}
	for _, f := range []string{keep, filepath.Join(outside, acme, "keep")} {
		if _, err := os.Stat(f); err != nil {
			t.Error(err)
		}
	}
}

func TestUnlistedAndPickedUp(t *testing.T) {
	h := newHub(t)
	h.run()
	h.config(acme, "{}")
	h.write(filepath.Join(h.data, "projects", "file"), "x")
	h.must(os.MkdirAll(h.root("Bad Name"), 0o700))
	h.link(h.root(acme), h.root("linked"))
	h.ticks(2)
	u, err := h.m.Unlisted()
	h.must(err)
	eq(t, u, []string{acme})
	if _, ok := h.m.Server(acme); ok {
		t.Error("served without a row")
	}
	h.must(h.st.CreateProject(store.Project{ID: acme, GroupID: "all", Name: "A"}))
	h.eventually("the poll to pick it up", func() bool { _, ok := h.m.Server(acme); return ok })
	if u, err = h.m.Unlisted(); err != nil || len(u) != 0 {
		t.Error(u, err)
	}
	h.st.down.Store(true)
	if _, err := h.m.Unlisted(); err == nil {
		t.Error("no error")
	} else {
		h.noPath(err.Error())
	}
}

func TestCreate(t *testing.T) {
	h := newHub(t)
	h.must(h.m.Create(store.Project{ID: acme, GroupID: "all", Name: "A"}))
	eq(t, h.list(acme), []string{})
	p, err := h.m.Paths(acme)
	h.must(err)
	eq(t, p.Root, h.root(acme))
	for _, d := range []string{p.Root, p.Skills(), p.Plugins(), filepath.Join(p.Root, "ssh"), p.Keys()} {
		perm(t, d, 0o700)
	}
	if err := h.m.Create(store.Project{ID: acme, GroupID: "all", Name: "A"}); !errors.Is(err, store.ErrExists) {
		t.Error(err)
	}
	for _, p := range []store.Project{{ID: globex, GroupID: "none", Name: "G"}, {ID: "../x", GroupID: "all", Name: "X"}, {ID: globex, GroupID: "all"}} {
		if err := h.m.Create(p); err == nil {
			t.Errorf("%+v created", p)
		}
	}
	got, err := os.ReadDir(filepath.Join(h.data, "projects"))
	h.must(err)
	if len(got) != 1 {
		t.Errorf("left behind: %v", got)
	}
}

func TestCreateAdoptsFolder(t *testing.T) {
	h := newHub(t)
	cfg := h.sources(acme)
	h.config(acme, cfg)
	key, nested := filepath.Join(h.root(acme), "ssh", "keys", "id"), filepath.Join(h.root(acme), "ssh", "keys", "old", "id")
	h.write(key, "key")
	h.write(nested, "key")
	token := filepath.Join(h.root(acme), "secrets", "token")
	h.write(token, "token")
	for _, f := range []string{key, nested, token} {
		h.must(os.Chmod(f, 0o644))
	}
	for _, d := range []string{h.root(acme), filepath.Dir(key), filepath.Dir(nested), filepath.Dir(token)} {
		h.must(os.Chmod(d, 0o755))
	}
	// A failing Create keeps what was there and adds nothing.
	if err := h.m.Create(store.Project{ID: acme, GroupID: "none", Name: "A"}); !errors.Is(err, store.ErrNotFound) {
		t.Error(err)
	}
	if _, err := os.Stat(filepath.Join(h.root(acme), "plugins")); err == nil {
		t.Error("new subfolder left behind")
	}
	h.must(h.m.Create(store.Project{ID: acme, GroupID: "all", Name: "A"}))
	perm(t, key, 0o600)
	perm(t, nested, 0o600)
	perm(t, token, 0o600)
	for _, d := range []string{h.root(acme), filepath.Dir(key), filepath.Dir(nested), filepath.Dir(token)} {
		perm(t, d, 0o700)
	}
	eq(t, readFile(t, filepath.Join(h.root(acme), "mcplogview.json")), cfg)

	h.write(filepath.Join(h.secret, "keys", "id"), "key")
	h.must(os.Chmod(filepath.Join(h.secret, "keys", "id"), 0o644))
	h.link(h.secret, h.root(globex))
	if err := h.m.Create(store.Project{ID: globex, GroupID: "all", Name: "G"}); err == nil {
		t.Error("linked folder adopted")
	}
	h.must(os.Remove(h.root(globex)))
	h.must(os.Mkdir(h.root(globex), 0o700))
	h.link(h.secret, filepath.Join(h.root(globex), "ssh"))
	if err := h.m.Create(store.Project{ID: globex, GroupID: "all", Name: "G"}); err == nil {
		t.Error("linked ssh folder adopted")
	}
	perm(t, filepath.Join(h.secret, "keys", "id"), 0o644)
	if _, err := h.st.Project(globex); !errors.Is(err, store.ErrNotFound) {
		t.Error(err)
	}
}

// An edit that waited for the deletion must not bring the folder back.
func TestEditAfterDelete(t *testing.T) {
	h := newHub(t)
	h.must(h.m.Create(store.Project{ID: acme, GroupID: "all", Name: "A"}))
	p, err := h.m.Paths(acme)
	h.must(err)
	_, unlock, err := p.lock()
	h.must(err)
	edited := make(chan error, 1)
	go func() { edited <- Edit(p, "", addSource("app")) }()
	h.eventually("Edit to wait", func() bool { return waitsForLock("Edit") })
	h.must(os.RemoveAll(p.Root))
	unlock()
	if err := <-edited; err == nil {
		t.Error("no error")
	}
	if _, err := os.Lstat(p.Root); !errors.Is(err, os.ErrNotExist) {
		t.Error("the folder is back")
	}
}

func TestCreateNewLeavesFoldersAlone(t *testing.T) {
	h := newHub(t)
	h.must(h.m.CreateNew(store.Project{ID: acme, GroupID: "all", Name: "Acme"}))
	if !h.m.Status(acme).OK {
		t.Errorf("status %+v", h.m.Status(acme))
	}
	if err := h.m.CreateNew(store.Project{ID: acme, GroupID: "all", Name: "Acme"}); !errors.Is(err, store.ErrExists) {
		t.Errorf("twice: %v", err)
	}
	key := filepath.Join(h.root(globex), "ssh", "keys", "id")
	h.write(key, "key")
	p := store.Project{ID: globex, GroupID: "all", Name: "Globex"}
	if err := h.m.CreateNew(p); !errors.Is(err, ErrFolderExists) {
		t.Errorf("with a folder: %v", err)
	}
	if _, err := h.st.Project(globex); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("the project was made: %v", err)
	}
	if _, err := os.Stat(key); err != nil {
		t.Error(err)
	}
	h.must(h.m.Create(p))
}
