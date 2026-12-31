package web

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/url"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/skromesch/mcplogview-go/internal/config"
	"github.com/skromesch/mcplogview-go/internal/hub/lang"
	"github.com/skromesch/mcplogview-go/internal/hub/project"
	"github.com/skromesch/mcplogview-go/internal/hub/store"
	"github.com/skromesch/mcplogview-go/internal/logs"
)

// A check and the listing of a folder make the hub connect to a host that a
// project admin chose. The host is not trusted, and neither is what it sends.
const (
	remoteWait    = 20 * time.Second
	maxRemote     = 2    // such requests of one user at the same time
	maxListing    = 1000 // names shown of a folder
	maxShortError = 300  // characters
)

var msgBusy = lang.T("You can run at most 2 checks or folder listings at a time. Wait until one of them ends, then try again.", "Egyszerre legfeljebb 2 ellenőrzésed vagy mappalistázásod futhat. Várd meg, amíg az egyik véget ér, és próbáld újra.")

// runLimit bounds what each user or project has running; nobody waits.
type runLimit struct {
	max     int
	mu      sync.Mutex
	running map[string]int
}

func (l *runLimit) enter(who string) (leave func(), ok bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.running[who] >= l.max {
		return nil, false
	}
	if l.running == nil {
		l.running = map[string]int{}
	}
	l.running[who]++
	return func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		if l.running[who]--; l.running[who] == 0 {
			delete(l.running, who)
		}
	}, true
}

// contact gives the request a place and a time limit for asking a host.
func (h *Handler) contact(r *http.Request) (ctx context.Context, leave func(), ok bool) {
	free, ok := h.remote.enter(userFrom(r.Context()).ID)
	if !ok {
		return nil, nil, false
	}
	ctx, cancel := context.WithTimeout(r.Context(), h.remoteWait)
	return ctx, func() { cancel(); free() }, true
}

// checkResult is the page after the check of a source, or after a question about
// the key of a plugin's host. With State "unknown", "changed" or "trusted" the
// host was not used, only asked for its key; "trusted" is for plugins only.
type checkResult struct {
	problem
	Head        projectHead
	List        *listView
	N           int                 // place of the source or plugin
	Entry       project.SourceEntry // of a source
	Plugin      string              // name of the plugin; "" for a source
	Base        string              // address of the page with the sources or plugins
	Again       []field             // names the source or the plugin's host in a form
	Target      string
	Host        string // as in the source
	Port        int
	State       string // ok, bad, unknown, changed or trusted
	Msg, Detail string // for bad
	Key         *project.HostKey
	Old         []project.HostKey // trusted until now
	Trusted     bool              // the key was accepted by this request
	Kept        []project.HostKey // of Old, those that are still trusted
}

func (c *checkResult) fail(msg, detail string) { c.State, c.Msg, c.Detail = "bad", msg, detail }

func newCheck(e project.SourceEntry, n int) *checkResult {
	c := &checkResult{Entry: e, N: n, Host: e.Checked.Host, Port: e.Checked.Port, Again: []field{{"id", e.Source.ID}, {"n", strconv.Itoa(n)}}}
	if c.Port == 0 {
		c.Port = 22
	}
	if e.Refused == "" {
		c.Target = sourceTarget(e.Source)
	}
	return c
}

func (c *checkResult) tab() string {
	if c.Plugin != "" {
		return "/plugins"
	}
	return "/sources"
}

// Trust is what the form sends that accepts the key.
func (c *checkResult) Trust() []field {
	f := slices.Clone(c.Again)
	if c.Plugin == "" {
		f = append(f, field{"host", c.Host}, field{"port", strconv.Itoa(c.Port)})
	}
	return append(f, field{"type", c.Key.Type}, field{"fingerprint", c.Key.Fingerprint})
}

// Item is the address of the page of the source or plugin.
func (c *checkResult) Item() string {
	if c.Plugin != "" {
		return c.List.at(pluginKey(c.Plugin, c.N)...)
	}
	return c.List.at(sourceKey(c.Entry.Source.ID, c.N)...)
}

