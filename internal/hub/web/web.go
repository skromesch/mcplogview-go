// Package web is the hub's HTTP side: sign-in, pages and the rules every
// request passes.
//
// A new endpoint is one more entry in Handler.table. Its level decides which
// check runs before the handler; an entry without a level does not start. What
// belongs to a project or group, or to system administrators, is entered through
// onProject, onGroup or onSystem; the start fails otherwise. See authz.go.
package web

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"embed"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/skromesch/mcplogview-go/internal/hub/lang"
	"github.com/skromesch/mcplogview-go/internal/hub/oidc"
	"github.com/skromesch/mcplogview-go/internal/hub/project"
	"github.com/skromesch/mcplogview-go/internal/hub/settings"
	"github.com/skromesch/mcplogview-go/internal/hub/store"
	"github.com/skromesch/mcplogview-go/internal/pluginmgr"
	"github.com/skromesch/mcplogview-go/internal/serverlog"
)

const (
	sessionCookie = "hub_session"
	sessionLife   = 12 * time.Hour // as in the store, which has the last word
	maxBody       = 1 << 20
	formWait      = 30 * time.Second
	maxUpload     = pluginmgr.MaxZip + 64<<10 // the zip file of a plugin and the rest of the form
	uploadWait    = 3 * time.Minute
	maxUploads    = 2 // of everybody at the same time
)

//go:embed templates static
var files embed.FS

// Deps are the parts the handler works with. Log and Now may be left out.
type Deps struct {
	Settings settings.Settings
	Store    *store.Store
	Manager  *project.Manager
	OIDC     *oidc.Client
	Log      serverlog.Logger
	Now      func() time.Time
}

// Handler serves the hub.
type Handler struct {
	d      Deps
	secure bool // cookies for https only
	routes []route
	mux    *http.ServeMux

	key     []byte // signs and encrypts the cookies used before a session
	used    usedList
	refused refusalLog
	admin   *adminLogin // nil without a local admin

	formWait   time.Duration // for a browser to send its form
	uploadWait time.Duration // the same for one with a large file
	remoteWait time.Duration // for a check or a listing of a folder
	remote     runLimit      // users who wait for a host
	fetch      project.PluginFetch
	latest     func(ctx context.Context, r pluginmgr.Repo) (commit string, err error)
	updates    *updates
	updateWait time.Duration // for the answer of latest
	syncWait   time.Duration // for getting a plugin
	rebuild    func(project string) error
	syncs      runLimit // projects whose plugin is being synced or installed
	uploads    runLimit // of everybody, as they are kept in the temporary folder
	shelf      *project.Shelf
	live       *project.LiveFiles
	liveWait   time.Duration // that a page waits for it
	downloads  runLimit      // users who have a download running

	allDownloads runLimit   // of everybody, as each is in memory as a whole
	change       sync.Mutex // held by changes that depend on what they replace
}

// level says who may call a route. The zero value is no level at all, so a
// forgotten one is noticed.
type level int

const (
	_           level = iota
	levelPublic       // anybody; the handler itself must not reveal anything
	levelUser         // a live session, and the CSRF value unless GET or HEAD
	// The others are levelUser plus a right. Only routes made with onProject,
	// onGroup and onSystem may have them.
	levelProject
	levelGroup
	levelSystem
)

type route struct {
	method  string // "" matches every method
	pattern string
	level   level
	handler http.HandlerFunc

	// Set by onProject, onGroup and onSystem only: the handler checks action.
	checked bool
	action  Action

	// upload is set for a form with a large file. It runs before the form is
	// read and answers when it is not to be; leave ends what it began.
	upload func(w http.ResponseWriter, r *http.Request) (leave func(), ok bool)
}

func public(method, pattern string, f http.HandlerFunc) route {
	return route{method: method, pattern: pattern, level: levelPublic, handler: f}
}

func signedIn(method, pattern string, f http.HandlerFunc) route {
	return route{method: method, pattern: pattern, level: levelUser, handler: f}
}

