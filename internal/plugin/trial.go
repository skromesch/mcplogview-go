package plugin

import (
	"context"
	"fmt"
	"path/filepath"
	"time"

	"github.com/skromesch/mcplogview-go/internal/config"
)

// trialGrace is how long Trial waits for the plugin's code to notice that the
// time is over. Some Lua functions cannot be interrupted.
const trialGrace = time.Second

// Trial loads the plugin ref as Reload would, with all its instances, and unloads
// it again: from the folder dir, or when that is "" from where it is in dirs. It
// returns what the plugin registered. Nothing is published, no hook is fired and
// no running plugin is touched. sources and others, without the plugin itself,
// have the ids and names that are taken. The error is a load error as in
// PluginStatus.Err; it is ErrTimeout when ctx ends first.
func Trial(ctx context.Context, o Options, ref config.PluginRef, dir string, dirs []string, sources []config.Source, others Registered) (Registered, error) {
	o.LoadContext = ctx
	h := NewHost(o)
	taken, toolTaken := map[string]Owner{}, map[string]Owner{}
	for _, s := range sources {
		taken[s.ID] = Owner{OwnerSource, s.ID}
	}
	for _, n := range h.reserved {
		toolTaken[n] = Owner{OwnerBuiltin, n}
	}
	for _, r := range others.Roots {
		if r.Plugin != ref.Name {
			taken[r.ID] = Owner{OwnerPlugin, r.Plugin}
		}
	}
	for _, t := range others.Tools {
		if t.Plugin != ref.Name {
			toolTaken[t.Name] = Owner{OwnerPlugin, t.Plugin}
		}
	}

	type result struct {
		reg Registered
		err error
	}
	done := make(chan result, 1)
	go func() {
		defer func() {
			if v := recover(); v != nil {
				done <- result{err: fmt.Errorf("plugin %s: panic: %v", ref.Name, v)}
			}
		}()
		var (
			p   *pool
			err error
			reg Registered
		)
		if dir == "" {
			p, err = h.load(ref, dirs, taken, toolTaken)
		} else {
			p, err = h.loadFrom(ref, filepath.Join(dir, "init.lua"), ref.Name+"/init.lua", taken, toolTaken)
		}
		if err == nil {
			reg.Plugins = []string{ref.Name}
			for _, s := range p.all[0].sources {
				reg.Roots = append(reg.Roots, s.root)
			}
			for _, t := range p.all[0].tools {
				reg.Tools = append(reg.Tools, t.def)
			}
			reg.Skills = p.all[0].skills // of an instance that nobody uses any more
			p.close()
		}
		done <- result{reg, err}
	}()
	late := kindError{ErrTimeout, fmt.Sprintf("plugin %s: the trial took too long", ref.Name)}
	select {
	case r := <-done:
		if r.err != nil && ctx.Err() != nil {
			return Registered{}, late
		}
		return r.reg, r.err
	case <-ctx.Done():
	}
	select { // the instances are closed as soon as the code returns
	case <-done:
	case <-time.After(trialGrace):
	}
	return Registered{}, late
}
