package web

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/skromesch/mcplogview-go/internal/config"
	"github.com/skromesch/mcplogview-go/internal/configure"
	"github.com/skromesch/mcplogview-go/internal/hub/lang"
	"github.com/skromesch/mcplogview-go/internal/hub/project"
	"github.com/skromesch/mcplogview-go/internal/hub/store"
)

const (
	keyFolder    = "ssh/keys/" // as identityFile names a key of the project
	maxShortText = 200         // characters of a label
	maxLongText  = 4000        // characters of the other fields
)

var (
	msgPort    = lang.T("The port must be a number from 1 to 65535.", "A port 1 és 65535 közötti szám lehet.")
	msgTakenID = lang.T("Another source already has this ID. Choose a different one.", "Ez az azonosító már egy másik forrásé. Válassz másikat.")
	msgNoEdit  = lang.T("A source in the settings file cannot be read, so the sources cannot be changed here. This can be fixed on the server, in the file mcplogview.json.", "A beállításfájl egyik forrása olvashatatlan, ezért a források itt nem módosíthatók. Javítani a szerveren, a mcplogview.json fájlban lehet.")
)

// formError is an error whose text is for the user.
type formError string

func (e formError) Error() string { return string(e) }

// sentence makes a sentence of an error of the package project.
func sentence(err error) string {
	return lang.Each(err.Error(), func(s string) string {
		r, n := utf8.DecodeRuneInString(s)
		return ended(string(unicode.ToUpper(r)) + s[n:])
	})
}

// auditSource records what the user did with a source of the project.
func (h *Handler) auditSource(r *http.Request, p store.Project, action, source, args, result string) {
	h.audit(store.AuditRow{User: userFrom(r.Context()).ID, Project: p.ID, Action: action, Source: source, Args: args, Result: result})
}

// sourceSet is what the sources of a project are checked with, and the sources
// as they are now. broken tells why the config file cannot be read.
type sourceSet struct {
	project.SourceFile
	paths  project.Paths
	grants store.Grants
	broken string
}

// sourceSet answers the request itself when it fails.
func (h *Handler) sourceSet(w http.ResponseWriter, r *http.Request, p store.Project) (s sourceSet, ok bool) {
	s.paths, s.grants, ok = h.projectRules(w, r, p)
	if !ok {
		return s, false
	}
	var err error
	if s.SourceFile, err = project.ReadSources(s.paths, s.grants); err != nil {
		s.broken = sentence(err)
	}
	return s, true
}

func (h *Handler) projectRules(w http.ResponseWriter, r *http.Request, p store.Project) (project.Paths, store.Grants, bool) {
	paths, err := h.d.Manager.Paths(p.ID)
	var g store.Grants
	if err == nil {
		g, err = h.d.Store.Grants(p.ID)
	}
	if errors.Is(err, store.ErrNotFound) {
		h.notFound(w, r)
		return paths, g, false
	}
	if err != nil {
		h.internal(w, r, "the project's folder or grants could not be read", err)
		return paths, g, false
	}
	return paths, g, true
}

// find returns the place of the source that a form or link names by its id and
// place, or -1. The place tells sources of the same id apart; otherwise the id
// counts, as the list may have changed.
func (s sourceSet) find(id, place string) int {
	if n, err := strconv.Atoi(place); err == nil && n >= 0 && n < len(s.Entries) && s.Entries[n].Source.ID == id {
		return n
	}
	if id == "" {
		return -1
	}
	return slices.IndexFunc(s.Entries, func(e project.SourceEntry) bool { return e.Source.ID == id })
}

type sourceRow struct {
	project.SourceEntry
	N      int
	Type   string
	Target string
}

// Server is where a remote source is, as in a login; "" for one of the hub's
// own server.
func (s sourceRow) Server() string {
	if !s.Source.Remote() {
		return ""
	}
	return remoteLogin(s.Source)
}

// Key is the name of the ssh key as the page of the keys has it.
func (s sourceRow) Key() string { return strings.TrimPrefix(s.Source.IdentityFile, keyFolder) }