// table lists every route of the hub.
func (h *Handler) table() []route {
	return []route{
		public("GET", "/healthz", h.healthz),
		public("GET", "/static/{file...}", h.static),
		public("GET", "/login", h.loginPage),
		public("POST", "/login", h.localLogin),
		public("POST", "/language", h.setLanguage),
		public("GET", "/auth/{provider}/start", h.startLogin),
		public("GET", "/auth/{provider}/callback", h.finishLogin),
		signedIn("POST", "/logout", h.logout),
		signedIn("GET", "/{$}", h.home),
		signedIn("GET", "/tokens", h.tokensPage),
		signedIn("POST", "/tokens", h.createToken),
		signedIn("POST", "/tokens/{id}/revoke", h.revokeToken), // own ones, or any as a system administrator

		h.onProject("GET", "/projects/{p}", ViewProject, h.projectPage),
		h.onProject("GET", "/projects/{p}/sources", ViewProject, h.sourcesPage),
		h.onProject("GET", "/projects/{p}/sources/new", ManageProject, h.newSourcePage),
		h.onProject("GET", "/projects/{p}/sources/edit", ManageProject, h.editSourcePage),
		h.onProject("GET", "/projects/{p}/sources/copy", ManageProject, h.copySourcePage),
		h.onProject("POST", "/projects/{p}/sources", ManageProject, h.createSource),
		h.onProject("POST", "/projects/{p}/sources/edit", ManageProject, h.editSource),
		h.onProject("POST", "/projects/{p}/sources/disabled", ManageProject, h.switchSource),
		h.onProject("POST", "/projects/{p}/sources/delete", ManageProject, h.deleteSource),
		h.onProject("POST", "/projects/{p}/sources/check", ManageProject, h.checkSource),
		h.onProject("POST", "/projects/{p}/sources/trust", ManageProject, h.trustHost),
		h.onProject("POST", "/projects/{p}/sources/browse", ManageProject, h.browse),
		h.onProject("GET", "/projects/{p}/keys", ManageProject, h.keysPage),
		h.onProject("POST", "/projects/{p}/keys", ManageProject, h.addKey),
		h.onProject("POST", "/projects/{p}/keys/generate", ManageProject, h.generateKey),
		h.onProject("POST", "/projects/{p}/keys/delete", ManageProject, h.deleteKey),
		h.onProject("GET", "/projects/{p}/plugins", ManageProject, h.pluginsPage),
		h.onProject("GET", "/projects/{p}/plugins/new", SystemAdmin, h.newPluginPage),
		h.onProject("GET", "/projects/{p}/plugins/edit", SystemAdmin, h.editPluginPage),
		h.takesUpload(h.onProject("POST", "/projects/{p}/plugins", SystemAdmin, h.createPlugin)),
		h.onProject("POST", "/projects/{p}/plugins/edit", SystemAdmin, h.editPlugin),
		h.onProject("POST", "/projects/{p}/plugins/settings", SystemAdmin, h.saveSettings),
		h.onProject("POST", "/projects/{p}/plugins/disabled", SystemAdmin, h.switchPlugin),
		h.onProject("POST", "/projects/{p}/plugins/try", SystemAdmin, h.tryPlugin),
		h.onProject("POST", "/projects/{p}/plugins/delete", SystemAdmin, h.deletePlugin),
		h.onProject("POST", "/projects/{p}/plugins/sync", SystemAdmin, h.syncPlugin),
		h.onProject("POST", "/projects/{p}/plugins/update-check", SystemAdmin, h.updateCheck),
		h.takesUpload(h.onProject("POST", "/projects/{p}/plugins/upload", SystemAdmin, h.uploadPlugin)),
		h.onProject("POST", "/projects/{p}/plugins/install", SystemAdmin, h.installPlugin),
		h.onProject("POST", "/projects/{p}/plugins/restore", SystemAdmin, h.restorePlugin),
		h.onProject("POST", "/projects/{p}/plugins/token", SystemAdmin, h.setPluginToken),
		h.onProject("POST", "/projects/{p}/plugins/token/delete", SystemAdmin, h.deletePluginToken),
		h.onProject("POST", "/projects/{p}/plugins/git", SystemAdmin, h.setGitOf),
		h.onProject("POST", "/projects/{p}/plugins/git-token", SystemAdmin, h.setGitToken),
		h.onProject("POST", "/projects/{p}/plugins/git-token/delete", SystemAdmin, h.deleteGitToken),
		h.onProject("POST", "/projects/{p}/plugins/check", ManageProject, h.checkPluginHost),
		h.onProject("POST", "/projects/{p}/plugins/trust", ManageProject, h.trustPluginHost),
		h.onProject("GET", "/projects/{p}/skills", ManageProject, h.skillsPage),
		h.onProject("GET", "/projects/{p}/skills/edit", ManageProject, h.editSkillPage),
		h.onProject("POST", "/projects/{p}/skills/edit", ManageProject, h.saveSkill),
		h.onProject("POST", "/projects/{p}/skills/delete", ManageProject, h.deleteSkill),
		h.onProject("GET", "/projects/{p}/members", ManageProject, h.projectMembers),
		h.onProject("POST", "/projects/{p}/members", ManageProject, h.addProjectMember),
		h.onProject("POST", "/projects/{p}/members/{id}/delete", ManageProject, h.deleteProjectMember),
		h.onProject("GET", "/projects/{p}/audit", ManageProject, h.projectAudit),
		h.onProject("GET", "/projects/{p}/download", ManageProject, h.downloadPage),
		h.onProject("POST", "/projects/{p}/download", ManageProject, h.download),
		h.onProject("GET", "/projects/{p}/settings", ManageGroup, h.projectSettings),
		h.onProject("POST", "/projects/{p}/rename", ManageGroup, h.renameProject),
		h.onProject("POST", "/projects/{p}/delete", ManageGroup, h.deleteProject),

		h.onGroup("GET", "/groups/{g}", ManageGroup, h.groupPage),
		h.onGroup("POST", "/groups/{g}/projects", ManageGroup, h.createProject),
		h.onGroup("POST", "/groups/{g}/members", ManageGroup, h.addGroupMember),
		h.onGroup("POST", "/groups/{g}/members/{id}/delete", ManageGroup, h.deleteGroupMember),

		h.onSystem("GET", "/users", h.usersPage),
		h.onSystem("POST", "/users/{id}/disabled", h.setDisabled),
		h.onSystem("POST", "/users/{id}/sysadmin", h.setSysAdmin),
		h.onSystem("GET", "/audit", h.auditPage),
		h.onSystem("GET", "/admin", h.adminPage),
		h.onSystem("POST", "/admin/groups", h.createGroup),
		h.onSystem("POST", "/admin/adopt", h.adoptProject),
		h.onGroup("POST", "/admin/groups/{g}/rename", SystemAdmin, h.renameGroup),
		h.onGroup("POST", "/admin/groups/{g}/delete", SystemAdmin, h.deleteGroup),
		h.onProject("POST", "/admin/projects/{p}/move", SystemAdmin, h.moveProject),
		h.onProject("GET", "/admin/projects/{p}/grants", SystemAdmin, h.grantsPage),
		h.onProject("POST", "/admin/projects/{p}/grants", SystemAdmin, h.setGrants),
		// Also takes known paths with another method.
		public("", "/", h.unknown),
	}
}