// auditHost records what the user did with the host of c.
func (h *Handler) auditHost(r *http.Request, p store.Project, c *checkResult, action, args, result string) {
	if c.Plugin != "" {
		h.auditPlugin(r, p, action, c.Plugin, " "+args, result)
		return
	}
	h.auditSource(r, p, action, c.Entry.ID, args, result)
}

func (h *Handler) showCheck(w http.ResponseWriter, r *http.Request, p store.Project, code int, c *checkResult) {
	hd, ok := h.head(w, r, p, c.tab())
	if !ok {
		return
	}
	c.Head, c.Base = hd, "/projects/"+p.ID+c.tab()
	if c.Plugin != "" {
		set, ok := h.pluginSet(w, r, p)
		if !ok {
			return
		}
		c.List = pluginList(r, p, h.pluginRows(p, set), c.N)
		c.List.pick(pluginKey(c.Plugin, c.N)...)
	} else {
		set, ok := h.sourceSet(w, r, p)
		if !ok {
			return
		}
		c.List = h.sourceList(r, p, set, hd.rights, c.N).List
		c.List.pick(sourceKey(c.Entry.Source.ID, c.N)...)
	}
	h.render(w, r, code, "check.html", p.Name+lang.T(": check", ": ellenőrzés"), c)
}

func (h *Handler) checkSource(w http.ResponseWriter, r *http.Request, p store.Project) {
	set, ok := h.sourceSet(w, r, p)
	if !ok {
		return
	}
	n := set.find(r.PostForm.Get("id"), r.PostForm.Get("n"))
	if n < 0 {
		h.notFound(w, r)
		return
	}
	c := newCheck(set.Entries[n], n)
	if c.Entry.Refused != "" {
		c.fail(c.Entry.Refused, "")
		h.auditSource(r, p, "source check", c.Entry.ID, "", "refused")
		h.showCheck(w, r, p, http.StatusOK, c)
		return
	}
	ctx, leave, ok := h.contact(r)
	if !ok {
		h.showSources(w, r, p, http.StatusTooManyRequests, msgBusy)
		return
	}
	defer leave()
	if c.Entry.Checked.Remote() {
		h.askKey(ctx, r, p, set.paths, c)
		if !h.stillManages(w, r, p) {
			return
		}
	}
	if c.State == "" {
		h.probe(ctx, r, p, c)
	}
	h.showCheck(w, r, p, http.StatusOK, c)
}

func keyArgs(k project.HostKey) string {
	return fmt.Sprintf("host=%s port=%d type=%s fingerprint=%s", k.Host, k.Port, k.Type, k.Fingerprint)
}

// askKey asks the host for its key and compares it with the trusted ones. The
// State stays empty only when the key is trusted.
func (h *Handler) askKey(ctx context.Context, r *http.Request, p store.Project, paths project.Paths, c *checkResult) {
	row := func(args, result string) { h.auditHost(r, p, c, "host key fetch", args, result) }
	k, err := project.FetchHostKey(ctx, c.Host, c.Port)
	if err != nil {
		row(fmt.Sprintf("host=%s port=%d", c.Host, c.Port), "error")
		if errors.Is(err, context.DeadlineExceeded) {
			c.fail(lang.T("The server did not answer in time.", "A szerver nem válaszolt időben."), "")
		} else {
			c.fail(sentence(err), "")
		}
		return
	}
	c.Key = &k
	known, changed, err := project.HostKeyKnown(paths, k)
	var trusted project.KnownHosts
	if err == nil {
		trusted, err = project.ReadKnownHosts(paths)
	}
	switch {
	case err != nil:
		row(keyArgs(k), "error")
		c.fail(sentence(err), "")
	case known:
		row(keyArgs(k), "known")
	case changed:
		row(keyArgs(k), "changed")
		c.State, c.Old = "changed", trusted.Keys(k.Host, k.Port)
	default:
		row(keyArgs(k), "unknown")
		c.State = "unknown"
	}
}