// state is how a source is configured. The hub does not watch the sources, so
// it cannot tell whether one can be read.
func (s sourceRow) state() (class, text string) {
	switch {
	case s.Source.Disabled:
		return "off", lang.T("switched off", "kikapcsolva")
	case s.Refused != "":
		return "bad", lang.T("not working", "nem működik")
	}
	return "ok", lang.T("switched on", "bekapcsolva")
}

func (s sourceRow) Class() string { c, _ := s.state(); return c }
func (s sourceRow) State() string { _, t := s.state(); return t }

// longTypeName says in the details what typeName says in a word.
func longTypeName(s config.Source) string {
	switch {
	case s.Type == config.SourceSSH:
		return lang.T("file on a server, over SSH", "fájl egy szerveren, SSH-n át")
	case s.Type == config.SourceDocker && s.Remote():
		return lang.T("Docker container on a server, over SSH", "Docker-konténer egy szerveren, SSH-n át")
	case s.Type == config.SourceDocker:
		return lang.T("Docker container on the hub's server", "Docker-konténer a hub szerverén")
	case s.Type == config.SourceLocal:
		return lang.T("file on the hub's server", "fájl a hub szerverén")
	}
	return lang.T("unknown type", "ismeretlen típus")
}

func (s sourceRow) LongType() string { return longTypeName(s.Source) }

func typeName(t string) string {
	switch t {
	case config.SourceLocal:
		return lang.T("local file", "helyi fájl")
	case config.SourceSSH:
		return "SSH"
	case config.SourceDocker:
		return "Docker"
	}
	return lang.T("unknown", "ismeretlen")
}

// sourceTarget says where a source reads from.
func sourceTarget(s config.Source) string {
	what := s.Path
	if s.Type == config.SourceDocker {
		what = s.Container
	}
	if !s.Remote() {
		return what
	}
	return remoteLogin(s) + " " + what
}

func remoteLogin(s config.Source) string {
	host := s.Host
	if s.Port != 0 && s.Port != 22 {
		if strings.Contains(host, ":") {
			host = "[" + host + "]"
		}
		host += ":" + strconv.Itoa(s.Port)
	}
	return s.User + "@" + host
}

func (h *Handler) sourcesPage(w http.ResponseWriter, r *http.Request, p store.Project) {
	h.showSources(w, r, p, http.StatusOK, "")
}

// sourceKey names the source at n in an address or form.
func sourceKey(id string, n int) []string { return []string{"id", id, "n", strconv.Itoa(n)} }

// sourcesView is the list of the sources of a project, its own and those that
// its plugins give, with what the page says of them.
type sourcesView struct {
	List    *listView
	rows    []sourceRow
	Plugins []pluginSource
	Unsure  bool // what the plugins give is not known now
	Idle    bool // there are plugins, but none gives a source; for admins only
}