// New returns the hub's handler. It adds or removes the local
// admin in the store and warns in the log when nobody can administer the hub.
func New(d Deps) *Handler {
	if d.Log == nil {
		d.Log = serverlog.Noop()
	}
	if d.Now == nil {
		d.Now = time.Now
	}
	h := &Handler{d: d, secure: strings.HasPrefix(d.Settings.PublicURL, "https://"), mux: http.NewServeMux(),
		key: make([]byte, 32), used: usedList{max: maxUsed, perNet: maxUsedPerNet}, refused: refusalLog{max: maxRefusals}, formWait: formWait, uploadWait: uploadWait,
		remoteWait: remoteWait, remote: runLimit{max: maxRemote}, fetch: pluginmgr.Fetch, latest: pluginmgr.Latest, updates: newUpdates(), updateWait: updateWait, syncWait: syncWait, rebuild: d.Manager.Rebuild, syncs: runLimit{max: maxSyncs}, uploads: runLimit{max: maxUploads}, shelf: project.NewShelf(d.Settings.PluginDir), live: project.NewLiveFiles(), liveWait: shelfWait, downloads: runLimit{max: 1}, allDownloads: runLimit{max: maxDownloads}}
	rand.Read(h.key) // never fails
	h.prepareAdmin()
	h.d.Store.SetSignIn(h.Accepts)
	h.routes = h.table()
	for _, r := range h.routes {
		h.mux.Handle(strings.TrimSpace(r.method+" "+r.pattern), h.guard(r))
	}
	return h
}