func (h *Handler) stillManages(w http.ResponseWriter, r *http.Request, p store.Project) bool {
	return h.stillMay(w, r, p, ManageProject)
}

// stillMay reads the session and the rights again after a host has taken
// its time to answer. It answers the request itself when they are gone.
func (h *Handler) stillMay(w http.ResponseWriter, r *http.Request, p store.Project, a Action) bool {
	l, err := h.session(r)
	if errors.Is(err, store.ErrNotFound) {
		h.errorPage(w, r, http.StatusUnauthorized, msgSessionOver)
		return false
	}
	var rt rights
	if err == nil {
		_, rt, err = h.projectRights(l.user, p.ID)
	}
	return h.allowed(w, r, a, rt, err)
}

func (h *Handler) probe(ctx context.Context, r *http.Request, p store.Project, c *checkResult) {
	err := logs.ProbeContext(ctx, c.Entry.Checked)
	if err == nil {
		c.State = "ok"
		h.auditSource(r, p, "source check", c.Entry.ID, "", "ok")
		return
	}
	c.fail(h.explain(ctx, err, c.Entry.Checked))
	h.auditSource(r, p, "source check", c.Entry.ID, "", "error")
}

// trustHost accepts the key of a source's host. The key is asked for again, so
// that only the one the user saw is trusted, and one that replaces another
// needs a second confirmation.
func (h *Handler) trustHost(w http.ResponseWriter, r *http.Request, p store.Project) {
	f := r.PostForm
	set, ok := h.sourceSet(w, r, p)
	if !ok {
		return
	}
	n := set.find(f.Get("id"), f.Get("n"))
	if n < 0 {
		h.notFound(w, r)
		return
	}
	c := newCheck(set.Entries[n], n)
	if c.Entry.Refused != "" || !c.Entry.Checked.Remote() || f.Get("host") != c.Host || f.Get("port") != strconv.Itoa(c.Port) {
		h.showSources(w, r, p, http.StatusConflict, lang.T("The source has changed in the meantime. Check it again.", "A forrás közben megváltozott. Ellenőrizd újra."))
		return
	}
	ctx, leave, ok := h.contact(r)
	if !ok {
		h.showSources(w, r, p, http.StatusTooManyRequests, msgBusy)
		return
	}
	defer leave()
	if h.acceptKey(ctx, w, r, p, set.paths, c) {
		h.probe(ctx, r, p, c)
		h.showCheck(w, r, p, http.StatusOK, c)
	}
}

// acceptKey asks the host for its key and trusts it if it is the one that the
// form names. It answers the request itself when it returns false.
func (h *Handler) acceptKey(ctx context.Context, w http.ResponseWriter, r *http.Request, p store.Project, paths project.Paths, c *checkResult) bool {
	f := r.PostForm
	h.askKey(ctx, r, p, paths, c)
	if !h.stillManages(w, r, p) {
		return false
	}
	if c.State == "bad" {
		h.showCheck(w, r, p, http.StatusOK, c)
		return false
	}
	if c.Key.Type != f.Get("type") || c.Key.Fingerprint != f.Get("fingerprint") {
		c.problem = problem{lang.T("The server now shows a different key from the one you approved, so nothing has changed.", "A szerver most más kulcsot mutat, mint amelyet jóváhagytál, ezért semmi sem változott.")}
		h.showCheck(w, r, p, http.StatusConflict, c)
		return false
	}
	if c.State == "changed" && f.Get("changed") != "yes" {
		h.confirmChangedKey(w, r, p, c)
		return false
	}
	if c.State != "" {
		if err := project.TrustHostKey(paths, *c.Key); err != nil {
			h.auditHost(r, p, c, "host key trust", keyArgs(*c.Key), "error")
			c.fail(sentence(err), "")
			h.showCheck(w, r, p, http.StatusOK, c)
			return false
		}
		c.Trusted = true
		// A line with a pattern stays in the file, and its key with it.
		now, err := project.ReadKnownHosts(paths)
		args := keyArgs(*c.Key)
		for _, k := range c.Old {
			switch {
			case err != nil:
				args += " unverified=" + k.Fingerprint
			case slices.ContainsFunc(now.Keys(c.Host, c.Port), func(o project.HostKey) bool { return o.Line == k.Line }):
				args += " kept=" + k.Fingerprint
				c.Kept = append(c.Kept, k)
			default:
				args += " replaced=" + k.Fingerprint
			}
		}
		h.auditHost(r, p, c, "host key trust", args, "ok")
		h.refresh(p.ID)
		if err != nil {
			h.d.Log.Error("the host keys could not be read again", err)
			c.fail(sentence(err), "")
			h.showCheck(w, r, p, http.StatusOK, c)
			return false
		}
	}
	return true
}

