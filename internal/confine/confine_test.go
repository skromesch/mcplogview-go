//go:build unix

package confine

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestLimits(t *testing.T) {
	base := t.TempDir()
	at := func(p string) string { return filepath.Join(base, p) }
	for _, d := range []string{"srv/data/projects/shop", "logs/shop/sub", "logs-old"} {
		must(t, os.MkdirAll(at(d), 0o755))
	}
	for name, to := range map[string]string{"to-logs": "logs", "to-data": "srv/data", "to-project": at("srv/data/projects/shop"), "to-srv": "srv",
		"logs/out": "../logs-old", "logs/in": "shop/sub", "data-link": "srv/data"} {
		must(t, os.Symlink(to, at(name)))
	}
	data := at("srv/data")
	for _, c := range []struct {
		dir string
		l   Limits
		ok  bool
	}{
		{"logs", Limits{}, true},
		{"logs", Limits{Forbidden: data}, true},
		{"to-logs", Limits{Forbidden: data}, true},
		{"logs/shop/sub", Limits{Within: at("logs"), Forbidden: data}, true},
		{"logs", Limits{Within: at("to-logs")}, true},
		{"logs/in", Limits{Within: at("logs/shop")}, true},
		{"logs-old", Limits{Within: at("logs")}, false},
		{"logs/out", Limits{Within: at("logs")}, false},
		{"logs", Limits{Within: at("logs/shop")}, false},
		{"logs", Limits{Within: at("missing")}, false},
		{"logs", Limits{Forbidden: at("missing")}, false},
		{"srv/data", Limits{Forbidden: data}, false},
		{"srv/data", Limits{Forbidden: at("data-link")}, false},
		{"to-data", Limits{Forbidden: data}, false},
		{"to-project", Limits{Forbidden: data}, false},
		{"to-srv", Limits{Forbidden: data}, false},
		{".", Limits{Forbidden: data}, false},
	} {
		r, err := OpenRoot(at(c.dir), c.l)
		if (err == nil) != c.ok || !c.ok && !errors.Is(err, ErrOutside) {
			t.Errorf("%s %+v: %v", c.dir, c.l, err)
		}
		if err == nil {
			r.Close()
		}
	}
	if _, err := OpenRoot("/", Limits{Forbidden: data}); !errors.Is(err, ErrOutside) {
		t.Errorf("/: %v", err)
	}
	if _, err := OpenRoot(at("missing"), Limits{}); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("missing: %v", err)
	} else if pe := (*os.PathError)(nil); !errors.As(err, &pe) || pe.Path != at("missing") {
		t.Errorf("path in %v", err)
	}
}

func quickly(t *testing.T, what string, f func() error) error {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- f() }()
	select {
	case err := <-done:
		return err
	case <-time.After(20 * time.Second):
		t.Fatalf("%s blocks", what)
		return nil
	}
}

func TestFifoDoesNotBlock(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "x")
	must(t, syscall.Mkfifo(path, 0o600))
	if quickly(t, "OpenRoot", func() error { _, err := OpenRoot(path, Limits{}); return err }) == nil {
		t.Error("a FIFO is a root")
	}
	r, err := OpenRoot(dir, Limits{})
	must(t, err)
	defer r.Close()
	defer func() { beforeOpen = func() {} }()
	file := func() error { _, _, err := OpenFile(r, "x"); return err }
	folder := func() error { _, err := OpenDir(r, "x"); return err }
	for name, f := range map[string]func() error{"OpenFile": file, "OpenDir": folder} {
		if err := quickly(t, name, f); !errors.Is(err, ErrType) {
			t.Errorf("%s: %v", name, err)
		}
		// Also when it takes the place of the file after the look at it.
		must(t, os.Remove(path))
		if name == "OpenFile" {
			must(t, os.WriteFile(path, nil, 0o600))
		} else {
			must(t, os.Mkdir(path, 0o700))
		}
		beforeOpen = func() { must(t, os.Remove(path)); must(t, syscall.Mkfifo(path, 0o600)) }
		if err := quickly(t, name, f); !errors.Is(err, ErrType) {
			t.Errorf("%s after a swap: %v", name, err)
		}
		beforeOpen = func() {}
	}
}