// Accepts reports whether u may use the hub with the settings in effect. They
// differ from those given to New when the local admin could not be set up.
func (h *Handler) Accepts(u store.User) bool { return h.d.Settings.Accepts(u) }

func (h *Handler) prepareAdmin() {
	if err := h.d.Store.SetLocalAdmin(h.d.Settings.AdminPassword); err != nil {
		h.d.Log.Error("the local admin could not be set up", err)
		// Sessions of an earlier password may be left, so accept none.
		h.d.Settings.AdminUser, h.d.Settings.AdminPassword = "", ""
	} else if h.d.Settings.LocalAdmin() {
		h.admin = newAdminLogin(h.d.Settings.AdminUser, h.d.Settings.AdminPassword)
	}
	if h.admin != nil {
		return
	}
	users, err := h.d.Store.Users()
	if err != nil {
		h.d.Log.Error("the system administrators could not be read", err)
		return
	}
	for _, u := range users {
		if u.SysAdmin && !u.Disabled && h.d.Settings.Accepts(u) {
			return
		}
	}
	h.d.Log.Info("WARNING: no enabled system administrator and no local admin: nobody can administer the hub; set HUB_ADMIN_USER and HUB_ADMIN_PASSWORD")
}

// guard puts the check of the route's level before its handler.
func (h *Handler) guard(r route) http.HandlerFunc {
	checkRoute(r)
	next := r.handler
	switch r.level {
	case levelPublic:
	case levelUser, levelProject, levelGroup, levelSystem:
		next = h.requireUser(next, r.upload)
	default:
		panic(fmt.Sprintf("route %s %s has no access level", r.method, r.pattern))
	}
	limit := int64(maxBody)
	if r.upload != nil {
		limit = maxUpload
	}
	return func(w http.ResponseWriter, r *http.Request) {
		r.Body = http.MaxBytesReader(w, r.Body, limit)
		defer func() {
			if r.MultipartForm != nil {
				_ = r.MultipartForm.RemoveAll() // files that did not fit into memory
			}
		}()
		next(w, r)
	}
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	hd := w.Header()
	hd.Set("Content-Security-Policy", "default-src 'self'; frame-ancestors 'none'; form-action 'self'")
	hd.Set("X-Content-Type-Options", "nosniff")
	hd.Set("Referrer-Policy", "no-referrer")
	hd.Set("Cache-Control", "no-store")
	defer func() {
		v := recover()
		if v == nil {
			return
		}
		if v == http.ErrAbortHandler {
			panic(v)
		}
		// The value may quote anything, so only its type is logged.
		h.d.Log.Error("panic while serving a request", fmt.Errorf("%T\n%s", v, project.Stack()))
		h.errorPage(w, r, http.StatusInternalServerError, msgInternal)
	}()
	h.mux.ServeHTTP(w, r)
}

type ctxKey struct{}

func withLogin(ctx context.Context, l login) context.Context {
	return context.WithValue(ctx, ctxKey{}, l)
}

type login struct {
	user     store.User
	id, csrf string
}

func loginFrom(ctx context.Context) login {
	l, _ := ctx.Value(ctxKey{}).(login)
	return l
}

// userFrom returns the signed-in user of a request behind requireUser.
func userFrom(ctx context.Context) store.User { return loginFrom(ctx).user }

