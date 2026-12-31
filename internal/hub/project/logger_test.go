package project

import (
	"errors"
	"strings"
	"sync"
	"testing"
)

// memLog keeps the lines like the file logger writes them.
type memLog struct {
	mu     sync.Mutex
	lines  []string
	closed bool
}

func (l *memLog) add(s string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, s)
}
func (l *memLog) Info(m string)             { l.add(m) }
func (l *memLog) Error(m string, err error) { l.add(m + " | " + err.Error()) }
func (l *memLog) Close()                    { l.closed = true }
func (l *memLog) text() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Join(l.lines, "\n")
}

func TestLogger(t *testing.T) {
	var mem memLog
	l := projectLogger{"acme", &mem}
	secret := errors.New("secret\nline")
	l.Info("config loaded")
	l.Info("tool=read_log_chunk sourceId=secret maxLines=5")
	l.Info("tool=list_logs parent=secret")
	l.Info("tool=list_logs")
	l.Info("tool=echo plugin=shop")
	l.Info("tool=follow_log denied by plugin shop sourceId=secret")
	l.Error("tool=echo failed plugin=shop", secret)
	l.Error("tool=read_log_chunk failed sourceId=secret", secret)
	l.Info("plugin shop: loaded (1 sources, 2 tools)")
	l.Info("plugin shop: loaded secret (1 sources, 2 tools)")
	l.Info("plugin shop: secret")
	l.Error("plugin shop", secret)
	l.Error("plugin shop: before_tool hook ignored", secret)
	l.Error("plugin shop: load failed", errors.New("no such\nfile"))
	l.Error("two", errors.New("a\nb"))
	l.Error("no cause", nil)
	l.Close()
	eq(t, mem.lines, []string{
		"project=acme config loaded",
		"project=acme tool=read_log_chunk",
		"project=acme tool=list_logs",
		"project=acme tool=list_logs",
		"project=acme tool=echo plugin=shop",
		"project=acme tool=follow_log denied by plugin shop",
		"project=acme tool=echo failed plugin=shop | failed",
		"project=acme tool=read_log_chunk failed | failed",
		"project=acme plugin shop: loaded (1 sources, 2 tools)",
		"project=acme plugin shop | failed",
		"project=acme plugin shop: before_tool hook ignored | failed",
		"project=acme plugin shop: load failed | failed in the plugin's code or while reading it",
		"project=acme two | a b",
		"project=acme no cause | unknown",
	})
	if mem.closed {
		t.Error("the hub's log was closed")
	}
}
