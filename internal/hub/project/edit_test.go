package project

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/skromesch/mcplogview-go/internal/config"
	"github.com/skromesch/mcplogview-go/internal/configure"
)

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func digest(t *testing.T, p Paths) string {
	t.Helper()
	f, err := configure.Open(p.Config())
	if err != nil {
		t.Fatal(err)
	}
	return f.Digest()
}

func addSource(id string) func(*configure.File) error {
	return func(f *configure.File) error {
		return f.Add(config.Source{ID: id, Label: id, Path: "/x.log"})
	}
}

func TestEdit(t *testing.T) {
	e := newEnv(t)
	if err := Edit(e.p, "", addSource("one")); err != nil {
		t.Fatal(err)
	}
	perm(t, e.p.Config(), 0o600)
	old := digest(t, e.p)
	if err := Edit(e.p, old, addSource("two")); err != nil {
		t.Fatal(err)
	}
	perm(t, e.p.Config(), 0o600)
	before := readFile(t, e.p.Config())
	if !strings.Contains(before, `"one"`) || !strings.Contains(before, `"two"`) {
		t.Fatalf("edits missing:\n%s", before)
	}

	for name, d := range map[string]string{"old": old, "missing file": "", "junk": "x"} {
		err := Edit(e.p, d, func(*configure.File) error { t.Error("fn called"); return nil })
		if !errors.Is(err, ErrConflict) {
			t.Errorf("%s digest: %v", name, err)
		}
	}
	boom := errors.New("boom")
	err := Edit(e.p, digest(t, e.p), func(f *configure.File) error {
		_ = addSource("three")(f)
		return boom
	})
	if !errors.Is(err, boom) {
		t.Errorf("fn error: %v", err)
	}
	// A hand edit made while fn runs.
	err = Edit(e.p, digest(t, e.p), func(f *configure.File) error {
		e.write(e.p.Config(), before+" ")
		return addSource("three")(f)
	})
	if !errors.Is(err, ErrConflict) {
		t.Errorf("hand edit: %v", err)
	}
	if got := readFile(t, e.p.Config()); got != before+" " {
		t.Errorf("the file changed:\n%s", got)
	}
	if ents, _ := os.ReadDir(e.p.Root); len(ents) != 2 {
		t.Errorf("left behind: %v", ents)
	}
}

func TestEditStaysInProject(t *testing.T) {
	e := newEnv(t)
	e.write(e.other.Config(), `{"sources":[]}`)
	err := Edit(e.p, "", func(f *configure.File) error {
		f.Path = e.other.Config()
		return addSource("one")(f)
	})
	if err != nil {
		t.Fatal(err)
	}
	if readFile(t, e.other.Config()) != `{"sources":[]}` {
		t.Error("the other project was written")
	}
	if err := os.Remove(e.p.Config()); err != nil {
		t.Fatal(err)
	}
	e.link(e.other.Config(), e.p.Config())
	if err := Edit(e.p, digest(t, e.other), addSource("two")); err == nil {
		t.Error("a linked config was edited")
	} else {
		e.noPath(err.Error())
	}
}

// An empty file is most likely a damaged one: a save would make the loss of
// its sources final.
func TestEditRefusesAnEmptyFile(t *testing.T) {
	e := newEnv(t)
	for _, text := range []string{"", " \n"} {
		e.write(e.p.Config(), text)
		err := Edit(e.p, digest(t, e.p), func(*configure.File) error { t.Error("fn called"); return nil })
		if err == nil || !strings.Contains(err.Error(), "üres") {
			t.Errorf("%q: %v", text, err)
		} else {
			e.noPath(err.Error())
		}
		if got := readFile(t, e.p.Config()); got != text {
			t.Errorf("%q became %q", text, got)
		}
	}
	// Without a file a new one is made.
	if err := os.Remove(e.p.Config()); err != nil {
		t.Fatal(err)
	}
	if err := Edit(e.p, "", addSource("one")); err != nil {
		t.Error(err)
	}
}

func TestEditBrokenFile(t *testing.T) {
	e := newEnv(t)
	e.write(e.p.Config(), "{")
	err := Edit(e.p, "x", addSource("one"))
	if err == nil {
		t.Fatal("no error")
	}
	e.noPath(err.Error())
	if err := Edit(Paths{Root: filepath.Join(e.p.Root, "nope")}, "", addSource("one")); err == nil {
		t.Error("a missing project was created")
	}
}