func (h *Handler) confirmChangedKey(w http.ResponseWriter, r *http.Request, p store.Project, c *checkResult) {
	text := []string{fmt.Sprintf(lang.T("The key of the server %[1]s (port %[2]d) is not the one you trusted so far. Accept it only if the operator of the server has confirmed the new fingerprint. Otherwise somebody else's machine may be answering in its name.", "A(z) %[1]s szerver (%[2]d. port) kulcsa nem az, amelyben eddig megbíztál. Csak akkor fogadd el, ha a szerver üzemeltetője megerősítette az új ujjlenyomatot. Különben lehet, hogy valaki más gépe válaszol a nevében."), c.Host, c.Port)}
	for _, k := range c.Old {
		text = append(text, lang.T("Key so far: ", "Eddigi kulcs: ")+k.Type+" "+k.Fingerprint)
	}
	text = append(text, lang.T("New key: ", "Új kulcs: ")+c.Key.Type+" "+c.Key.Fingerprint)
	h.confirm(w, r, confirmation{
		Title: lang.T("Accept a changed key", "Megváltozott kulcs elfogadása"), Text: text, Action: r.URL.Path,
		Button: lang.T("Accept the new key in place of the old one", "Elfogadom az új kulcsot a régi helyett"), Back: "/projects/" + p.ID + c.tab(),
		Fields: append(c.Trust(), field{"changed", "yes"}),
	})
}

// explain turns an error of the package logs into a text for the project's
// admin. detail is what the host of the source itself said.
func (h *Handler) explain(ctx context.Context, err error, src config.Source) (msg, detail string) {
	var noFile *logs.RemoteFileNotFoundError
	var folder *logs.IsFolderError
	var noContainer *logs.ContainerNotFoundError
	var docker *logs.DockerError
	switch {
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		return lang.T("The server did not answer in time.", "A szerver nem válaszolt időben."), ""
	case errors.Is(err, exec.ErrNotFound):
		return lang.T("A program needed for this is missing on the hub's server. Tell a system administrator.", "A hub szerverén hiányzik az ehhez szükséges program. Szólj egy rendszeradminnak."), ""
	case errors.Is(err, logs.ErrOutputTooLarge):
		return lang.T("The server sent too much data.", "A szerver túl sok adatot küldött."), ""
	case errors.As(err, &noFile):
		return lang.T("The file does not exist or cannot be read on the server.", "A fájl nem létezik vagy nem olvasható a szerveren."), ""
	case errors.As(err, &folder):
		return lang.T("This is a folder, not a log file.", "Ez egy mappa, nem naplófájl."), ""
	case errors.As(err, &noContainer):
		return lang.T("There is no container with this name.", "Nincs ilyen nevű konténer."), ""
	case errors.As(err, &docker) && src.Remote():
		return lang.T("Docker reported an error on the server.", "A Docker hibát jelzett a szerveren."), shortError(err, src, h.d.Settings.DataDir)
	case src.Type == config.SourceDocker && !src.Remote():
		return lang.T("Docker is not available on the hub's server, or reported an error. Tell a system administrator.", "A hub szerverén a Docker nem érhető el, vagy hibát jelzett. Szólj egy rendszeradminnak."), ""
	case errors.Is(err, fs.ErrNotExist) && !src.Remote():
		return lang.T("This does not exist.", "Ez nem létezik."), ""
	case errors.Is(err, fs.ErrPermission) && !src.Remote():
		return lang.T("The hub has no permission to read it.", "A hubnak nincs joga olvasni."), ""
	case !src.Remote():
		return lang.T("It cannot be read.", "Nem olvasható."), ""
	}
	detail = shortError(err, src, h.d.Settings.DataDir)
	switch text := err.Error(); {
	case strings.Contains(text, "Host key verification failed"):
		return lang.T("The server's key is not approved, or it has changed. Save the source and approve the key with the Check button.", "A szerver kulcsa nincs jóváhagyva, vagy megváltozott. Mentsd el a forrást, és hagyd jóvá a kulcsot az Ellenőrzés gombbal."), ""
	case strings.Contains(text, "Permission denied ("):
		return lang.T("The server did not let the user in with this key. The public key must be in the user's file ~/.ssh/authorized_keys.", "A szerver nem engedte be a felhasználót ezzel a kulccsal. A nyilvános kulcsnak benne kell lennie a felhasználó ~/.ssh/authorized_keys fájljában."), detail
	}
	return lang.T("The connection or the remote command failed.", "A kapcsolat vagy a távoli parancs nem sikerült."), detail
}

