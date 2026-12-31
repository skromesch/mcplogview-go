package project

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/skromesch/mcplogview-go/internal/hub/lang"
	"github.com/skromesch/mcplogview-go/internal/hub/store"
)

// hiddenName stands for a name that has a secret in it.
var hiddenName = lang.T("(its name has a secret in it)", "(a neve titkot tartalmaz)")

// own recognises what belongs to the hub alone in a text that people wrote.
type own struct{ dirs []ownDir }

type ownDir struct {
	path []byte
	use  *regexp.Regexp // the path where it is no part of another one
}

// newOwn needs the paths as they are written, as lock resolves links.
func newOwn(p Paths) own {
	var o own
	id := regexp.QuoteMeta(filepath.Base(p.Root))
	dirs := []string{p.dataDir()}
	if real, err := filepath.EvalSymlinks(dirs[0]); err == nil && real != dirs[0] {
		dirs = append(dirs, real)
	}
	for _, dir := range dirs {
		below := ""
		if strings.Count(filepath.ToSlash(dir), "/") < 2 {
			// Something like /data, which other servers have as well: only what
			// the hub puts there counts.
			below = `[/\\](?:hub\.db|hub\.log|projects[/\\](?:` + id + `|[^/\\\s]+[/\\](?:ssh|secrets|plugins|log-skills|mcplogview\.json)))`
		}
		o.dirs = append(o.dirs, ownDir{[]byte(dir), regexp.MustCompile(`(?:^|[^\pL\pN_.~-])` + regexp.QuoteMeta(dir) + below + `(?:$|[^\pL\pN_-])`)})
	}
	return o
}

// secretIn returns what kind of secret is in a text, or nothing. A
// private key is known by its first line, in the formats of OpenSSH, PEM and
// PuTTY.
func secretIn(text []byte) string {
	switch {
	case bytes.Contains(text, []byte("PRIVATE KEY-----")), bytes.Contains(text, []byte("PuTTY-User-Key-File")):
		return lang.T("a private key", "privát kulcs")
	case store.HasToken(text):
		return lang.T("a token of the hub", "a hub egyik tokenje")
	}
	return ""
}

// in is secretIn for the paths of the hub as well.
func (o own) in(text []byte) string {
	if what := secretIn(text); what != "" {
		return what
	}
	if slices.ContainsFunc(o.dirs, func(d ownDir) bool { return bytes.Contains(text, d.path) && d.use.Match(text) }) {
		return lang.T("the path of the hub's data folder", "a hub adatmappájának útvonala")
	}
	return ""
}

// inJSON is in for each key and text of v as a reader of the JSON gets it. It
// goes through the written form, where a key can be there twice.
func (o own) inJSON(v any) string {
	text, err := exportJSON(v)
	if err != nil {
		return lang.T("an unreadable value", "olvashatatlan érték")
	}
	dec := json.NewDecoder(bytes.NewReader(text))
	dec.UseNumber()
	for {
		t, err := dec.Token()
		if err != nil {
			return "" // the end: exportJSON writes nothing invalid
		}
		if s, ok := t.(string); ok {
			if what := o.in([]byte(s)); what != "" {
				return what
			}
		}
	}
}
