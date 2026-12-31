package plugin

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/skromesch/mcplogview-go/internal/config"
)

func TestTrial(t *testing.T) {
	live := t.TempDir()
	writePlugin(t, live, "demo", rootPlugin("demo"))
	writePlugin(t, live, "other", rootPlugin("orders"))
	h := NewHost(Options{})
	defer h.Close()
	h.Reload(plugins(live, config.PluginRef{Name: "demo"}, config.PluginRef{Name: "other"}))
	before := h.Registered()

	try := func(lua string, sources ...config.Source) error {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "init.lua"), []byte(lua), 0o600); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
		defer cancel()
		_, err := Trial(ctx, Options{DefaultInstances: 3, ReservedToolNames: []string{"read_log_chunk"}}, config.PluginRef{Name: "demo"}, dir, nil, sources, before)
		return err
	}
	// Its own id is no clash, as the new files replace the old.
	if err := try(rootPlugin("demo")); err != nil {
		t.Fatal(err)
	}
	var taken *TakenError
	if err := try(rootPlugin("orders")); !errors.As(err, &taken) || taken.By.Name != "other" {
		t.Error("id of another plugin:", err)
	}
	if err := try(rootPlugin("web"), config.Source{ID: "web"}); !errors.As(err, &taken) || taken.By.Kind != OwnerSource {
		t.Error("id of a source:", err)
	}
	if err := try(`mcp.tool.register{ name = "read_log_chunk", description = "x", handler = function() end } return { api_version = 1 }`); !errors.As(err, &taken) {
		t.Error("name of a tool:", err)
	}
	if err := try(`return { api_version = 9 }`); !errors.Is(err, ErrAPIVersion) {
		t.Error("version:", err)
	}
	if err := try(`error("x")`); err == nil {
		t.Error("an error in the code was not noticed")
	}
	begin := time.Now()
	if err := try(`while true do end`); !errors.Is(err, ErrTimeout) || time.Since(begin) > 5*time.Second {
		t.Error("endless loop:", err, time.Since(begin))
	}
	if now := h.Registered(); len(now.Roots) != 2 || len(now.Plugins) != 2 {
		t.Errorf("%+v", now)
	}
}