func TestEditTightensMode(t *testing.T) {
	e := newEnv(t)
	e.write(e.p.Config(), `{"sources":[]}`)
	if err := os.Chmod(e.p.Config(), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := Edit(e.p, digest(t, e.p), addSource("one")); err != nil {
		t.Fatal(err)
	}
	perm(t, e.p.Config(), 0o600)
}

func TestEditNeedsObject(t *testing.T) {
	e := newEnv(t)
	for _, raw := range []string{"null", " null\n", "[]", "1"} {
		e.write(e.p.Config(), raw)
		sum := sha256.Sum256([]byte(raw))
		err := Edit(e.p, hex.EncodeToString(sum[:]), func(*configure.File) error { return nil })
		if err == nil || errors.Is(err, ErrConflict) {
			t.Errorf("%q: %v", raw, err)
			continue
		}
		e.noPath(err.Error())
		if readFile(t, e.p.Config()) != raw {
			t.Errorf("%q: the file changed", raw)
		}
	}
}

// waitsForLock reports whether a goroutine inside fn waits for a mutex.
func waitsForLock(fn string) bool {
	buf := make([]byte, 1<<20)
	for g := range strings.SplitSeq(string(buf[:runtime.Stack(buf, true)]), "\n\n") {
		if strings.Contains(g, "project."+fn+"(") && strings.Contains(g, "sync.(*Mutex).Lock") {
			return true
		}
	}
	return false
}

func TestDeleteKeyWaitsForEdit(t *testing.T) {
	e := newEnv(t)
	deleted := make(chan error, 1)
	err := Edit(e.p, "", func(f *configure.File) error {
		go func() { deleted <- DeleteKey(e.p, "id") }()
		// Go on once the delete waits for this edit or, wrongly, has ended.
		for len(deleted) == 0 && !waitsForLock("DeleteKey") {
			runtime.Gosched()
		}
		return f.Add(config.Source{Type: config.SourceSSH, ID: "web", Label: "Web", Host: "10.0.0.5",
			User: "deploy", IdentityFile: "ssh/keys/id", Path: "/x.log"})
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := <-deleted; !errors.Is(err, ErrKeyInUse) {
		t.Errorf("delete: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(e.p.Keys(), "id")); err != nil {
		t.Error("the key is gone")
	}
}

// otherSpellings are Paths values that name the folder of e.p.
func otherSpellings(e *env) []Paths {
	link := filepath.Join(filepath.Dir(e.p.Root), "link")
	e.link(e.p.Root, link)
	return []Paths{e.p, {Root: link}, {Root: e.p.Root + "/."}, {Root: e.real(e.p.Root)}}
}

func TestConcurrentEdits(t *testing.T) {
	e := newEnv(t)
	e.write(e.p.Config(), `{"sources":[]}`)
	paths := otherSpellings(e)
	d := digest(t, e.p)
	errs := make([]error, len(paths))
	// The first edit holds the lock until the others have been started.
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	var wg sync.WaitGroup
	wg.Go(func() {
		defer once.Do(func() { close(entered) }) // do not hang when fn is not called
		errs[0] = Edit(paths[0], d, func(f *configure.File) error {
			once.Do(func() { close(entered) })
			<-release
			return addSource("s0")(f)
		})
	})
	<-entered
	for i := 1; i < len(paths); i++ {
		wg.Go(func() { errs[i] = Edit(paths[i], d, addSource(fmt.Sprint("s", i))) })
	}
	close(release)
	wg.Wait()
	for i, err := range errs {
		if (i == 0) != (err == nil) || i > 0 && !errors.Is(err, ErrConflict) {
			t.Errorf("edit %d: %v", i, err)
		}
	}
}

func TestOneLockPerFolder(t *testing.T) {
	e := newEnv(t)
	var first *sync.Mutex
	for _, p := range otherSpellings(e) {
		root, err := p.realRoot()
		if err != nil {
			t.Fatal(err)
		}
		mu := rootMutex(root)
		if first == nil {
			first = mu
		}
		if mu != first {
			t.Errorf("%s has its own lock", p.Root)
		}
	}
	root, _ := e.other.realRoot()
	if rootMutex(root) == first {
		t.Error("two projects share a lock")
	}
}

// What happens to the file between the last look at it and the save.
func TestEditWhenTheFileChangesRightBeforeTheSave(t *testing.T) {
	e := newEnv(t)
	if err := Edit(e.p, "", addSource("one")); err != nil {
		t.Fatal(err)
	}
	path := e.p.Config()
	content := readFile(t, path)
	during := func(do func()) error {
		beforeSave = do
		defer func() { beforeSave = func() {} }()
		return Edit(e.p, digest(t, e.p), addSource("two"))
	}

	other := strings.Replace(content, `"one"`, `"uno"`, 1)
	err := during(func() {
		if err := os.WriteFile(path, []byte(other), 0o600); err != nil {
			t.Fatal(err)
		}
	})
	if !errors.Is(err, ErrConflict) || readFile(t, path) != other {
		t.Errorf("changed file: %v\n%s", err, readFile(t, path))
	}

	// A link to a file with the same content must not lead the write outside.
	outside := filepath.Join(t.TempDir(), "outside.json")
	if err := os.WriteFile(outside, []byte(other), 0o600); err != nil {
		t.Fatal(err)
	}
	err = during(func() {
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, path); err != nil {
			t.Skip("no symlinks:", err)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	if readFile(t, outside) != other {
		t.Error("written through the link")
	}
	if st, err := os.Lstat(path); err != nil || !st.Mode().IsRegular() || !strings.Contains(readFile(t, path), `"two"`) {
		t.Errorf("the project's file: %v %v", st, err)
	}
}
