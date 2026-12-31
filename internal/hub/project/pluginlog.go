package project

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"net/url"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/skromesch/mcplogview-go/internal/hub/lang"
	"github.com/skromesch/mcplogview-go/internal/plugin"
)

// The last lines of each plugin are kept in memory, for the system administrators
// who set it up. What plugins log may quote anything, so it stays out of the hub's
// log (see projectLogger) and goes to them only.

const (
	maxLogLines  = 500       // of one plugin
	maxLogBytes  = 256 << 10 // the same
	maxLogTotal  = 16 << 20  // of all plugins of all projects
	maxLogLine   = 4 << 10   // one line, the rest is cut
	lineOverhead = 100       // what a line needs besides its texts
	maxHidden    = 64        // tokens of one project that are remembered
	minHidden    = 4         // a shorter token is too likely to be part of a word
	hiddenAge    = 2 * time.Second
)

// LogLine is one line in the log of a plugin. Its texts are safe to show to a
// system administrator.
type LogLine struct {
	Time   time.Time
	Failed bool
	Trial  int64  // number of the trial run that it is from; 0 for the running plugin
	What   string // what it is about; "" for a line that the plugin wrote
	Text   string
}

func (l LogLine) size() int { return len(l.What) + len(l.Text) + lineOverhead }

// PluginLog is what is known about one plugin since the hub started.
type PluginLog struct {
	Lines []LogLine    // the newest first
	Cut   bool         // older lines were dropped
	Trial *TrialResult // the last one of the installed files; nil: none
}

// pluginLogs has the logs of all projects.
type pluginLogs struct {
	now                 func() time.Time
	lines, bytes, total int

	mu       sync.Mutex
	projects map[string]*projectLog
	used     int
	trials   int64
}

func newPluginLogs() *pluginLogs {
	return &pluginLogs{now: time.Now, lines: maxLogLines, bytes: maxLogBytes, total: maxLogTotal, projects: map[string]*projectLog{}}
}

// projectLog belongs to one project from its first sync until it is deleted. A
// project that gets the same id later has another one.
type projectLog struct {
	all     *pluginLogs
	hide    *hider
	plugins map[string]*pluginBuffer // guarded by pluginLogs.mu; nil once deleted
}

type pluginBuffer struct {
	lines []LogLine
	used  int
	cut   bool
	trial *TrialResult
}

// open returns the log of a project that has these plugins. Those of others end.
func (l *pluginLogs) open(id string, p Paths, plugins map[string]bool) *projectLog {
	l.mu.Lock()
	defer l.mu.Unlock()
	pl := l.projects[id]
	if pl == nil {
		pl = &projectLog{all: l, hide: newHider(p), plugins: map[string]*pluginBuffer{}}
		l.projects[id] = pl
	}
	for name, b := range pl.plugins {
		if !plugins[name] {
			l.used -= b.used
			delete(pl.plugins, name)
		}
	}
	for name := range plugins {
		if pl.plugins[name] == nil {
			pl.plugins[name] = &pluginBuffer{}
		}
	}
	return pl
}

// find returns the log of a project, or nil.
func (l *pluginLogs) find(id string) *projectLog {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.projects[id]
}

// drop forgets a project. What still runs there writes nowhere.
func (l *pluginLogs) drop(id string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if pl := l.projects[id]; pl != nil {
		for _, b := range pl.plugins {
			l.used -= b.used
		}
		pl.plugins = nil
		delete(l.projects, id)
	}
}

func (l *pluginLogs) nextTrial() int64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.trials++
	return l.trials
}

// add keeps a line whose texts are clean.
func (pl *projectLog) add(name string, line LogLine) {
	l := pl.all
	l.mu.Lock()
	defer l.mu.Unlock()
	b := pl.plugins[name]
	if b == nil { // deleted, or another plugin by now
		return
	}
	line.Time = l.now()
	b.lines = append(b.lines, line)
	b.used += line.size()
	l.used += line.size()
	for len(b.lines) > l.lines || b.used > l.bytes {
		l.shorten(b)
	}
	for l.used > l.total {
		l.shorten(l.largest())
	}
}

