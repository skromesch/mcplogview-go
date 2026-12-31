package web

import (
	"cmp"
	"maps"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/skromesch/mcplogview-go/internal/hub/lang"
	"github.com/skromesch/mcplogview-go/internal/hub/project"
	"github.com/skromesch/mcplogview-go/internal/hub/store"
	"github.com/skromesch/mcplogview-go/internal/plugin"
)

// What a plugin offers is told from what it registered when it was loaded: no
// code of it runs for a page, and no other server is asked. Everybody who can
// read the project gets the same texts over MCP. They are the plugin author's,
// so they are cut and shown as plain text.

const (
	maxOfferName  = 200    // characters of a label or the name of a parameter
	maxOfferText  = 1000   // characters of a description or hint
	maxSkillShown = 50_000 // characters of a skill
	maxOffers     = 200    // sources, tools and parameters of a tool on the page of a plugin
)

var (
	msgUnsure = lang.T("The project is loading or changing. Reload the page a little later.", "A projekt épp betöltődik vagy változik. Töltsd újra az oldalt kicsit később.")
)

// offers returns what the running plugins of the project registered, without
// those that the config file does not want any more. ok is false when that is
// not known now.
func (h *Handler) offers(p store.Project, blocks []project.PluginEntry) (r plugin.Registered, ok bool) {
	r, ok = h.d.Manager.Plugins(p.ID)
	gone := func(name string) bool {
		return !slices.ContainsFunc(blocks, func(e project.PluginEntry) bool { return e.Ref.Name == name && e.Ref.IsEnabled() && e.Refused == "" })
	}
	r.Plugins = slices.DeleteFunc(r.Plugins, gone)
	r.Roots = slices.DeleteFunc(r.Roots, func(s plugin.Root) bool { return gone(s.Plugin) })
	r.Tools = slices.DeleteFunc(r.Tools, func(t plugin.ToolDef) bool { return gone(t.Plugin) })
	maps.DeleteFunc(r.Skills, func(id, _ string) bool {
		return !slices.ContainsFunc(r.Roots, func(s plugin.Root) bool { return s.ID == id })
	})
	return r, ok
}

// pluginSource is a log source that a plugin gives.
type pluginSource struct {
	ID, Label, Description, Hint, Plugin string
	URL                                  string // of its page
	PluginURL                            string // for those who may see the plugin
	Skill                                bool   // get_log_skill has a text of the plugin, whatever files there are
	SkillURL                             string
}

func newPluginSource(p store.Project, s plugin.Root, skills map[string]string) pluginSource {
	return pluginSource{ID: s.ID, Label: project.ShowText(s.Label, maxOfferName), Description: project.ShowText(s.Description, maxOfferText),
		Hint: project.ShowText(s.Hint, maxOfferText), Plugin: s.Plugin,
		URL:   address("/projects/"+p.ID+"/sources", "", "plugin", s.Plugin, "id", s.ID),
		Skill: skills[s.ID] != "", SkillURL: address("/projects/"+p.ID+"/skills", "", "plugin", s.Plugin, "id", s.ID)}
}

type toolRow struct {
	Name, Description string
	Params            []paramRow
	More              int // parameters that are not in Params
}

// Count is the number of all parameters.
func (t toolRow) Count() int { return len(t.Params) + t.More }

// firstOffers returns the part of a list to show and how many are left out.
func firstOffers[T any](all []T) ([]T, int) {
	n := min(len(all), maxOffers)
	return all[:n], len(all) - n
}

type paramRow struct {
	Name, Type, Description string
	Required                bool
}

var paramTypes = map[string]string{"string": lang.T("text", "szöveg"), "integer": lang.T("integer", "egész szám"), "number": lang.T("number", "szám"), "boolean": lang.T("true or false", "igaz vagy hamis"), "array": lang.T("list", "lista"), "object": lang.T("object", "objektum")}

// newToolRow reads the parameters from the tool's schema, which can have any
// shape that is a JSON schema: what is not understood is left out.
func newToolRow(t plugin.ToolDef) toolRow {
	row := toolRow{Name: t.Name, Description: project.ShowText(t.Description, maxOfferText)}
	required, _ := t.Schema["required"].([]any)
	props, _ := t.Schema["properties"].(map[string]any)
	for name, v := range props {
		about, _ := v.(map[string]any)
		text, _ := about["description"].(string)
		typ, _ := about["type"].(string)
		row.Params = append(row.Params, paramRow{Name: project.ShowText(name, maxOfferName), Type: paramTypes[typ],
			Description: project.ShowText(text, maxOfferText), Required: slices.Contains(required, any(name))})
	}
	// The schema has no order. What is needed comes first.
	slices.SortFunc(row.Params, func(a, b paramRow) int {
		if a.Required != b.Required {
			if a.Required {
				return -1
			}
			return 1
		}
		return cmp.Compare(a.Name, b.Name)
	})
	row.Params, row.More = firstOffers(row.Params)
	return row
}

// addOffers adds to a row what its plugin gives. A plugin that is not loaded is
// not shown as running, whatever the last status says.
func (row *pluginRow) addOffers(p store.Project, r plugin.Registered, ok bool) {
	if row.Class != "ok" {
		return
	}
	if row.Runs = ok && slices.Contains(r.Plugins, row.ID); !row.Runs {
		row.State, row.Class, row.Error = lang.T("unknown", "nem ismert"), "off", msgUnsure
		return
	}
	for _, s := range r.Roots {
		if s.Plugin == row.ID {
			row.Sources = append(row.Sources, newPluginSource(p, s, r.Skills))
		}
	}
	for _, t := range r.Tools {
		if t.Plugin == row.ID {
			row.Tools = append(row.Tools, newToolRow(t))
		}
	}
	row.Sources, row.MoreSources = firstOffers(row.Sources)
	row.Tools, row.MoreTools = firstOffers(row.Tools)
}

// beginning is the first part of a text, up to a space.
func beginning(s string, limit int) string {
	if utf8.RuneCountInString(s) <= limit {
		return s
	}
	s = string([]rune(s)[:limit])
	if i := strings.LastIndexByte(s, ' '); i > len(s)/2 {
		s = s[:i]
	}
	return strings.TrimRight(s, " ,;:") + "…"
}

// contents says how much a project has. Readers get the number of plugins that
// give sources, which list_logs tells them as well.
func (s status) Contents() string {
	switch {
	case s.Plugins == 0:
		return lang.Count(s.Sources, "source", "sources", "forrás")
	case s.Sources == 0:
		return lang.Count(s.Plugins, "plugin", "plugins", "plugin")
	}
	return lang.Count(s.Sources, "source", "sources", "forrás") + ", " + lang.Count(s.Plugins, "plugin", "plugins", "plugin")
}