var exitPrefix = regexp.MustCompile(`^(exit status \d+|signal: [a-z ]+): `)

// shortError is what ssh and the remote side said, in one short line,
// without the lines that may name a path of the hub.
func shortError(err error, src config.Source, dataDir string) string {
	text := err.Error()
	prefix := exitPrefix.FindString(text)
	var out []string
	for _, l := range project.LinesWithoutHubPaths(text[len(prefix):], prefix == "exit status 255: ", src, dataDir) {
		l = strings.Map(func(r rune) rune {
			if r == '\t' {
				return ' '
			}
			if !unicode.IsPrint(r) {
				return -1
			}
			return r
		}, strings.ToValidUTF8(l, "?"))
		if l = strings.TrimSpace(l); l != "" {
			out = append(out, l)
		}
	}
	runes := []rune(strings.Join(out, " "))
	if len(runes) > maxShortError {
		return string(runes[:maxShortError]) + "…"
	}
	return string(runes)
}

// listing is the content of a folder, for choosing a file.
type listing struct {
	Dir     string // "" for the list of granted folders
	Up      string
	HasUp   bool
	Entries []listed
	Cut     int // how many are shown when there are more
	Hidden  int // names that cannot be shown
	Msg     string
	Detail  string
}

type listed struct {
	Name, Path string
	IsDir      bool
}

func (l *listing) add(entries []logs.DirEntry, join func(...string) string) {
	for _, e := range entries {
		if e.Name == "" || e.Name == "." || e.Name == ".." || strings.Contains(e.Name, "/") {
			continue // only a host that lies sends these
		}
		if !utf8.ValidString(e.Name) || strings.ContainsFunc(e.Name, func(r rune) bool { return !unicode.IsPrint(r) }) {
			l.Hidden++
			continue
		}
		if len(l.Entries) == maxListing {
			l.Cut = maxListing
			break
		}
		l.Entries = append(l.Entries, listed{e.Name, join(l.Dir, e.Name), e.IsDir})
	}
}

