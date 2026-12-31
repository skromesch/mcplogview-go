package web

import (
	"errors"
	"fmt"
	"math"
	"net/http"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/skromesch/mcplogview-go/internal/hub/lang"
	"github.com/skromesch/mcplogview-go/internal/hub/project"
	"github.com/skromesch/mcplogview-go/internal/hub/store"
)

var msgSkillsElsewhere = lang.T("The project's settings file (skillsDir) gives another folder for the skills, so MCP clients do not get the skills that are edited here. This can be fixed on the server.", "A projekt beállításfájlja (skillsDir) másik mappát jelöl ki a skilleknek, ezért az MCP-kliensek nem az itt szerkesztett skilleket kapják. Javítani a szerveren lehet.")

func (h *Handler) skillsPage(w http.ResponseWriter, r *http.Request, p store.Project) {
	h.showSkills(w, r, p, http.StatusOK, "")
}

// skillList is the list of the sources that can have a skill, with the source
// of the id selected, or none for "". Those of plugins follow in a group.
func skillList(r *http.Request, p store.Project, set sourceSet, has map[string]bool, given pluginSkills, selected string, picked *pluginSkill) *listView {
	l := newList(r, "/projects/"+p.ID+"/skills", lang.T("Skills", "Skillek"))
	var items []listItem
	var hosts []string
	seen := map[string]bool{}
	for _, e := range set.Entries {
		id := e.Source.ID
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		it := listItem{Name: e.ID, Dot: "off", Note: lang.T("none", "nincs"), URL: l.at("id", id), On: id == selected}
		if has[id] {
			it.Dot, it.Note = "ok", lang.T("yes", "van")
		}
		it.Text = strings.Join([]string{e.ID, e.Source.Label, it.Note}, " ")
		items, hosts = append(items, it), append(hosts, e.Source.Host)
	}
	l.sourceItems(items, hosts)
	g := &listGroup{Name: lang.T("From plugins", "Pluginekből")}
	for _, s := range given.Sources {
		it := listItem{Name: s.ID, Sub: s.Plugin, Dot: "off", Note: lang.T("none", "nincs"), URL: l.at("plugin", s.Plugin, "id", s.ID), On: picked != nil && s.ID == picked.ID && s.Plugin == picked.Plugin}
		if s.Skill {
			it.Dot, it.Note = "ok", lang.T("yes", "van")
		}
		it.Text = strings.Join([]string{s.ID, s.Label, s.Plugin, it.Note}, " ")
		g.Items = append(g.Items, it)
	}
	if len(g.Items) > 0 {
		l.addPluginGroup(g)
	}
	l.done()
	l.Find, l.Empty = lang.T("Filter ", "Szűrés ")+lang.Count(l.Total, "source", "sources", "forrás között"), lang.T("A skill belongs to a source, but there are no sources yet.", "Skillt forráshoz lehet írni, de még nincs forrás.")
	return l
}

// pluginSkills are the sources of the running plugins with the texts that the
// plugins registered for them. They are read only: get_log_skill takes no file
// for such a source.
type pluginSkills struct {
	Sources []pluginSource
	Unsure  bool // the plugins are not known now
	texts   map[string]string
}

// pluginSkill is one of them on its page.
type pluginSkill struct {
	pluginSource
	Text   string
	Cut    bool // it is only the beginning
	Hidden bool // the text of the plugin has characters that do not show
}

func (h *Handler) pluginSkills(p store.Project, set sourceSet) (out pluginSkills) {
	if set.broken != "" {
		return out
	}
	file, err := project.ReadPlugins(set.paths, set.grants)
	if err != nil {
		out.Unsure = true // the file changed a moment ago
		return out
	}
	given, ok := h.offers(p, file.Entries)
	out.Unsure, out.texts = !ok, given.Skills
	for _, root := range given.Roots {
		s := newPluginSource(p, root, given.Skills)
		s.PluginURL = address("/projects/"+p.ID+"/plugins", "", "name", s.Plugin)
		out.Sources = append(out.Sources, s)
	}
	return out
}