// sourceList builds the list with the own source at the place at selected, or
// none if that is negative. A reader gets the sources to use, without
// anything about the others: not how many there are, nor in the filter, nor by
// the hosts in the groups.
func (h *Handler) sourceList(r *http.Request, p store.Project, set sourceSet, rt rights, at int) (v sourcesView) {
	l := newList(r, "/projects/"+p.ID+"/sources", lang.T("Sources", "Források"))
	var items []listItem
	var hosts []string
	for i, e := range set.Entries {
		it := listItem{Name: e.ID, On: i == at}
		if it.Name == "" {
			it.Name = lang.T("(unnamed)", "(névtelen)")
		}
		row, host := sourceRow{SourceEntry: e, N: i, Type: typeName(e.Source.Type), Target: sourceTarget(e.Source)}, ""
		if rt.may(ManageProject) {
			host = e.Source.Host
			if !e.Source.Remote() && e.Source.Type != "" {
				host = lang.T("The hub's server", "A hub szervere")
			}
			it.URL = l.at(sourceKey(e.Source.ID, i)...)
			if it.Dot, it.State = row.state(); it.Dot != "ok" {
				it.Note, it.State = it.State, ""
			}
			it.Text = strings.Join([]string{e.ID, e.Source.Label, e.Source.Description, row.Type, row.Target, row.State(), e.Refused}, " ")
		} else {
			if e.Refused != "" || e.Source.Disabled {
				continue
			}
			s := config.Source{ID: e.Source.ID, Label: e.Source.Label, Description: e.Source.Description}
			row = sourceRow{SourceEntry: project.SourceEntry{ID: e.ID, Source: s}}
			it.URL = l.at("id", s.ID)
			it.Text = strings.Join([]string{e.ID, s.Label, s.Description}, " ")
		}
		items, hosts, v.rows = append(items, it), append(hosts, host), append(v.rows, row)
	}
	l.sourceItems(items, hosts)
	v.List = l
	h.addPluginSources(r, p, set, rt, &v)
	l.done()
	l.Find = lang.T("Filter ", "Szűrés ") + lang.Count(l.Total, "source", "sources", "forrás között")
	if rt.may(ManageProject) && set.Editable {
		l.New, l.NewLabel = address(l.Base+"/new", l.Q), lang.T("New source", "Új forrás")
	}
	switch {
	case set.broken != "":
		l.Empty = lang.T("The list cannot be read now.", "A lista most nem olvasható.")
	case v.Unsure:
	case !rt.may(ManageProject):
		l.Empty = lang.T("No sources are available.", "Nincs elérhető forrás.")
	case v.Idle:
		l.Empty = lang.T("The plugins provide no sources now.", "A pluginek most nem adnak forrást.")
	default:
		l.Empty = lang.T("There are no sources yet.", "Még nincs forrás.")
	}
	return v
}

// addPluginSources adds the sources that the running plugins registered, in a
// group of their own. A reader gets them too, as list_logs has the same.
func (h *Handler) addPluginSources(r *http.Request, p store.Project, set sourceSet, rt rights, v *sourcesView) {
	if set.broken != "" {
		return // whether the plugins are still wanted is not known either
	}
	file, err := project.ReadPlugins(set.paths, set.grants)
	if err != nil {
		v.Unsure = true // the file changed a moment ago
		return
	}
	given, ok := h.offers(p, file.Entries)
	v.Unsure = !ok
	g := &listGroup{Name: lang.T("From plugins", "Pluginekből")}
	for _, root := range given.Roots {
		s := newPluginSource(p, root, given.Skills)
		it := listItem{Name: s.ID, Sub: s.Plugin, URL: v.List.at("plugin", s.Plugin, "id", s.ID),
			Text: strings.Join([]string{s.ID, s.Label, s.Description, s.Hint, s.Plugin}, " ")}
		if rt.may(ManageProject) {
			it.Dot, it.State = "ok", lang.T("its plugin is running", "a pluginje fut")
			s.PluginURL = address("/projects/"+p.ID+"/plugins", "", "name", s.Plugin)
		}
		v.Plugins, g.Items = append(v.Plugins, s), append(g.Items, it)
	}
	v.Idle = rt.may(ManageProject) && ok && len(file.Entries) > 0 && len(given.Roots) == 0
	if len(g.Items) == 0 {
		return
	}
	v.List.addPluginGroup(g)
}

// addPluginGroup adds the group of the sources from plugins after the others,
// which then need a name, too.
func (l *listView) addPluginGroup(g *listGroup) {
	if len(l.Groups) == 1 && l.Groups[0].Name == "" {
		l.Groups[0].Name = lang.T("Own sources", "Saját források")
	}
	l.Groups = append(l.Groups, g)
}

// pickPlugin selects the source with the id that the plugin gives, or returns
// nil.
func (v *sourcesView) pickPlugin(name, id string) *pluginSource {
	i := slices.IndexFunc(v.Plugins, func(s pluginSource) bool { return s.Plugin == name && s.ID == id })
	if i < 0 {
		return nil
	}
	v.List.Groups[len(v.List.Groups)-1].Items[i].On = true
	v.List.pick("plugin", name, "id", id)
	return &v.Plugins[i]
}

