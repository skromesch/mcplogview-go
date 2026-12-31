package project

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/skromesch/mcplogview-go/internal/config"
	"github.com/skromesch/mcplogview-go/internal/hub/store"
)

// Work in the background ends when its project is deleted and when the hub
// stops, which waits for it.
func TestGoEndsWithTheProjectAndTheHub(t *testing.T) {
	h := newHub(t)
	h.add(acme, "app")
	h.add(globex, "app")
	work := func(id string) (ended chan error) {
		ended = make(chan error, 1)
		started := make(chan struct{})
		h.must(h.m.Go(id, func(ctx context.Context) {
			close(started)
			select {
			case <-ctx.Done():
				ended <- ctx.Err()
			case <-time.After(10 * time.Second):
				ended <- errors.New("it went on")
			}
		}))
		<-started
		return ended
	}
	first, second := work(acme), work(globex)
	h.must(h.m.Delete(acme))
	if err := <-first; !errors.Is(err, context.Canceled) {
		t.Error("after the removal:", err)
	}
	select {
	case err := <-second:
		t.Error("the work for another project ended:", err)
	default:
	}
	never := func(context.Context) { t.Error("it ran") }
	if err := h.m.Go(acme, never); !errors.Is(err, store.ErrNotFound) {
		t.Error("for a project that is gone:", err)
	}
	h.m.Close()
	select {
	case err := <-second:
		if !errors.Is(err, context.Canceled) {
			t.Error("after the stop:", err)
		}
	default:
		t.Error("Close did not wait")
	}
	if h.m.Go(globex, never) == nil {
		t.Error("it can begin after the stop")
	}
}

// The digest tells later whether somebody has replaced the files by hand.
func TestInstallFromGitKeepsTheDigest(t *testing.T) {
	e := newEnv(t)
	r := config.PluginRef{Name: "demo", Git: "https://git.example/demo"}
	_, err := installGit(t.Context(), e.p, r, false, filesOf("c1", map[string]string{"init.lua": "one"}), yes)
	e.must(err)
	f, err := FilesOfPlugin(e.p, "demo")
	e.must(err)
	sum, ok := NewLiveFiles().Digest(e.p, "demo", 5*time.Second)
	if !ok || len(sum) != 64 || f.Entry.SHA256 != sum || f.Entry.Commit != "c1" {
		t.Errorf("%+v, the files have %q", f.Entry, sum)
	}
}

// A panic in the background ends the work, not the hub.
func TestGoSurvivesAPanic(t *testing.T) {
	h := newHub(t)
	h.add(acme, "app")
	h.must(h.m.Go(acme, func(context.Context) { panic("SECRET") }))
	h.m.Close() // waits for it
	if log := h.log.text(); !strings.Contains(log, "panic in the background") || !strings.Contains(log, "background_test.go") || strings.Contains(log, "SECRET") {
		t.Error(log)
	}
}
