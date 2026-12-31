package project

import (
	"context"
	"sync"
	"time"

	"github.com/skromesch/mcplogview-go/internal/config"
	"github.com/skromesch/mcplogview-go/internal/pluginmgr"
)

// LiveFiles knows the digests of the files that plugins have now. As a Shelf it
// reads the files only after a size or time changed, and in the background.
type LiveFiles struct {
	slots chan struct{}
	read  func(ctx context.Context, src *pluginmgr.Source) (string, error)

	mu    sync.Mutex
	known map[string]liveSum
	busy  map[string]chan struct{} // closed when the look at the plugin ends
}

type liveSum struct{ stamp, sum string }

// NewLiveFiles returns one that knows nothing yet.
func NewLiveFiles() *LiveFiles {
	return &LiveFiles{slots: make(chan struct{}, shelfReads), known: map[string]liveSum{}, busy: map[string]chan struct{}{},
		read: func(ctx context.Context, src *pluginmgr.Source) (string, error) { return src.InstalledDigest(ctx) }}
}

// Digest returns the digest of the files that the plugin has now, "" when it has
// none that could be loaded or they cannot be read. ok is false when that takes
// longer than wait; it goes on in the background, for the next call.
func (l *LiveFiles) Digest(p Paths, name string, wait time.Duration) (sum string, ok bool) {
	if (config.PluginRef{Name: name}).Validate() != nil {
		return "", true
	}
	key := p.Root + "\x00" + name
	late := time.NewTimer(wait)
	defer late.Stop()
	for {
		l.mu.Lock()
		end, joined := l.busy[key]
		if !joined {
			end = make(chan struct{})
			l.busy[key] = end
			go l.refresh(p, name, key, end)
		}
		l.mu.Unlock()
		if wait <= 0 {
			return "", false
		}
		select {
		case <-end:
		case <-late.C:
			return "", false
		}
		if joined { // that look may have begun before the last change
			continue
		}
		l.mu.Lock()
		defer l.mu.Unlock()
		now, ok := l.known[key]
		return now.sum, ok
	}
}

func (l *LiveFiles) refresh(p Paths, name, key string, end chan struct{}) {
	l.slots <- struct{}{}
	ctx, cancel := context.WithTimeout(context.Background(), shelfRead)
	l.mu.Lock()
	was, had := l.known[key]
	l.mu.Unlock()
	now, ok := l.look(ctx, p, name, was, had)
	cancel()
	<-l.slots
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.known) >= maxShelf {
		clear(l.known)
	}
	if l.known[key] = now; !ok {
		delete(l.known, key)
	}
	delete(l.busy, key)
	close(end)
}

// look is false when the time was over.
func (l *LiveFiles) look(ctx context.Context, p Paths, name string, was liveSum, had bool) (liveSum, bool) {
	dir, err := p.openPlugins(false)
	if err != nil {
		return liveSum{}, true
	}
	defer dir.Close()
	src, err := pluginmgr.OpenSource(dir, name)
	if err != nil {
		return liveSum{}, true
	}
	defer src.Close()
	stamp, err := src.Stamp(ctx)
	if err == nil && had && stamp == was.stamp {
		return was, true
	}
	if err != nil {
		return liveSum{}, ctx.Err() == nil
	}
	sum, err := l.read(ctx, src)
	if err != nil {
		return liveSum{}, ctx.Err() == nil
	}
	return liveSum{stamp, sum}, true
}
