package project

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

func TestSkillLifecycle(t *testing.T) {
	e := newEnv(t)
	file := filepath.Join(e.p.Skills(), "web.md")
	text, digest, err := ReadSkill(e.p, "web")
	if text != "" || digest != "" || err != nil {
		t.Fatalf("%q %q %v", text, digest, err)
	}
	n, err := SaveSkill(e.p, "web", "", "---\r\nname: Web\r\n---\r\n# Hí\r\n")
	e.must(err)
	eq(t, e.read(file), "---\nname: Web\n---\n# Hí\n")
	eq(t, n, len(e.read(file)))
	if st, err := os.Stat(file); err != nil || runtime.GOOS != "windows" && st.Mode().Perm() != 0o600 {
		t.Errorf("%v %v", st, err)
	}
	text, digest, err = ReadSkill(e.p, "web")
	if text != e.read(file) || len(digest) != 64 || err != nil {
		t.Fatalf("%q %q %v", text, digest, err)
	}
	for _, old := range []string{"", strings.Repeat("0", 64)} {
		if _, err := SaveSkill(e.p, "web", old, "lost"); !errors.Is(err, ErrConflict) {
			t.Errorf("%q: %v", old, err)
		}
		if err := DeleteSkill(e.p, "web", old); err == nil {
			t.Errorf("%q: deleted", old)
		}
	}
	if got, err := Skills(e.p); err != nil || len(got) != 1 || !got["web"] {
		t.Errorf("%v %v", got, err)
	}
	e.must(DeleteSkill(e.p, "web", digest))
	eq(t, e.read(file), "error")
	if err := DeleteSkill(e.p, "web", digest); !errors.Is(err, ErrConflict) {
		t.Error(err)
	}
}

func TestSkillRefusals(t *testing.T) {
	e := newEnv(t)
	for _, id := range []string{"", "..", ".", "../mcplogview", "a/b", `a\b`, "/etc/x", ".hidden", "a\x00", "a b", strings.Repeat("a", 260)} {
		if _, err := SaveSkill(e.p, id, "", "x"); err == nil {
			t.Errorf("%q: saved", id)
		}
		if _, _, err := ReadSkill(e.p, id); err == nil {
			t.Errorf("%q: read", id)
		}
		if err := DeleteSkill(e.p, id, "x"); err == nil {
			t.Errorf("%q: deleted", id)
		}
	}
	for text, want := range map[string]error{"a\xff": errSkillText, " \n": errSkillEmpty, strings.Repeat("a", MaxSkill+1): errSkillSize} {
		if _, err := SaveSkill(e.p, "web", "", text); !errors.Is(err, want) {
			t.Errorf("%.10q: %v", text, err)
		}
	}
	eq(t, e.read(filepath.Join(e.p.Skills(), "web.md")), "error")
	_, err := SaveSkill(e.p, "web", "", strings.Repeat("a\r\n", MaxSkill/2)) // the limit is on the file
	e.must(err)
}

func TestSkillLinksAreNotFollowed(t *testing.T) {
	e := newEnv(t)
	target := filepath.Join(e.secret, "app.log")
	e.must(os.MkdirAll(e.p.Skills(), 0o700))
	link := filepath.Join(e.p.Skills(), "web.md")
	for _, to := range []string{target, filepath.Join(e.secret, "new.md"), e.p.Config(), e.secret} {
		_ = os.Remove(link)
		e.must(os.Symlink(to, link))
		if text, _, err := ReadSkill(e.p, "web"); err == nil || text != "" {
			t.Errorf("%s: read %q", to, text)
		}
		if _, err := SaveSkill(e.p, "web", "", "mine"); err == nil {
			t.Errorf("%s: saved", to)
		}
		if err := DeleteSkill(e.p, "web", "x"); err == nil {
			t.Errorf("%s: deleted", to)
		}
	}
	e.must(os.RemoveAll(e.p.Skills()))
	e.must(os.Symlink(e.secret, e.p.Skills()))
	if _, err := SaveSkill(e.p, "web", "", "mine"); !errors.Is(err, ErrStorage) || strings.Contains(err.Error(), e.secret) {
		t.Errorf("folder: %v", err)
	}
	if _, err := Skills(e.p); err == nil {
		t.Error("the linked folder was listed")
	}
	entries, _ := os.ReadDir(e.secret)
	if len(entries) != 1 || e.read(target) != "x\n" {
		t.Errorf("outside: %v %q", entries, e.read(target))
	}
}

func TestOneOfTwoSkillEditsWins(t *testing.T) {
	e := newEnv(t)
	var saved, conflicts atomic.Int32
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			switch _, err := SaveSkill(e.p, "web", "", "text"); {
			case err == nil:
				saved.Add(1)
			case errors.Is(err, ErrConflict):
				conflicts.Add(1)
			}
		})
	}
	wg.Wait()
	if saved.Load() != 1 || conflicts.Load() != 7 {
		t.Errorf("%d saved, %d conflicts", saved.Load(), conflicts.Load())
	}
}

func TestSkillsInUse(t *testing.T) {
	e := newEnv(t)
	for cfg, want := range map[string]bool{`{}`: true, `{"skillsDir":"notes"}`: false, `{"skillsDir":"log-skills"}`: true, `{"skillsDir":"/etc"}`: true, `{`: true} {
		e.write(e.p.Config(), cfg)
		if got := SkillsInUse(e.p); got != want {
			t.Errorf("%s: %t", cfg, got)
		}
	}
}