func (h *Handler) showSources(w http.ResponseWriter, r *http.Request, p store.Project, code int, msg string) {
	hd, ok := h.head(w, r, p, "/sources")
	if !ok {
		return
	}
	set, ok := h.sourceSet(w, r, p)
	if !ok {
		return
	}
	d := struct {
		problem
		sourcesView
		Head        projectHead
		Digest      string
		Broken      string
		Editable    bool
		Row         *sourceRow    // the selected one
		Plugin      *pluginSource // or this, if a plugin gives it
		Own         int           // sources that are not of plugins; the next three by state
		On, Off, No int
	}{problem: problem{msg}, Head: hd}
	admin := hd.rights.may(ManageProject)
	at, v := -1, values(r)
	asked := v.Has("id") || v.Has("n") || v.Has("plugin")
	if asked && !v.Has("plugin") {
		place := v.Get("n")
		if !admin {
			place = "" // it would count the hidden sources
		}
		at = set.find(v.Get("id"), place)
	}
	d.sourcesView = h.sourceList(r, p, set, hd.rights, at)
	rows := d.rows
	d.Own = len(rows)
	if v.Has("plugin") {
		d.Plugin = d.pickPlugin(v.Get("plugin"), v.Get("id"))
	}
	for i := range rows {
		// A reader's rows have no place, but each id once: of two sources with
		// one id only the first is in use.
		if at >= 0 && (admin && rows[i].N == at || !admin && rows[i].Source.ID == set.Entries[at].Source.ID) {
			d.Row = &rows[i]
		}
		switch rows[i].Class() {
		case "ok":
			d.On++
		case "off":
			d.Off++
		default:
			d.No++
		}
	}
	if d.Row != nil && admin {
		d.List.pick(sourceKey(d.Row.Source.ID, at)...)
	} else if d.Row != nil {
		d.List.pick("id", d.Row.Source.ID)
	} else if asked && d.Plugin == nil && code == http.StatusOK && set.broken == "" && !(v.Has("plugin") && d.Unsure) {
		h.notFound(w, r)
		return
	}
	title := p.Name + lang.T(": sources", ": források")
	if d.Row != nil {
		title = d.Row.ID + ", " + title
	} else if d.Plugin != nil {
		title = d.Plugin.ID + ", " + title
	}
	if !admin {
		if set.broken != "" {
			d.Broken = lang.T("The list of the sources cannot be read now. Tell the administrator of the project.", "A források listája most nem olvasható. Szólj a projekt adminjának.")
		}
		h.render(w, r, code, "sources_reader.html", title, d)
		return
	}
	d.Digest, d.Editable, d.Broken = set.Digest, set.Editable, set.broken
	if d.Broken == "" && !d.Editable {
		d.Broken = msgNoEdit
	}
	h.render(w, r, code, "sources.html", title, d)
}

// sourceForm has the fields of a source as the form shows them.
type sourceForm struct {
	Type, ID, Label, Description, Hint, Path, Container, Host, Port, User, IdentityFile string
}

func formOf(s config.Source) sourceForm {
	f := sourceForm{s.Type, s.ID, s.Label, s.Description, s.Hint, s.Path, s.Container, s.Host, "", s.User, s.IdentityFile}
	if s.Port != 0 {
		f.Port = strconv.Itoa(s.Port)
	}
	return f
}

func sentForm(v url.Values) sourceForm {
	return sourceForm{v.Get("type"), v.Get("id"), v.Get("label"), v.Get("description"), v.Get("hint"), v.Get("path"), v.Get("container"), v.Get("host"), v.Get("port"), v.Get("user"), v.Get("identityFile")}
}

