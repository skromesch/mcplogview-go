package project

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/skromesch/mcplogview-go/internal/pluginmgr"
)

// A folder that is slow to read does not hold up whoever looks.
func TestShelfDoesNotWait(t *testing.T) {
	dir := t.TempDir()
	put := func(text string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Join(dir, "demo"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "demo", "init.lua"), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	put("one")
	s := NewShelf(dir)
	look := func(wait time.Duration) ShelfPlugin {
		return s.Look([]string{"demo", "../x"}, wait)["demo"]
	}
	block := func() {
		for range shelfReads {
			s.slots <- struct{}{}
		}
	}
	release := func() {
		for range shelfReads {
			<-s.slots
		}
	}
	block()
	if got := look(time.Millisecond); !got.Pending || got.There {
		t.Errorf("%+v", got)
	}
	release()
	first := look(time.Minute)
	if !first.There || first.Digest == "" || first.Error != "" {
		t.Fatalf("%+v", first)
	}
	put("another one")
	block()
	if got := look(time.Millisecond); got != first { // what was known before
		t.Errorf("%+v", got)
	}
	release()
	if got := look(time.Minute); got.Digest == first.Digest || got.Digest == "" {
		t.Errorf("%+v", got)
	}
	if err := os.RemoveAll(filepath.Join(dir, "demo")); err != nil {
		t.Fatal(err)
	}
	if got := look(time.Minute); got != (ShelfPlugin{}) {
		t.Errorf("%+v", got)
	}
	if len(NewShelf("").Look([]string{"demo"}, time.Minute)) != 0 {
		t.Error("a shelf that is off has something")
	}
}

// Whoever installs from a folder that hangs gets away in time, and does not
// pile up readers.
func TestShelfThatHangs(t *testing.T) {
	s := NewShelf(t.TempDir())
	hang := make(chan struct{})
	ended := make(chan struct{}, 2)
	s.read = func(context.Context, string, string) (pluginmgr.LockEntry, error) {
		<-hang
		ended <- struct{}{}
		return pluginmgr.LockEntry{}, nil
	}
	get := func(project string) error {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer cancel()
		_, err := s.Get(ctx, project, "demo", t.TempDir())
		return err
	}
	for _, project := range []string{"shop", "blog"} {
		if err := get(project); !errors.Is(err, context.DeadlineExceeded) {
			t.Error(err)
		}
	}
	if err := get("shop"); !errors.Is(err, errShelfBusy) || ExplainPluginFiles(err) != err {
		t.Error(err)
	}
	close(hang)
	<-ended
	<-ended
	for range 100 {
		if err := get("shop"); err == nil {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Error("the place was not given back")
}
