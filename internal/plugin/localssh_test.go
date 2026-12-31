package plugin

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/skromesch/mcplogview-go/internal/config"
	"github.com/skromesch/mcplogview-go/internal/logs"
)

// The test backend must read like the real one, or tests prove nothing.
func TestLocalBackendTailLikeSSH(t *testing.T) {
	file := filepath.Join(t.TempDir(), "a.log")
	put := func(text string) {
		if err := os.WriteFile(file, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	tail := func(offset int64, maxLines int) logs.RangeResult {
		t.Helper()
		r, err := (&localBackend{}).Tail(context.Background(), config.Source{}, file, offset, maxLines)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	put("a\nb")
	if r := tail(0, 10); !reflect.DeepEqual(r.Lines, []string{"a"}) || r.Offset != 2 || r.Size != 3 || !r.EOF {
		t.Errorf("unfinished last line: %+v", r)
	}
	if r := tail(2, 10); len(r.Lines) != 0 || r.Offset != 2 || !r.EOF {
		t.Errorf("only an unfinished line: %+v", r)
	}
	put("a\nb\nc\n")
	if r := tail(0, 2); !reflect.DeepEqual(r.Lines, []string{"a", "b"}) || r.Offset != 4 || r.EOF {
		t.Errorf("page: %+v", r)
	}
	put(strings.Repeat("x", logs.MaxSSHBytes+5) + "\n")
	if r := tail(0, 2); len(r.Lines) != 1 || r.Offset != logs.MaxSSHBytes || r.EOF {
		t.Errorf("huge line: %d lines, offset %d, eof %v", len(r.Lines), r.Offset, r.EOF)
	}
}

func TestLocalBackendExecEndsWithItsContext(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("no sh here")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := (&localBackend{}).Exec(ctx, config.Source{}, "sleep 20; echo x")
	if took := time.Since(start); err == nil || took > 10*time.Second {
		t.Errorf("%v after %v", err, took)
	}
}
