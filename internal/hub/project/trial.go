package project

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"time"

	"github.com/skromesch/mcplogview-go/internal/config"
	"github.com/skromesch/mcplogview-go/internal/hub/lang"
	"github.com/skromesch/mcplogview-go/internal/plugin"
	"github.com/skromesch/mcplogview-go/internal/pluginmgr"
	"github.com/skromesch/mcplogview-go/internal/server"
)

// ErrPluginTrial means that a plugin does not load with its new files.
var ErrPluginTrial = errors.New("the trial of the plugin failed")

// maxOffers is how many sources and tools a TrialResult names.
const maxOffers = 50

// TrialResult is how a trial run of the installed files ended.
type TrialResult struct {
	Time     time.Time
	Run      int64  // as in the LogLines of the run
	Error    string // why the plugin does not load; "" when it does
	Sources  []string
	Tools    []string
	Skills   []string // the sources of Sources that have one
	NSources int      // also those that are not named
	NTools   int
	// Seen is what SeenByTrial returned when the run began.
	Seen string
}

// TryPlugin loads the plugin name of the project from the folder dir with its
// block of the config file, as it would be loaded for real, and unloads it. The
// running plugins are not touched, and what they registered counts as taken. A
// plugin that is switched off is tried, too. The error, one with ErrPluginTrial
// if it is about the files, is safe to show and to log. The Error of
// the result has the words of the plugin and is for system administrators only.
func (m *Manager) TryPlugin(ctx context.Context, id, name, dir string) (TrialResult, error) {
	return m.try(ctx, id, name, dir, nil)
}

// TryInstalled does the same with the files that the plugin has now and keeps the
// result for PluginLog. raw is the block to try, nil for that of the config file.
// A plugin that does not load is no error here, but the Error of the result.
func (m *Manager) TryInstalled(ctx context.Context, id, name string, raw json.RawMessage) (TrialResult, error) {
	r, err := m.try(ctx, id, name, "", raw)
	if errors.Is(err, ErrPluginTrial) {
		err = nil
	}
	return r, err
}