func (g pluginSkills) pick(name, id string) *pluginSkill {
	i := slices.IndexFunc(g.Sources, func(s pluginSource) bool { return s.Plugin == name && s.ID == id })
	if i < 0 {
		return nil
	}
	text := g.texts[id]
	all := project.ShowText(text, math.MaxInt)
	return &pluginSkill{pluginSource: g.Sources[i], Text: project.ShowText(all, maxSkillShown), Cut: utf8.RuneCountInString(all) > maxSkillShown, Hidden: project.Hides(text)}
}

func (h *Handler) showSkills(w http.ResponseWriter, r *http.Request, p store.Project, code int, msg string) {
	hd, ok := h.head(w, r, p, "/skills")
	if !ok {
		return
	}
	set, ok := h.sourceSet(w, r, p)
	if !ok {
		return
	}
	d := struct {
		problem
		Head      projectHead
		List      *listView
		Broken    string
		Elsewhere string
		Row       *project.SourceEntry // the selected one
		Text      string               // of its skill
		Digest    string               // of its file; "" when there is none
		Hidden    bool                 // the text has characters that do not show
		Plugin    *pluginSkill         // or this, if a plugin gives it
		Unsure    bool
	}{problem: problem{msg}, Head: hd, Broken: set.broken}
	given := h.pluginSkills(p, set)
	d.Unsure = given.Unsure
	if !project.SkillsInUse(set.paths) {
		d.Elsewhere = msgSkillsElsewhere
	}
	has, err := project.Skills(set.paths)
	if err != nil {
		if msg == "" { // else it is in the log already
			h.d.Log.Error("the skills of the project "+p.ID+" could not be read", project.Detail(err))
		}
		if d.Broken == "" {
			d.Broken = sentence(err)
		}
	}
	title := p.Name + lang.T(": skills", ": skillek")
	id, v := "", values(r)
	if v.Has("plugin") {
		if d.Plugin = given.pick(v.Get("plugin"), v.Get("id")); d.Plugin != nil {
			title = d.Plugin.ID + ", " + title
		} else if code == http.StatusOK && set.broken == "" && !given.Unsure {
			h.notFound(w, r)
			return
		}
	} else if n := set.find(v.Get("id"), ""); n >= 0 {
		d.Row = &set.Entries[n]
		id, title = d.Row.Source.ID, d.Row.ID+", "+title
		if d.Text, d.Digest, err = project.ReadSkill(set.paths, id); err != nil && d.Broken == "" && msg == "" {
			_, d.Broken = h.skillError(p, err)
		}
		d.Hidden = project.Hides(d.Text)
	} else if v.Has("id") && code == http.StatusOK && set.broken == "" {
		h.notFound(w, r)
		return
	}
	d.List = skillList(r, p, set, has, given, id, d.Plugin)
	if d.Row != nil {
		d.List.pick("id", id)
	} else if d.Plugin != nil {
		d.List.pick("plugin", d.Plugin.Plugin, "id", d.Plugin.ID)
	}
	if d.Unsure {
		d.List.Empty = ""
	}
	h.render(w, r, code, "skills.html", title, d)
}

type skillFormPage struct {
	problem
	Head      projectHead
	List      *listView
	Source    project.SourceEntry
	Digest    string // of the skill's file; "" when there is none
	Text      string
	Elsewhere string
}

// skillSource finds the source that a skill is for. It answers the request
// itself when there is none.
func (h *Handler) skillSource(w http.ResponseWriter, r *http.Request, p store.Project, id string) (set sourceSet, e project.SourceEntry, ok bool) {
	if set, ok = h.sourceSet(w, r, p); !ok {
		return set, e, false
	}
	n := set.find(id, "")
	if n < 0 {
		h.notFound(w, r)
		return set, e, false
	}
	return set, set.Entries[n], true
}