// session looks up the session of a request; store.ErrNotFound if it has none.
func (h *Handler) session(r *http.Request) (login, error) {
	c, err := r.Cookie(sessionCookie)
	if err != nil {
		return login{}, store.ErrNotFound
	}
	u, csrf, err := h.d.Store.Session(c.Value)
	if err != nil {
		return login{}, err
	}
	if !h.d.Settings.Accepts(u) {
		return login{}, store.ErrNotFound
	}
	return login{u, c.Value, csrf}, nil
}

func safeMethod(r *http.Request) bool {
	return r.Method == http.MethodGet || r.Method == http.MethodHead
}

// foreign reports whether the browser says that another site sent the request.
// It is an addition to the CSRF value, not a replacement: old browsers, and all
// of them on plain http, send no Sec-Fetch-Site, and with our Referrer-Policy
// the Origin of our own forms is "null".
func (h *Handler) foreign(r *http.Request) bool {
	if o := r.Header.Get("Origin"); o != "" && o != "null" && o != h.d.Settings.PublicURL {
		return true
	}
	s := r.Header.Get("Sec-Fetch-Site")
	return s != "" && s != "same-origin" && s != "none"
}

// requireUser lets a request with a live session through. Any method but GET
// and HEAD also needs the session's CSRF value, in the form field "csrf" or in
// the header X-CSRF-Token.
//
// The sender decides how long the form takes. The user may have lost the
// session or a right meanwhile, so the session is read again after it.
//
// upload, if there is one, is asked before the form is read, see route.
func (h *Handler) requireUser(next http.HandlerFunc, upload func(http.ResponseWriter, *http.Request) (func(), bool)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		l, err := h.session(r)
		if err == nil && !safeMethod(r) {
			wait := h.formWait
			if upload != nil {
				leave, ok := upload(w, r.WithContext(withLogin(r.Context(), l)))
				if !ok {
					return
				}
				defer leave()
				wait = h.uploadWait
			}
			if !h.parseForm(w, r, wait) {
				return
			}
			l, err = h.session(r)
		}
		switch {
		case errors.Is(err, store.ErrNotFound) && safeMethod(r):
			to := "/login"
			if p := localPath(r.URL.RequestURI()); p != "/" {
				to += "?next=" + url.QueryEscape(p)
			}
			if _, err := r.Cookie(sessionCookie); err == nil {
				http.SetCookie(w, h.cookie(sessionCookie, "", "/", 0, http.SameSiteLaxMode))
			}
			http.Redirect(w, r, to, http.StatusSeeOther)
			return
		case errors.Is(err, store.ErrNotFound):
			h.errorPage(w, r, http.StatusUnauthorized, msgSessionOver)
			return
		case err != nil:
			h.internal(w, r, "the session could not be read", err)
			return
		}
		if !safeMethod(r) {
			got := r.Header.Get("X-CSRF-Token")
			if got == "" {
				got = r.PostForm.Get("csrf")
			}
			if h.foreign(r) || subtle.ConstantTimeCompare([]byte(got), []byte(l.csrf)) != 1 {
				h.errorPage(w, r, http.StatusForbidden, msgCSRF)
				return
			}
		}
		next(w, r.WithContext(withLogin(r.Context(), l)))
	}
}

// parseForm reads a form of either encoding within the time; if it cannot, it
// answers. The server has no timeout of its own because of the MCP streams.
func (h *Handler) parseForm(w http.ResponseWriter, r *http.Request, wait time.Duration) bool {
	rc := http.NewResponseController(w)
	_ = rc.SetReadDeadline(time.Now().Add(wait)) // best effort: not every ResponseWriter can
	err := r.ParseForm()                         // ParseMultipartForm would hide its error
	if err == nil {
		if err = r.ParseMultipartForm(maxBody); errors.Is(err, http.ErrNotMultipart) {
			err = nil
		}
	}
	if err == nil {
		// Otherwise it stays: net/http reads on for a while after an error.
		_ = rc.SetReadDeadline(time.Time{})
		for _, all := range r.PostForm {
			for i := range all {
				all[i] = lang.Drop(all[i])
			}
		}
		return true
	}
	var big *http.MaxBytesError
	switch {
	case errors.As(err, &big):
		h.errorPage(w, r, http.StatusRequestEntityTooLarge, lang.T("The submitted data is too large.", "A beküldött adat túl nagy."))
	case errors.Is(err, os.ErrDeadlineExceeded):
		w.Header().Set("Connection", "close")
		h.errorPage(w, r, http.StatusRequestTimeout, lang.T("Submitting the form took too long. Try again.", "Az űrlap elküldése túl sokáig tartott. Próbáld újra."))
	default:
		h.errorPage(w, r, http.StatusBadRequest, lang.T("The submitted form is invalid.", "A beküldött űrlap hibás."))
	}
	return false
}