// apply puts the values of the form into old, which keeps what the form does
// not know. msg is the reason of a refusal. The rules are not checked here.
func (f sourceForm) apply(old config.Source) (s config.Source, msg string) {
	s = old
	set := func(to *string, v, name string, max int, multiline bool) {
		if multiline {
			v = strings.ReplaceAll(v, "\r\n", "\n") // as browsers send it
		}
		if v == *to {
			return
		}
		v = strings.TrimSpace(v)
		switch bad := func(r rune) bool { return unicode.IsControl(r) && !(multiline && (r == '\n' || r == '\t')) }; {
		case msg != "":
		case !utf8.ValidString(v) || strings.ContainsFunc(v, bad):
			msg = lang.T("This field has an invalid character: ", "Ebben a mezőben érvénytelen karakter van: ") + name + "."
		case utf8.RuneCountInString(v) > max:
			msg = fmt.Sprintf(lang.T("This field is too long; it can have at most %[1]d characters: %[2]s.", "Ez a mező túl hosszú, legfeljebb %[1]d karakter lehet: %[2]s."), max, name)
		}
		*to = v
	}
	set(&s.ID, f.ID, lang.T("ID", "azonosító"), maxShortText, false)
	set(&s.Label, f.Label, lang.T("label", "megnevezés"), maxShortText, false)
	set(&s.Description, f.Description, lang.T("description", "leírás"), maxLongText, true)
	set(&s.Hint, f.Hint, lang.T("hint", "tipp"), maxLongText, true)
	set(&s.Path, f.Path, lang.T("path", "útvonal"), maxLongText, false)
	set(&s.Container, f.Container, lang.T("container", "konténer"), maxShortText, false)
	set(&s.Host, f.Host, lang.T("host", "hoszt"), maxShortText*2, false)
	set(&s.User, f.User, lang.T("user name", "felhasználónév"), maxShortText, false)
	set(&s.IdentityFile, f.IdentityFile, lang.T("SSH key", "SSH kulcs"), maxLongText, false)
	s.Type, s.Port = f.Type, 0
	if s.Type != config.SourceLocal {
		var ok bool
		if s.Port, ok = formPort(f.Port); !ok && msg == "" {
			msg = msgPort
		}
	}
	if s.Type == "" {
		s.Type = "?" // an empty one would be read as local
	}
	return s, msg
}

// formPort reads the port of a form; without one it is 0.
func formPort(v string) (port int, ok bool) {
	if v = strings.TrimSpace(v); v == "" {
		return 0, true
	}
	n, err := strconv.Atoi(v)
	return n, err == nil && n >= 1 && n <= 65535
}

type keyChoice struct {
	Value, Text string
	Selected    bool
}

// keyChoices offers the project's keys. A value that is none of them stays
// what it is.
func keyChoices(paths project.Paths, now string) ([]keyChoice, error) {
	out := []keyChoice{{"", lang.T("– choose –", "– válassz –"), now == ""}}
	keys, err := project.Keys(paths)
	found := now == ""
	for _, k := range keys {
		if k.Type == "" {
			continue
		}
		c := keyChoice{keyFolder + k.Name, k.Name, keyFolder+k.Name == now}
		found = found || c.Selected
		out = append(out, c)
	}
	if !found {
		out = append(out, keyChoice{now, now + lang.T(" (the present value; the list has no such key)", " (a mostani érték, a listában nincs ilyen kulcs)"), true})
	}
	return out, err
}

// sourceFormPage is the form for a new source, or for the source Old at N.
type sourceFormPage struct {
	problem
	Head       projectHead
	List       *listView
	Cancel     string // address of the page before
	Title      string
	Action     string
	Edit       bool
	Old        string
	N          string
	Digest     string
	Form       sourceForm
	Keys       []keyChoice
	Roots      []string
	Containers []string
}

func (h *Handler) showSourceForm(w http.ResponseWriter, r *http.Request, p store.Project, set sourceSet, code int, d sourceFormPage) {
	hd, ok := h.head(w, r, p, "/sources")
	if !ok {
		return
	}
	d.Head, d.Roots, d.Containers = hd, set.grants.Roots, set.grants.Containers
	at := -1
	if d.Edit {
		at = set.find(d.Old, d.N)
	}
	d.List = h.sourceList(r, p, set, hd.rights, at).List
	d.List.pick()
	d.List.New = "" // this is the page for it, or one with changes to lose
	d.Title, d.Action, d.Cancel = lang.T("New source", "Új forrás"), "/projects/"+p.ID+"/sources", d.List.Back()
	if d.Edit {
		d.Title, d.Action = lang.T("Edit source", "Forrás szerkesztése"), d.Action+"/edit"
		if at >= 0 {
			d.Cancel = d.List.at(sourceKey(set.Entries[at].Source.ID, at)...)
		}
	}
	var err error
	if d.Keys, err = keyChoices(set.paths, d.Form.IdentityFile); err != nil && d.text == "" {
		d.text = sentence(err)
	}
	h.render(w, r, code, "source_form.html", p.Name+": "+strings.ToLower(d.Title), d)
}