func (h *Handler) showSkillForm(w http.ResponseWriter, r *http.Request, p store.Project, set sourceSet, code int, d skillFormPage) {
	hd, ok := h.head(w, r, p, "/skills")
	if !ok {
		return
	}
	if !hd.rights.may(ManageProject) { // the right was lost a moment ago
		h.forbidden(w, r)
		return
	}
	d.Head = hd
	has, _ := project.Skills(set.paths) // the page is about the text
	d.List = skillList(r, p, set, has, h.pluginSkills(p, set), d.Source.Source.ID, nil)
	d.List.pick("id", d.Source.Source.ID)
	if !project.SkillsInUse(set.paths) {
		d.Elsewhere = msgSkillsElsewhere
	}
	h.render(w, r, code, "skill_form.html", p.Name+": skill, "+d.Source.ID, d)
}

func (h *Handler) editSkillPage(w http.ResponseWriter, r *http.Request, p store.Project) {
	set, e, ok := h.skillSource(w, r, p, r.URL.Query().Get("id"))
	if !ok {
		return
	}
	text, digest, err := project.ReadSkill(set.paths, e.Source.ID)
	if err != nil {
		code, msg := h.skillError(p, err)
		h.showSkills(w, r, p, code, msg)
		return
	}
	h.showSkillForm(w, r, p, set, http.StatusOK, skillFormPage{Source: e, Digest: digest, Text: text})
}

// skillError returns the status and text for an error of the package project.
func (h *Handler) skillError(p store.Project, err error) (int, string) {
	switch {
	case errors.Is(err, project.ErrConflict):
		return http.StatusConflict, msgConflict
	case errors.Is(err, project.ErrStorage):
		h.d.Log.Error("the skills of the project "+p.ID+" could not be read or changed", project.Detail(err))
		return http.StatusInternalServerError, sentence(err)
	}
	return http.StatusBadRequest, sentence(err)
}

func (h *Handler) saveSkill(w http.ResponseWriter, r *http.Request, p store.Project) {
	f := r.PostForm
	set, e, ok := h.skillSource(w, r, p, f.Get("id"))
	if !ok {
		return
	}
	size, err := project.SaveSkill(set.paths, e.Source.ID, f.Get("digest"), f.Get("text"))
	if err != nil {
		code, msg := h.skillError(p, err)
		h.showSkillForm(w, r, p, set, code, skillFormPage{problem: problem{msg}, Source: e, Digest: f.Get("digest"), Text: strings.ToValidUTF8(f.Get("text"), "\uFFFD")})
		return
	}
	h.auditSource(r, p, "skill edit", e.ID, fmt.Sprintf("bytes=%d", size), "ok")
	h.refresh(p.ID)
	doneAt(w, r, "/projects/"+p.ID+"/skills", "skill-saved", "id", e.Source.ID)
}

func (h *Handler) deleteSkill(w http.ResponseWriter, r *http.Request, p store.Project) {
	f := r.PostForm
	set, e, ok := h.skillSource(w, r, p, f.Get("id"))
	if !ok {
		return
	}
	list := "/projects/" + p.ID + "/skills"
	if f.Get("confirm") != "yes" {
		h.confirm(w, r, confirmation{
			Title: lang.T("Delete skill", "Skill törlése"), Text: []string{lang.T("Delete the skill of the source ", "Törlöd a(z) ") + e.ID + lang.T("? Its text cannot be restored.", " forrás skilljét? A szövege nem állítható vissza.")},
			Action: r.URL.Path, Button: lang.T("Delete skill", "Skill törlése"), Back: address(list, filterOf(r), "id", e.Source.ID),
			Fields: append(kept(r), field{"digest", f.Get("digest")}, field{"id", e.Source.ID}, field{"confirm", "yes"}),
		})
		return
	}
	if err := project.DeleteSkill(set.paths, e.Source.ID, f.Get("digest")); err != nil {
		code, msg := h.skillError(p, err)
		h.showSkills(w, r, p, code, msg)
		return
	}
	h.auditSource(r, p, "skill delete", e.ID, "", "ok")
	h.refresh(p.ID)
	doneAt(w, r, list, "skill-deleted", "id", e.Source.ID)
}