var (
	msgInternal    = lang.T("An internal error occurred. Try again later; the details are in the hub's log.", "Belső hiba történt. Próbáld újra később; a részletek a hub naplójában vannak.")
	msgSessionOver = lang.T("Your sign-in has expired. Sign in again, then repeat the action.", "A belépésed lejárt. Lépj be újra, majd ismételd meg a műveletet.")
	msgCSRF        = lang.T("The request did not come from this page, or the page is out of date. Reload the page and repeat the action.", "A kérés nem erről az oldalról jött, vagy az oldal elavult. Töltsd be újra az oldalt, és ismételd meg a műveletet.")
)

// page is what every template gets.
type page struct {
	Title string
	User  store.User // empty ID: not signed in
	CSRF  string
	// Section is the first part of the address, for the navigation; for a page
	// below that of a project it is "project".
	Section string
	// Done tells what the request before the redirect did, and Problem why
	// this one was refused.
	Done, Problem string
	DoneClass     string
	Enabled       bool // the request before the redirect switched a plugin on
	// Languages can be chosen on a page that has a Here, its own address.
	Languages []languageChoice
	Here      string
	Data      any
}

// problem is embedded in the data of pages with forms.
type problem struct{ text string }

func (p problem) problemText() string { return p.text }

// doneEnabled is the key of doneTexts after which the page of a plugin says what
// comes next.
const doneEnabled = "plugin-enabled"

// The keys of doneTexts for what did not succeed.
const (
	doneTryFailed     = "plugin-try-failed"
	doneUpdateStopped = "plugin-update-stopped"
)

// doneClasses are the classes of their messages; that of the others is "ok".
var doneClasses = map[string]string{doneTryFailed: "bad", doneUpdateStopped: "warn"}