// browse lists a folder with the values of the source form, saved or not. The
// answer is a part of a page.
func (h *Handler) browse(w http.ResponseWriter, r *http.Request, p store.Project) {
	set, ok := h.sourceSet(w, r, p)
	if !ok {
		return
	}
	src, l, err := browseTarget(set.paths, set.grants, r.PostForm)
	if err != nil {
		h.renderListing(w, r, http.StatusBadRequest, listing{Msg: err.Error()})
		return
	}
	if l.Dir == "" { // nothing to ask for
		h.renderListing(w, r, http.StatusOK, l)
		return
	}
	ctx, leave, ok := h.contact(r)
	if !ok {
		h.renderListing(w, r, http.StatusTooManyRequests, listing{Msg: msgBusy})
		return
	}
	defer leave()

	id := r.PostForm.Get("old")
	if id == "" {
		id = r.PostForm.Get("id")
	}
	args := "type=" + src.Type
	if n := set.find(id, ""); n >= 0 {
		id = set.Entries[n].ID
	} else {
		id, args = "", "unsaved source "+args
	}
	join := filepath.Join
	if src.Remote() {
		args += fmt.Sprintf(" host=%s port=%d", src.Host, src.Port)
		join = path.Join
	}
	entries, err := logs.ListDirContext(ctx, src, l.Dir)
	if err != nil {
		h.auditSource(r, p, "source browse", id, args, "error")
		l.Msg, l.Detail = h.explain(ctx, err, src)
	} else {
		h.auditSource(r, p, "source browse", id, args, "ok")
		l.add(entries, join)
	}
	if !h.stillManages(w, r, p) {
		return
	}
	h.renderListing(w, r, http.StatusOK, l)
}

// browseTarget checks the form and finds the folder to list. The error is for
// the user.
func browseTarget(paths project.Paths, grants store.Grants, v url.Values) (src config.Source, l listing, err error) {
	s, _ := sentForm(v).apply(config.Source{})
	dir := v.Get("dir")
	switch s.Type {
	case config.SourceLocal:
		if dir == "" && s.Path != "" {
			if src, err := project.CheckDir(paths, grants, filepath.Dir(s.Path)); err == nil {
				dir = src.Path
			}
		}
		if dir == "" {
			if len(grants.Roots) == 0 {
				l.Msg = lang.T("No local folder is allowed for this project. A system administrator can allow one.", "Ehhez a projekthez nincs helyi mappa engedélyezve. Egy rendszeradmin tud engedélyezni.")
			}
			for _, root := range grants.Roots {
				l.Entries = append(l.Entries, listed{root, root, true})
			}
			return src, l, nil
		}
		if src, err = project.CheckDir(paths, grants, dir); err != nil {
			return src, l, err
		}
		l.Dir, l.HasUp = src.Path, true
		if src.Path != src.Root {
			l.Up = filepath.Dir(src.Path)
		}
		return src, l, nil
	case config.SourceSSH:
		if _, ok := formPort(v.Get("port")); !ok {
			return src, l, formError(msgPort)
		}
		if dir == "" {
			dir = "/"
			if path.IsAbs(s.Path) {
				dir = path.Dir(s.Path)
			}
		}
		if !path.IsAbs(dir) {
			return src, l, formError(lang.T("Give the folder with its full path.", "A mappát teljes útvonallal add meg."))
		}
		// The fields that do not matter here may still be missing.
		s.ID, s.Label, s.Path = "x", "x", path.Clean(dir)
		if src, err = project.CheckSource(paths, grants, s); err != nil {
			return src, l, err
		}
		l.Dir, l.Up, l.HasUp = src.Path, path.Dir(src.Path), src.Path != "/"
		return src, l, nil
	}
	return src, l, formError(lang.T("You can browse folders only for a local or SSH source. For a Docker source, give the name of the container.", "Csak helyi és SSH forrásnál lehet mappát böngészni. Docker-forrásnál a konténer nevét add meg."))
}

func (h *Handler) renderListing(w http.ResponseWriter, r *http.Request, code int, l listing) {
	var b bytes.Buffer
	if err := pages[languageOf(r)]["listing.html"].ExecuteTemplate(&b, "listing", l); err != nil {
		h.d.Log.Error("the listing could not be built", err)
		http.Error(w, lang.Pick(languageOf(r), msgInternal), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(code)
	w.Write(b.Bytes())
}