// editable is sourceSet for a page that is about to change the file.
func (h *Handler) editable(w http.ResponseWriter, r *http.Request, p store.Project) (sourceSet, bool) {
	set, ok := h.sourceSet(w, r, p)
	if ok && !set.Editable {
		h.showSources(w, r, p, http.StatusConflict, lang.T("The sources cannot be changed now.", "A források most nem módosíthatók."))
		return set, false
	}
	return set, ok
}

func (h *Handler) newSourcePage(w http.ResponseWriter, r *http.Request, p store.Project) {
	if set, ok := h.editable(w, r, p); ok {
		h.showSourceForm(w, r, p, set, http.StatusOK, sourceFormPage{Digest: set.Digest, Form: sourceForm{Type: config.SourceSSH}})
	}
}

// chosen finds the source that the address names.
func (h *Handler) chosen(w http.ResponseWriter, r *http.Request, p store.Project) (set sourceSet, n int, ok bool) {
	if set, ok = h.editable(w, r, p); !ok {
		return set, -1, false
	}
	q := r.URL.Query()
	if n = set.find(q.Get("id"), q.Get("n")); n < 0 {
		h.notFound(w, r)
		return set, n, false
	}
	return set, n, true
}

func (h *Handler) editSourcePage(w http.ResponseWriter, r *http.Request, p store.Project) {
	if set, n, ok := h.chosen(w, r, p); ok {
		s := set.Entries[n].Source
		h.showSourceForm(w, r, p, set, http.StatusOK, sourceFormPage{Edit: true, Old: s.ID, N: strconv.Itoa(n), Digest: set.Digest, Form: formOf(s)})
	}
}

// copySourcePage is the form for a new source with the values of another one.
func (h *Handler) copySourcePage(w http.ResponseWriter, r *http.Request, p store.Project) {
	if set, n, ok := h.chosen(w, r, p); ok {
		f := formOf(set.Entries[n].Source)
		f.ID = ""
		h.showSourceForm(w, r, p, set, http.StatusOK, sourceFormPage{Digest: set.Digest, Form: f})
	}
}

// editFile changes the config file if it is still the one with the digest; now
// is that of the file that was read. A failure goes to refuse. Errors of fn must
// be formErrors.
func (h *Handler) editFile(paths project.Paths, now, digest string, fn func(*configure.File) error, refuse func(int, string)) bool {
	err := error(project.ErrConflict)
	if now == digest {
		err = project.Edit(paths, digest, fn)
	}
	var why formError
	switch {
	case err == nil:
		return true
	case errors.Is(err, project.ErrConflict):
		refuse(http.StatusConflict, msgConflict)
	case errors.As(err, &why):
		refuse(http.StatusBadRequest, string(why))
	default:
		h.d.Log.Error("a project's config file could not be saved", project.Detail(err))
		refuse(http.StatusInternalServerError, sentence(err))
	}
	return false
}

func (h *Handler) createSource(w http.ResponseWriter, r *http.Request, p store.Project) {
	h.saveSource(w, r, p, false)
}

func (h *Handler) editSource(w http.ResponseWriter, r *http.Request, p store.Project) {
	h.saveSource(w, r, p, true)
}