// doneTexts are the messages a redirect can ask for, as ?done=…: fixed ones, so
// that a link cannot put words into the page.
var doneTexts = map[string]string{
	"saved":                    lang.T("Saved.", "Elmentve."),
	"member-added":             lang.T("You added the member.", "A tagot felvetted."),
	"member-deleted":           lang.T("You removed the member.", "A tagot eltávolítottad."),
	"project-created":          lang.T("The project is ready.", "A projekt elkészült."),
	"project-deleted":          lang.T("You deleted the project.", "A projektet törölted."),
	"project-moved":            lang.T("You moved the project.", "A projektet áthelyezted."),
	"project-adopted":          lang.T("You adopted the folder as a project.", "A mappát projektként felvetted."),
	"group-created":            lang.T("The group is ready.", "A csoport elkészült."),
	"group-deleted":            lang.T("You deleted the group.", "A csoportot törölted."),
	"source-added":             lang.T("You added the source.", "A forrást felvetted."),
	"source-deleted":           lang.T("You deleted the source.", "A forrást törölted."),
	"source-enabled":           lang.T("You switched the source on.", "A forrást bekapcsoltad."),
	"source-disabled":          lang.T("You switched the source off.", "A forrást kikapcsoltad."),
	"key-added":                lang.T("You saved the key.", "A kulcsot elmentetted."),
	"key-generated":            lang.T("The key pair is ready. Add its public half to the user's authorized_keys file on the servers.", "A kulcspár elkészült. A nyilvános felét vedd fel a szervereken a felhasználó authorized_keys fájljába."),
	"key-deleted":              lang.T("You deleted the key.", "A kulcsot törölted."),
	"plugin-added":             lang.T("You added the plugin. Here you can go through the remaining steps.", "A plugint felvetted. Itt végigmehetsz a hátralévő lépéseken."),
	"plugin-files-off":         lang.T("The plugin's files are in place. While it is switched off they do not run: set it up, try it, then switch it on.", "A plugin fájljai a helyükre kerültek. Amíg ki van kapcsolva, nem futnak: állítsd be, próbáld ki, majd kapcsold be."),
	"plugin-tried":             lang.T("The trial succeeded. The result is below, and the log is at the bottom of the page.", "A kipróbálás sikerült. Az eredménye lent, a naplója az oldal alján látható."),
	doneUpdateStopped:          lang.T("The check stopped without a result, for example because the plugin was changed meanwhile. Check again if you need it.", "Az ellenőrzés eredmény nélkül leállt, például mert közben módosították a plugint. Ha kell, indítsd el újra."),
	doneTryFailed:              lang.T("The trial failed. The reason is below, and the log is at the bottom of the page.", "A kipróbálás nem sikerült. Az oka lent, a naplója az oldal alján látható."),
	"plugin-deleted":           lang.T("You removed the plugin. Its files stay on the server.", "A plugint eltávolítottad. A fájljai a szerveren maradtak."),
	doneEnabled:                lang.T("You switched the plugin on.", "A plugint bekapcsoltad."),
	"plugin-disabled":          lang.T("You switched the plugin off.", "A plugint kikapcsoltad."),
	"plugin-synced":            lang.T("The fetched version of the plugin is in place. Its status shows whether it started.", "A plugin letöltött változata a helyére került. Az állapotából látod, hogy elindult-e."),
	"plugin-update-checked":    lang.T("The check has ended. Its result is beside Version.", "Az ellenőrzés véget ért. Az eredménye a Változat sorban látható."),
	"plugin-installed":         lang.T("The new files of the plugin are in place. Its status shows whether it started.", "A plugin új fájljai a helyükre kerültek. Az állapotából látod, hogy elindult-e."),
	"plugin-restored":          lang.T("The previous version of the plugin is back. Its status shows whether it started.", "A plugin előző változata került vissza. Az állapotából látod, hogy elindult-e."),
	"plugin-token-set":         lang.T("You saved the token. The plugin uses it from its next request.", "A tokent elmentetted. A plugin a következő kérésétől ezt használja."),
	"plugin-token-deleted":     lang.T("You deleted the token.", "A tokent törölted."),
	"plugin-git-saved":         lang.T("Saved. The hub fetches the plugin from this repository at the next sync.", "Elmentve. A hub a következő szinkronizáláskor ebből a repóból tölti le a plugint."),
	"plugin-git-token-set":     lang.T("You saved the access token. The hub uses it at the next sync.", "A hozzáférési tokent elmentetted. A hub a következő szinkronizáláskor használja."),
	"plugin-git-token-deleted": lang.T("You deleted the access token.", "A hozzáférési tokent törölted."),
	"plugin-not-live":          lang.T("The plugin's files are in place, but the project's server did not restart, so the previous version may still be running. The details are in the hub's log.", "A plugin fájljai a helyükre kerültek, de a projekt szervere nem indult újra, ezért lehet, hogy még az előző változat fut. A részletek a hub naplójában vannak."),
	"skill-saved":              lang.T("You saved the skill.", "A skillt elmentetted."),
	"skill-deleted":            lang.T("You deleted the skill.", "A skillt törölted."),
	"token-revoked":            lang.T("You revoked the token.", "A tokent visszavontad."),
}

// done sends the browser back to a page after a change.
func done(w http.ResponseWriter, r *http.Request, to, what string) {
	http.Redirect(w, r, to+"?done="+what, http.StatusSeeOther)
}

// localTime shows a time in the server's zone and names the zone.
func localTime(t time.Time) string {
	if t.IsZero() {
		return "–"
	}
	return t.Local().Format("2006-01-02 15:04:05 MST")
}