func (m *Manager) try(ctx context.Context, id, name, dir string, raw json.RawMessage) (r TrialResult, err error) {
	// While it runs the project stays known, so that a stop ends the trial.
	e, end, err := m.begin(id)
	if err != nil {
		return r, err
	}
	defer end()
	var running plugin.Registered
	m.mu.Lock()
	life := e.ctx
	if e.live != nil {
		running = e.live.rt.Plugins().Registered()
	}
	m.mu.Unlock()
	p, err := m.Paths(id)
	if err != nil {
		return r, err
	}
	g, err := m.st.Grants(id)
	if err != nil {
		return r, storeError(err)
	}
	cfg, _, err := Load(p, g)
	if err != nil {
		return r, err
	}
	var ref config.PluginRef
	if raw != nil {
		if ref, err = decode[config.PluginRef](raw); err == nil {
			ref, err = CheckPlugin(p, g, ref)
		}
		if err != nil {
			return r, err
		}
	} else {
		n := slices.IndexFunc(cfg.Plugins, func(r config.PluginRef) bool { return r.Name == name })
		file, err := ReadPlugins(p, g)
		at := file.Find(name)
		if n < 0 || err != nil || at < 0 { // changed since the caller looked
			return r, ErrConflict
		}
		ref, raw = cfg.Plugins[n], file.Entries[at].Raw
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer context.AfterFunc(life, cancel)()
	pl := m.logs.find(id)
	if pl == nil { // not synced yet
		pl = &projectLog{all: m.logs, hide: newHider(p)}
	}
	r = TrialResult{Time: m.logs.now(), Run: m.logs.nextTrial()}
	if dir == "" {
		r.Seen = SeenByTrial(ctx, p, name, raw)
	}
	o := runtimeOptions(ctx)
	o.Logger, o.ReservedToolNames = m.logger(id), server.ToolNames
	var over atomic.Bool // code that cannot be interrupted may go on for a while
	hear := pl.observer(r.Run, false)
	o.Observe = func(ev plugin.Event) {
		if !over.Load() {
			hear(ev)
		}
	}
	reg, err := plugin.Trial(ctx, o, ref, dir, cfg.PluginDirs, cfg.Sources, running)
	over.Store(true)
	if life.Err() != nil {
		return r, m.gone()
	}
	line := LogLine{Trial: r.Run, What: lang.T("trial", "kipróbálás")}
	msg := ""
	if err != nil {
		var log error
		log, msg = loadFailure(err)
		what := "the trial of new files failed"
		if dir == "" {
			what = "the trial failed"
		}
		m.logger(id).Error("plugin "+name+": "+what, log)
		r.Error = pl.explain(err)
		line.Failed, line.Text = true, r.Error
	} else {
		r.NSources, r.NTools = len(reg.Roots), len(reg.Tools)
		line.Text = registered(r.NSources, r.NTools)
		for _, s := range reg.Roots[:min(maxOffers, len(reg.Roots))] {
			r.Sources = append(r.Sources, s.ID)
			if reg.Skills[s.ID] != "" {
				r.Skills = append(r.Skills, s.ID)
			}
		}
		for _, t := range reg.Tools[:min(maxOffers, len(reg.Tools))] {
			r.Tools = append(r.Tools, t.Name)
		}
	}
	pl.add(name, line)
	if dir == "" {
		pl.setTrial(name, r)
	}
	if err != nil {
		return r, &loadError{lang.T("The plugin does not start with the new files. ", "A plugin az új fájlokkal nem indul el. ") + msg, ErrPluginTrial}
	}
	return r, nil
}

// SeenByTrial names what a trial run depends on: the block, the files and the
// token. It is "" when the files cannot be looked at before ctx ends.
func SeenByTrial(ctx context.Context, p Paths, name string, raw json.RawMessage) string {
	files := "none"
	if dir, err := p.openPlugins(false); err == nil {
		defer dir.Close()
		if st, err := dir.Lstat(name + ".lua"); err == nil {
			files = fmt.Sprintf("file %d %d", st.Size(), st.ModTime().UnixNano())
		} else if src, err := pluginmgr.OpenSource(dir, name); err == nil {
			defer src.Close()
			if files, err = src.Stamp(ctx); err != nil {
				return ""
			}
		}
	}
	token := ""
	if ref, err := decode[config.PluginRef](raw); err == nil {
		if file, ok := (PluginEntry{Ref: ref}).TokenFile(); ok {
			if since, err := TokenSince(p, file); err == nil {
				token = since.String()
			}
		}
		// Switching the plugin on changes nothing of what was tried.
		ref.Enabled = nil
		if plain, err := json.Marshal(ref); err == nil {
			raw = plain
		}
	}
	sum := sha256.Sum256(fmt.Appendf(nil, "%q %q %q", raw, files, token))
	return hex.EncodeToString(sum[:])
}

// CheckNewFiles is for the files of a plugin that is switched off, whose settings
// may be missing: they are not run, but init.lua must be Lua code. The error is
// safe to show.
func (m *Manager) CheckNewFiles(id, name, dir string) error {
	err := plugin.CheckSyntax(filepath.Join(dir, "init.lua"), name+"/init.lua")
	if err == nil {
		return nil
	}
	if at := (*os.PathError)(nil); errors.As(err, &at) {
		return storageError(errPluginStore, err)
	}
	text := lang.T("init.lua is not valid Lua code, so it cannot be installed.", "Az init.lua nem hibátlan Lua kód, ezért nem telepíthető.")
	if pl := m.logs.find(id); pl != nil {
		why := pl.explain(err)
		pl.add(name, LogLine{Failed: true, What: lang.T("install", "telepítés"), Text: why})
		text += " " + why
	}
	return &loadError{text, ErrPluginTrial}
}