// shorten drops the oldest line of b, which has one.
func (l *pluginLogs) shorten(b *pluginBuffer) {
	n := b.lines[0].size()
	b.lines[0] = LogLine{}
	b.lines = b.lines[1:]
	b.used -= n
	l.used -= n
	b.cut = true
}

// largest returns the log that has the most. So one that is flooded never takes
// the place of smaller ones.
func (l *pluginLogs) largest() (most *pluginBuffer) {
	for _, pl := range l.projects {
		for _, b := range pl.plugins {
			if most == nil || b.used > most.used {
				most = b
			}
		}
	}
	return most
}

func (pl *projectLog) setTrial(name string, r TrialResult) {
	pl.all.mu.Lock()
	defer pl.all.mu.Unlock()
	if b := pl.plugins[name]; b != nil {
		b.trial = &r
	}
}

// PluginLog returns the log of one plugin; it is empty for one without.
func (m *Manager) PluginLog(id, name string) (out PluginLog) {
	pl := m.logs.find(id)
	if pl == nil {
		return out
	}
	m.logs.mu.Lock()
	if b := pl.plugins[name]; b != nil {
		out.Lines, out.Cut = slices.Clone(b.lines), b.cut
		if b.trial != nil {
			t := *b.trial
			out.Trial = &t
		}
	}
	m.logs.mu.Unlock()
	slices.Reverse(out.Lines)
	// A token that was set since then may be in the older lines.
	pl.hide.refresh(true)
	for i := range out.Lines {
		out.Lines[i].Text = pl.hide.again(out.Lines[i].Text)
	}
	if out.Trial != nil {
		out.Trial.Error = pl.hide.again(out.Trial.Error)
	}
	return out
}

// TokensChanged tells the log which tokens it has to hide from now on.
func (m *Manager) TokensChanged(id string) {
	if pl := m.logs.find(id); pl != nil {
		pl.hide.refresh(true)
	}
}

// observer returns what a host tells about its plugins. trial is 0 for the
// running ones, which again tells to be new ones of a project that ran before.
func (pl *projectLog) observer(trial int64, again bool) func(plugin.Event) {
	return func(ev plugin.Event) {
		line := LogLine{Trial: trial, Failed: ev.Failed}
		switch ev.Kind {
		case plugin.EventLog:
			line.Text = pl.hide.clean(ev.Text)
		case plugin.EventLoad:
			line.What = lang.T("load", "betöltés")
			if ev.Again || again {
				line.What = lang.T("reload", "újratöltés")
			}
			if line.Text = registered(ev.Sources, ev.Tools); ev.Err != nil {
				line.Text = pl.explain(ev.Err)
			}
		case plugin.EventCall:
			line.What = ev.What
			line.Text = pl.explainCall(ev.Err, ev.Args)
		}
		pl.add(ev.Plugin, line)
	}
}

func registered(sources, tools int) string {
	return lang.T("Done: ", "Sikerült: ") + lang.Count(sources, "source", "sources", "forrás") + ", " + lang.Count(tools, "tool", "tools", "tool") + "."
}

var (
	// loadPrefix is what the host puts before an error in the plugin's code.
	loadPrefix = regexp.MustCompile(`^plugin [a-z0-9_-]+: ((load|setup): )?`)
	// luaPlace is where in the plugin's files an error happened.
	luaPlace = regexp.MustCompile(`^[a-z0-9_-]+(/init)?\.lua:\d+: `)
)

// explain tells why a plugin did not load, with the file and line.
func (pl *projectLog) explain(err error) string {
	for _, e := range pluginErrors {
		if errors.Is(err, e.kind) {
			return e.msg
		}
	}
	if taken := (*plugin.TakenError)(nil); errors.As(err, &taken) {
		_, msg := takenID(taken)
		return msg
	}
	return pl.hide.clean(loadPrefix.ReplaceAllString(err.Error(), ""))
}

// explainCall does the same for a call. What the caller gave is replaced.
func (pl *projectLog) explainCall(err error, args []string) string {
	switch {
	case errors.Is(err, plugin.ErrTimeout), errors.Is(err, context.DeadlineExceeded):
		return lang.T("The call took too long.", "A hívás túllépte az időkorlátot.")
	case errors.Is(err, plugin.ErrBusy):
		return lang.T("All instances of the plugin were busy, so the call could not be made.", "A plugin minden példánya foglalt volt, ezért a hívás nem fért be.")
	}
	text := err.Error()
	place := luaPlace.FindString(text)
	return place + pl.hide.clean(text[len(place):], givenBy(args)...)
}