func (h *Handler) saveSource(w http.ResponseWriter, r *http.Request, p store.Project, edit bool) {
	set, ok := h.sourceSet(w, r, p)
	if !ok {
		return
	}
	v := r.PostForm
	page := sourceFormPage{Edit: edit, Old: v.Get("old"), N: v.Get("n"), Digest: v.Get("digest"), Form: sentForm(v)}
	refuse := func(code int, msg string) {
		page.problem = problem{msg}
		h.showSourceForm(w, r, p, set, code, page)
	}
	if set.Digest != page.Digest {
		refuse(http.StatusConflict, msgConflict)
		return
	}
	var old config.Source
	n := len(set.Entries)
	if edit {
		if n = set.find(page.Old, page.N); n < 0 {
			h.notFound(w, r)
			return
		}
		old = set.Entries[n].Source
	}
	s, msg := page.Form.apply(old)
	if msg == "" {
		// s is saved as it was entered; what runs is made at each load.
		if _, err := project.CheckSource(set.paths, set.grants, s); err != nil {
			msg = err.Error()
		}
	}
	if msg == "" {
		msg = h.idOfPlugin(p, set, s.ID)
	}
	if msg != "" {
		refuse(http.StatusBadRequest, msg)
		return
	}
	if !h.editFile(set.paths, set.Digest, page.Digest, func(f *configure.File) error { return putSource(f, n, s) }, refuse) {
		return
	}
	s = configure.Normalize(s)
	if edit {
		args := "type=" + s.Type
		if s.ID != old.ID {
			args += fmt.Sprintf(" from=%q to=%q", old.ID, s.ID)
		}
		h.auditSource(r, p, "source edit", s.ID, args+" changed="+strings.Join(changedFields(old, s), ","), "ok")
	} else {
		h.auditSource(r, p, "source add", s.ID, "type="+s.Type, "ok")
	}
	h.refresh(p.ID)
	what := "source-added"
	if edit {
		what = "saved"
	}
	doneAt(w, r, "/projects/"+p.ID+"/sources", what, sourceKey(s.ID, n)...)
}

// idOfPlugin tells why an own source cannot have the id: the plugin that gives
// a source of that id would not load any more, even if the own one is off. It
// is "" for a free id, and while the project loads, as nobody knows then.
func (h *Handler) idOfPlugin(p store.Project, set sourceSet, id string) string {
	file, err := project.ReadPlugins(set.paths, set.grants)
	if err != nil {
		return "" // the file changed a moment ago, so it will not be saved
	}
	given, _ := h.offers(p, file.Entries)
	for _, root := range given.Roots {
		if root.ID == id {
			return lang.T("A source of a plugin uses this ID: ", "Ezt az azonosítót egy plugin forrása használja: ") + root.Plugin + lang.T(". Choose another one, or the plugin would stop.", ". Válassz másikat, különben a plugin leállna.")
		}
	}
	return ""
}

// putSource replaces the source at n, or adds one when n is the end.
func putSource(f *configure.File, n int, s config.Source) error {
	for i, o := range f.Sources {
		// The first of several sources with one id is in effect, so it may
		// keep the id.
		if i != n && o.ID == s.ID && (i < n || f.Sources[n].ID != s.ID) {
			return formError(msgTakenID)
		}
	}
	var err error
	switch {
	case n >= len(f.Sources):
		err = f.Add(s)
	case f.Find(f.Sources[n].ID) == n:
		err = f.Update(f.Sources[n].ID, s)
	default: // a later one of the same id, out of reach for Update
		f.Sources[n] = configure.Normalize(s)
	}
	if err != nil {
		return formError(lang.T("The settings of the source are invalid.", "A forrás beállítása érvénytelen."))
	}
	return nil
}

// changedFields names the fields for the audit log, without their values.
func changedFields(a, b config.Source) (out []string) {
	for _, f := range []struct {
		name string
		same bool
	}{
		{"type", a.Type == b.Type}, {"id", a.ID == b.ID}, {"label", a.Label == b.Label}, {"description", a.Description == b.Description},
		{"hint", a.Hint == b.Hint}, {"path", a.Path == b.Path}, {"container", a.Container == b.Container}, {"host", a.Host == b.Host},
		{"port", a.Port == b.Port}, {"user", a.User == b.User}, {"identityFile", a.IdentityFile == b.IdentityFile},
	} {
		if !f.same {
			out = append(out, f.name)
		}
	}
	return out
}