// render writes a page. It builds it first, so an error leaves no half page.
func (h *Handler) render(w http.ResponseWriter, r *http.Request, status int, name, title string, data any) {
	l := loginFrom(r.Context())
	var b bytes.Buffer
	now := languageOf(r)
	t := pages[now][name]
	if t == nil {
		h.d.Log.Error("no template "+name, nil)
		http.Error(w, lang.Pick(now, msgInternal), http.StatusInternalServerError)
		return
	}
	p := page{Title: title, User: l.user, CSRF: l.csrf, Data: data, Languages: languageChoices(now), Here: backTo(r, status, data)}
	section, below, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
	if p.Section = section; section == "projects" && strings.Contains(below, "/") {
		p.Section = "project"
	}
	if d, ok := data.(interface{ problemText() string }); ok {
		p.Problem = d.problemText()
	}
	if safeMethod(r) && l.user.ID != "" && status == http.StatusOK {
		done := r.URL.Query().Get("done")
		p.Done, p.DoneClass = doneTexts[done], cmp.Or(doneClasses[done], "ok")
		p.Enabled = done == doneEnabled
	}
	if err := t.ExecuteTemplate(&b, "layout", p); err != nil {
		h.d.Log.Error("the page "+name+" could not be built", err)
		http.Error(w, lang.Pick(now, msgInternal), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	w.Write(b.Bytes())
}

// errorPage shows a message of ours, never the text of an error.
func (h *Handler) errorPage(w http.ResponseWriter, r *http.Request, status int, msg string) {
	h.render(w, r, status, "error.html", lang.T("Error", "Hiba"), struct{ Message string }{msg})
}

// notFound is the one answer for all that does not exist or must not be told.
func (h *Handler) notFound(w http.ResponseWriter, r *http.Request) {
	h.errorPage(w, r, http.StatusNotFound, lang.T("The page was not found.", "A keresett oldal nem található."))
}

// unknown answers for addresses that no route has. Those who are signed in keep
// their navigation, as on the other pages that are not found.
func (h *Handler) unknown(w http.ResponseWriter, r *http.Request) {
	if l, err := h.session(r); err == nil {
		r = r.WithContext(withLogin(r.Context(), l))
	}
	h.notFound(w, r)
}

func (h *Handler) healthz(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Write([]byte("ok"))
}

func (h *Handler) cookie(name, value, path string, life time.Duration, same http.SameSite) *http.Cookie {
	c := &http.Cookie{Name: name, Value: value, Path: path, MaxAge: int(life / time.Second), HttpOnly: true, Secure: h.secure, SameSite: same}
	if life <= 0 {
		c.MaxAge = -1
	}
	return c
}

// clientAddr is the address of the client. X-Forwarded-For counts only when a
// trusted proxy sent the request; then it is the last entry that is not such a
// proxy itself, because everything before it is the client's own claim. Without
// such an entry it is the sender of the request.
func (h *Handler) clientAddr(r *http.Request) netip.Addr {
	peer, ok := parseAddr(r.RemoteAddr)
	if !ok {
		return netip.Addr{}
	}
	hops := strings.Split(strings.Join(r.Header.Values("X-Forwarded-For"), ","), ",")
	for i := len(hops) - 1; i >= 0 && h.trusted(peer); i-- {
		a, ok := parseAddr(strings.TrimSpace(hops[i]))
		if !ok {
			break
		}
		if !h.trusted(a) {
			return a
		}
	}
	return peer
}

func (h *Handler) trusted(a netip.Addr) bool {
	for _, p := range h.d.Settings.TrustedProxies {
		if p.Contains(a) {
			return true
		}
	}
	return false
}

// parseAddr takes an address with or without a port.
func parseAddr(s string) (netip.Addr, bool) {
	a, err := netip.ParseAddr(s)
	if err != nil {
		ap, err := netip.ParseAddrPort(s)
		if err != nil {
			return netip.Addr{}, false
		}
		a = ap.Addr()
	}
	return a.Unmap().WithZone(""), true
}