// givenBy splits what is known of a call into the values to replace.
func givenBy(args []string) (out []hidden) {
	add := func(s string) {
		s = plainText(s[:min(len(s), maxLogLine)])
		if s == "" {
			return
		}
		out = append(out, hidden{old: s, new: "…", word: utf8.RuneCountInString(s) < 4})
		if q := strconv.Quote(s); q[1:len(q)-1] != s {
			out = append(out, hidden{old: q[1 : len(q)-1], new: "…"})
		}
	}
	for _, a := range args {
		add(a)
		if m := callArgs.FindString(" " + a); m != "" { // of a hook
			for _, part := range strings.Fields(m) {
				_, v, _ := strings.Cut(part, "=")
				add(v)
				for _, seg := range strings.Split(v, "/")[1:] {
					add(seg)
				}
			}
		}
	}
	return out
}

// hidden is a text that is replaced in a log, with word only where it is not part
// of a longer word.
type hidden struct {
	old, new string
	word     bool
}

// hider replaces the tokens of a project and the paths of the server.
type hider struct {
	p     Paths
	paths []hidden

	mu     sync.Mutex
	read   time.Time // when the tokens were read
	tokens []string  // also earlier ones, the newest last
	list   []hidden  // how they are written, replaced as a whole, never changed
}

func newHider(p Paths) *hider {
	h := &hider{p: p}
	for _, root := range []string{p.Root, resolved(p.Root)} {
		// The project's folder is two below that of the hub's data.
		h.paths = append(h.paths, hidden{old: root + string(filepath.Separator)}, hidden{old: root, new: "…"}, hidden{old: filepath.Dir(filepath.Dir(root)), new: "…"})
	}
	h.refresh(true)
	return h
}

func resolved(path string) string {
	if real, err := filepath.EvalSymlinks(path); err == nil {
		return real
	}
	return path
}

// refresh reads the tokens again if that was a while ago, or now.
func (h *hider) refresh(now bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !now && time.Since(h.read) < hiddenAge {
		return
	}
	h.read = time.Now()
	changed := h.list == nil
	for _, t := range h.p.tokens() {
		if !slices.Contains(h.tokens, t) {
			h.tokens, changed = append(h.tokens, t), true
		}
	}
	if !changed {
		return
	}
	h.tokens = h.tokens[max(0, len(h.tokens)-maxHidden):]
	list := []hidden{}
	for _, t := range h.tokens {
		forms := []string{t, url.QueryEscape(t), url.PathEscape(t)}
		for _, f := range forms[1:] {
			forms = append(forms, percent.ReplaceAllStringFunc(f, strings.ToLower))
		}
		if b, err := json.Marshal(t); err == nil {
			forms = append(forms, string(b[1:len(b)-1]))
		}
		for _, f := range []string{t, forms[len(forms)-1]} { // as some JSON writers do
			forms = append(forms, strings.ReplaceAll(f, "/", `\/`))
		}
		slices.Sort(forms)
		for _, f := range slices.Compact(forms) {
			list = append(list, hidden{old: f, new: "***"})
		}
	}
	h.list = list
}

var percent = regexp.MustCompile(`%[0-9A-F]{2}`)

// tokens returns those that the project's plugins send, or sent.
func (p Paths) tokens() (out []string) {
	dir, err := Paths{Root: resolved(p.Root)}.openSecrets(false)
	if err != nil {
		return nil
	}
	defer dir.Close()
	entries, _ := fs.ReadDir(dir.FS(), ".")
	// No plugin gets the access tokens for the repositories, so none can log them.
	entries = slices.DeleteFunc(entries, func(e fs.DirEntry) bool { return strings.HasPrefix(e.Name(), gitTokenPrefix) })
	for _, e := range entries[:min(len(entries), 4*maxHidden)] {
		if data, err := readPlain(dir, e.Name(), maxConfigFile); err == nil {
			if t, err := plugin.HTTPToken(data); err == nil && len(t) >= minHidden {
				out = append(out, t)
			}
		}
	}
	return out
}

