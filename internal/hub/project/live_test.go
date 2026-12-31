package project

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/skromesch/mcplogview-go/internal/pluginmgr"
)

func TestLiveFiles(t *testing.T) {
	e := newEnv(t)
	l := NewLiveFiles()
	reads, slow := 0, make(chan struct{})
	close(slow)
	read := l.read
	l.read = func(ctx context.Context, src *pluginmgr.Source) (string, error) {
		reads++
		<-slow
		return read(ctx, src)
	}
	look := func(wait time.Duration) (string, bool) { return l.Digest(e.p, "demo", wait) }

	if sum, ok := look(time.Minute); sum != "" || !ok {
		t.Errorf("without files %q %t", sum, ok)
	}
	file := filepath.Join(e.p.Plugins(), "demo", "init.lua")
	e.write(file, "one")
	one, ok := look(time.Minute)
	again, _ := look(time.Minute)
	if !ok || len(one) != 64 || again != one || reads != 1 {
		t.Errorf("%q %q, %d reads", one, again, reads)
	}
	slow = make(chan struct{})
	e.write(file, "other")
	for range 2 {
		if sum, ok := look(10 * time.Millisecond); ok {
			t.Errorf("known too early: %q", sum)
		}
	}
	close(slow)
	if two, ok := look(time.Minute); !ok || two == one || reads != 2 {
		t.Errorf("%q, %d reads", two, reads)
	}
	e.must(os.RemoveAll(filepath.Dir(file)))
	if sum, ok := look(time.Minute); sum != "" || !ok {
		t.Errorf("deleted: %q %t", sum, ok)
	}
}