// changeSource is the part that switching and deleting share: fn gets the
// source that the form names. It returns nil when it answered the request.
func (h *Handler) changeSource(w http.ResponseWriter, r *http.Request, p store.Project, check func(sourceSet, project.SourceEntry) bool, fn func(f *configure.File, n int)) *project.SourceEntry {
	set, ok := h.sourceSet(w, r, p)
	if !ok {
		return nil
	}
	refuse := func(code int, msg string) { h.showSources(w, r, p, code, msg) }
	digest := r.PostForm.Get("digest")
	if set.Digest != digest {
		refuse(http.StatusConflict, msgConflict)
		return nil
	}
	n := set.find(r.PostForm.Get("id"), r.PostForm.Get("n"))
	if n < 0 {
		h.notFound(w, r)
		return nil
	}
	e := set.Entries[n]
	if !check(set, e) || !h.editFile(set.paths, set.Digest, digest, func(f *configure.File) error { fn(f, n); return nil }, refuse) {
		return nil
	}
	return &e
}

func (h *Handler) switchSource(w http.ResponseWriter, r *http.Request, p store.Project) {
	v := r.PostForm.Get("value")
	if v != "0" && v != "1" {
		h.errorPage(w, r, http.StatusBadRequest, lang.T("The submitted form is invalid.", "A beküldött űrlap hibás."))
		return
	}
	off := v == "1"
	e := h.changeSource(w, r, p, func(set sourceSet, e project.SourceEntry) bool {
		msg := e.Refused
		if msg == "" {
			msg = h.idOfPlugin(p, set, e.ID)
		}
		if off || msg == "" {
			return true
		}
		h.showSources(w, r, p, http.StatusBadRequest, lang.T("This source cannot be switched on like this. ", "Ez a forrás így nem kapcsolható be. ")+msg)
		return false
	}, func(f *configure.File, n int) { f.Sources[n].Disabled = off })
	if e == nil {
		return
	}
	action, what := "source enable", "source-enabled"
	if off {
		action, what = "source disable", "source-disabled"
	}
	h.auditSource(r, p, action, e.ID, "", "ok")
	h.refresh(p.ID)
	doneAt(w, r, "/projects/"+p.ID+"/sources", what, "id", r.PostForm.Get("id"), "n", r.PostForm.Get("n"))
}

func (h *Handler) deleteSource(w http.ResponseWriter, r *http.Request, p store.Project) {
	list := "/projects/" + p.ID + "/sources"
	f := r.PostForm
	e := h.changeSource(w, r, p, func(_ sourceSet, e project.SourceEntry) bool {
		if f.Get("confirm") == "yes" {
			return true
		}
		back := list
		if len(kept(r)) > 0 {
			back = address(list, filterOf(r), "id", f.Get("id"), "n", f.Get("n"))
		}
		h.confirm(w, r, confirmation{
			Title:  lang.T("Delete source", "Forrás törlése"),
			Text:   []string{lang.T("Delete this source: ", "Törlöd ezt a forrást: ") + e.ID + " (" + e.Source.Label + lang.T(")? This does not touch the log file; only the settings are lost. If you only want to pause it, switch it off.", ")? A logfájlhoz nem nyúl, csak a beállítás vész el. Ha csak szüneteltetni akarod, kapcsold ki.")},
			Action: r.URL.Path, Button: lang.T("Delete source", "Forrás törlése"), Back: back,
			Fields: append(kept(r), field{"digest", f.Get("digest")}, field{"id", f.Get("id")}, field{"n", f.Get("n")}, field{"confirm", "yes"}),
		})
		return false
	}, func(f *configure.File, n int) {
		if id := f.Sources[n].ID; f.Find(id) == n && !slices.ContainsFunc(f.Sources[n+1:], func(s config.Source) bool { return s.ID == id }) {
			_ = f.Remove(id) // it is there
			return
		}
		f.Sources = slices.Delete(f.Sources, n, n+1)
	})
	if e == nil {
		return
	}
	h.auditSource(r, p, "source delete", e.ID, "type="+e.Source.Type, "ok")
	h.refresh(p.ID)
	doneAt(w, r, list, "source-deleted")
}