// clean makes a text safe for a page: one of at most maxLogLine bytes, without
// tokens, paths of the server, the texts in more and control characters.
func (h *hider) clean(s string, more ...hidden) string {
	h.refresh(false)
	h.mu.Lock()
	tokens := h.list
	h.mu.Unlock()
	longest := 0
	for _, list := range [][]hidden{tokens, h.paths, more} {
		for _, x := range list {
			longest = max(longest, len(x.old))
		}
	}
	// Only what can matter is looked at, as a plugin may log megabytes. A text to
	// hide that begins before the end must be there as a whole.
	whole := len(s)
	s = s[:min(whole, 2*maxLogLine+longest)]
	cut := len(s) < whole
	s = plainText(s)
	end := len(s)
	if cut {
		end = max(0, end-longest)
	}
	// The tokens go first and alone: another text that begins or ends within one
	// must not leave a part of it.
	end = min(len(replaceAll(s, end, tokens)), maxLogLine)
	s = replaceAll(s, len(s), tokens)
	cut = cut || end < len(s)
	var rest []hidden
	for _, x := range slices.Concat(h.paths, more) {
		x.old = replaceAll(x.old, len(x.old), tokens)
		rest = append(rest, x)
	}
	out := replaceAll(s, end, rest)
	if len(out) > maxLogLine {
		out, cut = strings.ToValidUTF8(out[:maxLogLine], ""), true
	}
	if cut {
		out += " …"
	}
	return out
}

// again hides in a clean text what is known by now.
func (h *hider) again(s string) string {
	h.mu.Lock()
	list := h.list
	h.mu.Unlock()
	return replaceAll(s, len(s), list)
}

// replaceAll returns the part of s before end with the texts of list replaced. One
// that begins there is replaced as a whole.
func replaceAll(s string, end int, list []hidden) string {
	next := make([]int, len(list)) // where each is found next; -1: nowhere
	for i, x := range list {
		next[i] = x.find(s, 0)
	}
	var b strings.Builder
	at := 0
	for {
		first := -1
		for i := range list {
			if next[i] >= 0 && next[i] < at {
				next[i] = list[i].find(s, at)
			}
			if next[i] >= 0 && (first < 0 || next[i] < next[first] || next[i] == next[first] && len(list[i].old) > len(list[first].old)) {
				first = i
			}
		}
		if first < 0 || next[first] >= end {
			break
		}
		b.WriteString(s[at:next[first]])
		b.WriteString(list[first].new)
		at = next[first] + len(list[first].old)
	}
	if at < end {
		b.WriteString(strings.ToValidUTF8(s[at:end], ""))
	}
	return b.String()
}

func (x hidden) find(s string, from int) int {
	for x.old != "" {
		n := strings.Index(s[from:], x.old)
		if n < 0 {
			break
		}
		n += from
		if !x.word {
			return n
		}
		before, _ := utf8.DecodeLastRuneInString(s[:n])
		after, _ := utf8.DecodeRuneInString(s[n+len(x.old):])
		if !isWord(before) && !isWord(after) {
			return n
		}
		from = n + len(x.old)
	}
	return -1
}

func isWord(r rune) bool { return r != utf8.RuneError && (unicode.IsLetter(r) || unicode.IsDigit(r)) }

// escapes are the sequences that colour a terminal or move its cursor.
var escapes = regexp.MustCompile(`\x1b\[[0-?]*[ -/]*[@-~]|\x1b\][^\x07\x1b]*(\x07|\x1b\\)|\x1b[@-_]`)

// plainText keeps line ends and what can be printed.
func plainText(s string) string {
	if strings.IndexByte(s, 0x1b) >= 0 {
		s = escapes.ReplaceAllString(s, "")
	}
	return strings.Map(func(r rune) rune {
		switch {
		case r == '\n', unicode.IsPrint(r):
			return r
		case r == '\r':
			return -1
		case unicode.IsSpace(r):
			return ' '
		}
		return utf8.RuneError
	}, s)
}
