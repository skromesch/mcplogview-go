package web

import (
	"encoding/json"
	"html"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/skromesch/mcplogview-go/internal/hub/access"
	"github.com/skromesch/mcplogview-go/internal/hub/lang"
	"github.com/skromesch/mcplogview-go/internal/hub/store"
)

func hasNot(t *testing.T, w *httptest.ResponseRecorder, texts ...string) {
	t.Helper()
	for _, s := range texts {
		if strings.Contains(html.UnescapeString(w.Body.String()), s) {
			t.Errorf("the page has %q: %s", s, w.Body)
		}
	}
}

// broken gives the project a config file that cannot be used.
func (s *site) broken(t *testing.T, id, config string) {
	t.Helper()
	must(t, os.WriteFile(filepath.Join(s.d.Settings.DataDir, "projects", id, "mcplogview.json"), []byte(config), 0o600))
	must(t, s.d.Manager.Refresh(id))
}

func (s *site) lastAudit(t *testing.T) store.AuditRow {
	t.Helper()
	rows := s.audit(t)
	if len(rows) == 0 {
		t.Fatal("no audit row")
	}
	return rows[0]
}

// hasPair checks the two rows of the latest change: one in the project's log
// and one with details for system administrators only.
func (s *site) hasPair(t *testing.T, project, action, args, details string) {
	t.Helper()
	rows := s.audit(t)
	if len(rows) < 2 {
		t.Fatalf("%s: only the rows %+v", action, rows)
	}
	if r := rows[1]; r.Project != project || r.Action != action || !strings.Contains(r.Args, args) || args == "" && r.Args != "" || strings.Contains(r.Args, details) {
		t.Errorf("the project's row %+v", r)
	}
	if r := rows[0]; r.Project != "" || r.Action != action || !strings.Contains(r.Args, "project="+project) || !strings.Contains(r.Args, details) || r.User != rows[1].User {
		t.Errorf("the row with details %+v", r)
	}
}

func TestHome(t *testing.T) {
	s := newOffice(t)
	s.broken(t, "shop", "{")
	w := s.person(t, "nobody").get("/")
	has(t, w, "Még nincs hozzáférésed")
	hasNot(t, w, "Web team", "Ops team", "Shop", "Blog", "Vault")

	w = s.person(t, "rita", on("project", "shop", access.Reader)).get("/")
	has(t, w, "Web team", "Shop", "hiba", "olvasó", `href="/projects/shop"`)
	hasNot(t, w, "Blog", "Vault", "Ops team", `href="/groups/web"`, "JSON", `href="/users"`, `href="/admin"`, "/projects/shop/members")

	w = s.person(t, "paul", on("project", "blog", access.Admin)).get("/")
	has(t, w, "Web team", "Blog", "rendben", "projektadmin")
	hasNot(t, w, "Shop", `href="/groups/web"`)

	must(t, s.st.CreateGroup(store.Group{ID: "empty", Name: "Empty team"}))
	w = s.person(t, "gina", on("group", "empty", access.Admin), on("group", "web", access.Reader)).get("/")
	has(t, w, "Empty team", `href="/groups/empty"`, "Shop", "Blog")
	hasNot(t, w, `href="/groups/web"`)
	w = s.person(t, "eve", on("group", "empty", access.Reader)).get("/")
	hasNot(t, w, "Empty team")

	has(t, s.sysadmin(t, "sam").get("/"), "Shop", "Blog", "Vault", "Empty team", `href="/users"`, `href="/audit"`, `href="/admin"`)
}

// "New project" leads to the form of the group: one button when there is one
// group to choose, else a link beside each.
func TestNewProjectInTheList(t *testing.T) {
	s := newOffice(t)
	const web, ops = `href="/groups/web#project-new"`, `href="/groups/ops#project-new"`
	for name, p := range map[string]*person{
		"nobody":        s.person(t, "nobody"),
		"reader":        s.person(t, "rita", on("group", "web", access.Reader)),
		"project admin": s.person(t, "paul", on("project", "shop", access.Admin)),
	} {
		if strings.Contains(p.get("/").Body.String(), "#project-new") {
			t.Errorf("%s is offered a new project", name)
		}
	}
	gina := s.person(t, "gina", on("group", "web", access.Admin), on("project", "vault", access.Reader))
	for _, target := range []string{"/", "/projects/shop", "/projects/vault"} {
		w := gina.get(target)
		has(t, w, web+`>Új projekt</a>`)
		hasNot(t, w, ops)
		if n := strings.Count(w.Body.String(), "#project-new"); n != 1 {
			t.Errorf("%s: %d links", target, n)
		}
	}
	has(t, gina.get("/groups/web"), `id="project-new"`)
	sam := s.sysadmin(t, "sam")
	has(t, sam.get("/"), web, ops, `aria-label="Új projekt: Web team"`)
	delete(sam.cookies, languageCookie)
	has(t, sam.get("/"), web, ops, `aria-label="New project: Web team"`, ">New project</a>")
}

// Where the command counts and how it is undone stands beside it.
func TestCommandSaysWhereItCounts(t *testing.T) {
	s := newOffice(t)
	p := s.person(t, "rita", on("project", "shop", access.Reader))
	pages := func() []*httptest.ResponseRecorder {
		return []*httptest.ResponseRecorder{p.get("/projects/shop"), p.post("/tokens", "name", "laptop", "days", "30")}
	}
	for _, w := range pages() {
		has(t, w, "abban a mappában", "<code>--scope user</code>", "<code>claude mcp remove shop</code>")
	}
	delete(p.cookies, languageCookie)
	for _, w := range pages() {
		has(t, w, "the folder in which you run it", "<code>--scope user</code>", "<code>claude mcp remove shop</code>")
	}
}

func TestUsersPageTellsWhereRolesAreGiven(t *testing.T) {
	s := newOffice(t)
	p := s.sysadmin(t, "sam")
	has(t, p.get("/users"), "az első belépésük után", "már előtte", `<a href="/">Projektek</a>`)
	delete(p.cookies, languageCookie)
	has(t, p.get("/users"), "after their first sign-in", "before that", `<a href="/">Projects</a>`)
}

func TestProjectPage(t *testing.T) {
	s := newOffice(t)
	s.broken(t, "shop", `{"sources":[{"id":"x","label":"X","type":"local","path":"/var/log/x"}]}`)
	const command = `claude mcp add --transport http shop https://hub.example/p/shop/mcp --header "Authorization: Bearer mlv_…"`
	reader := s.person(t, "rita", on("project", "shop", access.Reader))
	w := reader.get("/projects/shop")
	has(t, w, command, "https://hub.example/p/shop/mcp", "Web team")
	hasNot(t, w, "engedélyezett mappában", "/projects/shop/members", "/projects/shop/audit", "/projects/shop/settings", "@acme.test", "Blog", "/projects/shop/keys", "/plugins")
	has(t, w, `href="/projects/shop/sources"`)
	admin := s.person(t, "paul", on("project", "shop", access.Admin))
	w = admin.get("/projects/shop")
	has(t, w, command, "engedélyezett mappában", "/projects/shop/sources", "/projects/shop/keys", "/projects/shop/members", "/projects/shop/audit")
	hasNot(t, w, "/projects/shop/settings", `href="/groups/web"`, "Blog")

	s.broken(t, "shop", "{")
	msg := lang.Pick(lang.Hungarian, s.d.Manager.Status("shop").Error)
	has(t, admin.get("/projects/shop"), msg)
	w = reader.get("/projects/shop")
	has(t, w, "hiba")
	hasNot(t, w, msg)
}

func TestNamesAreEscaped(t *testing.T) {
	s := newOffice(t)
	const evil = `<script>alert("x")</script>`
	must(t, s.st.RenameProject("shop", evil))
	must(t, s.st.RenameGroup("web", evil))
	p := s.sysadmin(t, evil)
	must(t, s.st.AddMember(store.Scope{Kind: "project", ID: "shop"}, access.Rule{Kind: access.KindIDPGroup, Provider: "acme", Value: evil, Role: access.Reader}))
	must(t, s.st.Audit(store.AuditRow{User: evil, Token: evil, Project: "shop", Action: evil, Source: evil, Args: evil, Result: evil}))
	pages := []*httptest.ResponseRecorder{p.post("/tokens", "name", evil, "days", "30")}
	for _, target := range []string{"/", "/projects/shop", "/projects/shop/members", "/projects/shop/audit", "/projects/shop/settings",
		"/groups/web", "/users", "/audit?project=" + "%3Cscript%3E", "/audit", "/admin", "/admin/projects/shop/grants", "/tokens", "/?done=%3Cscript%3E"} {
		pages = append(pages, p.get(target))
	}
	pages = append(pages, p.post("/groups/web/projects", "id", evil, "name", evil), p.post("/groups/web/members", "kind", evil, "provider", evil, "value", evil, "role", evil),
		p.post("/admin/projects/shop/grants", "digest", evil, "roots", evil, "containers", evil))
	for i, w := range pages {
		if strings.Contains(w.Body.String(), "<script>") || w.Code == 500 {
			t.Errorf("page %d: %d %s", i, w.Code, w.Body)
		}
	}
}

func TestMembers(t *testing.T) {
	s := newOffice(t)
	sc := store.Scope{Kind: "project", ID: "shop"}
	s.person(t, "gina", on("group", "web", access.Admin))
	p := s.person(t, "paul", on("project", "shop", access.Admin))
	w := p.get("/projects/shop/members")
	has(t, w, "gina@acme.test", "örökölt", "paul@acme.test")
	inherited, err := s.st.Members(store.Scope{Kind: "group", ID: "web"})
	must(t, err)
	// The rule of the group is shown, but not within reach.
	hasNot(t, w, "/groups/web")
	code(t, p.post("/projects/shop/members/"+itoa(inherited[0].ID)+"/delete"), 404)

	add := func(kind, provider, value, role string) *httptest.ResponseRecorder {
		t.Helper()
		return p.post("/projects/shop/members", "kind", kind, "provider", provider, "value", value, "role", role)
	}
	before := s.dump(t)
	for _, c := range [][5]string{
		{"email", "initech", "x@acme.test", "reader", "szolgáltató"}, {"email", "local", "x@acme.test", "reader", "szolgáltató"}, {"email", "", "x@acme.test", "reader", "szolgáltató"},
		{"email", "acme", "nobody", "reader", "e-mail"}, {"email", "acme", "", "reader", "e-mail"},
		{"idpgroup", "acme", " ", "reader", "céges csoport"}, {"idpgroup", "acme", "a\x00b", "reader", "céges csoport"}, {"idpgroup", "acme", strings.Repeat("a", 5000), "reader", "céges csoport"},
		{"email", "acme", "x@acme.test", "sysadmin", "szerep"}, {"email", "acme", "x@acme.test", "", "szerep"}, {"user", "acme", "x@acme.test", "reader", "e-mail"},
	} {
		w := add(c[0], c[1], c[2], c[3])
		if w.Code != 400 {
			t.Errorf("%q: %d", c, w.Code)
		}
		has(t, w, c[4])
	}
	if s.dump(t) != before {
		t.Error("a refused rule changed something")
	}

	redirect(t, add("email", "acme", " New@Acme.test ", "reader"), "/projects/shop/members?done=member-added")
	if r := s.lastAudit(t); r.User != p.user.ID || r.Project != "shop" || r.Action != "member add" || !strings.Contains(r.Args, `"new@acme.test"`) {
		t.Errorf("audit %+v", r)
	}
	has(t, p.get("/projects/shop/members?done=member-added"), "new@acme.test", "felvetted")
	w = add("email", "acme", "new@acme.test", "reader")
	code(t, w, 409)
	has(t, w, "már szerepel")
	hasNot(t, w, "nem ad ellenőrzött e-mail-címet")

	// globex is an Entra provider that is not trusted with emails.
	redirect(t, add("email", "globex", "x@globex.test", "reader"), "/projects/shop/members?done=member-added")
	has(t, p.get("/projects/shop/members"), "nem ad ellenőrzött e-mail-címet")

	rules, err := s.st.Members(sc)
	must(t, err)
	redirect(t, p.post("/projects/shop/members/"+itoa(rules[1].ID)+"/delete"), "/projects/shop/members?done=member-deleted")
	if r := s.lastAudit(t); r.Action != "member delete" || !strings.Contains(r.Args, `"new@acme.test"`) {
		t.Errorf("audit %+v", r)
	}
	for _, id := range []string{"x", "0", "-1", "99999", "99999999999999999999"} {
		code(t, p.post("/projects/shop/members/"+id+"/delete"), 404)
	}
}

func TestLeavingAProjectNeedsConfirmation(t *testing.T) {
	s := newOffice(t)
	for _, c := range []struct{ kind, id, base string }{{"project", "shop", "/projects/shop"}, {"group", "web", "/groups/web"}} {
		p := s.person(t, "paul-"+c.kind, on(c.kind, c.id, access.Admin))
		sc := store.Scope{Kind: c.kind, ID: c.id}
		rules, err := s.st.Members(sc)
		must(t, err)
		target := c.base + "/members/" + itoa(rules[len(rules)-1].ID) + "/delete"
		w := p.post(target)
		code(t, w, 200)
		has(t, w, "Elveszíted", `name="confirm" value="yes"`)
		checkPage(t, target, w)
		if now, _ := s.st.Members(sc); len(now) != len(rules) {
			t.Fatal("removed without confirmation")
		}
		redirect(t, p.post(target, "confirm", "yes"), "/?done=member-deleted")
		code(t, p.get(c.base), 404)
	}
	// With another rule that keeps the role there is nothing to confirm.
	p := s.person(t, "pia", on("project", "shop", access.Reader), on("group", "web", access.Admin))
	rules, err := s.st.Members(store.Scope{Kind: "project", ID: "shop"})
	must(t, err)
	redirect(t, p.post("/projects/shop/members/"+itoa(rules[0].ID)+"/delete"), "/projects/shop/members?done=member-deleted")
}

func TestCreateAndDeleteProject(t *testing.T) {
	s := newOffice(t)
	g := s.person(t, "gina", on("group", "web", access.Admin))
	redirect(t, g.post("/groups/web/projects", "id", "wiki", "name", " Wiki "), "/projects/wiki?done=project-created")
	if p, err := s.st.Project("wiki"); err != nil || p.GroupID != "web" || p.Name != "Wiki" {
		t.Fatalf("%+v %v", p, err)
	}
	s.hasPair(t, "wiki", store.ActionProjectCreate, `name="Wiki"`, "group=web")
	if _, ok := s.d.Manager.Server("wiki"); !ok {
		t.Error("the project is not served")
	}
	for _, c := range []struct {
		id, name, text string
		code           int
	}{
		{"", "X", "azonosító", 400}, {"-x", "X", "azonosító", 400}, {"../x", "X", "azonosító", 400}, {"Shop", "X", "azonosító", 400}, {"$(id)", "X", "azonosító", 400},
		{"new", " ", "név", 400}, {"new", "a\nb", "név", 400}, {"wiki", "X", "foglalt", 409}, {"vault", "X", "foglalt", 409},
	} {
		w := g.post("/groups/web/projects", "id", c.id, "name", c.name)
		if w.Code != c.code {
			t.Errorf("%q: %d", c.id, w.Code)
		}
		has(t, w, c.text)
		hasNot(t, w, "Vault")
	}

	// A folder that is left over may hold the keys of somebody else.
	key := filepath.Join(s.d.Settings.DataDir, "projects", "old", "ssh", "keys", "id")
	must(t, os.MkdirAll(filepath.Dir(key), 0o700))
	must(t, os.WriteFile(key, []byte("key"), 0o600))
	for _, p := range []*person{g, s.sysadmin(t, "sam")} {
		w := p.post("/groups/web/projects", "id", "old", "name", "Old")
		code(t, w, 409)
		has(t, w, "rendszeradmin", "mappa")
	}
	if _, err := s.st.Project("old"); err == nil {
		t.Fatal("the folder was adopted")
	}

	for _, typed := range []string{"", "Wiki", "wiki ", "shop"} {
		w := g.post("/projects/wiki/delete", "confirm", typed)
		if w.Code != 400 {
			t.Errorf("%q: %d", typed, w.Code)
		}
		has(t, w, "pontosan")
	}
	redirect(t, g.post("/projects/wiki/delete", "confirm", "wiki"), "/groups/web?done=project-deleted")
	if _, err := s.st.Project("wiki"); err == nil {
		t.Error("the project stayed")
	}
	if _, err := os.Stat(filepath.Join(s.d.Settings.DataDir, "projects", "wiki")); err == nil {
		t.Error("the folder stayed")
	}
	s.hasPair(t, "wiki", store.ActionProjectDelete, `name="Wiki"`, "group=web")
	redirect(t, g.post("/projects/shop/rename", "name", "Web shop"), "/projects/shop/settings?done=saved")
	code(t, g.post("/projects/shop/rename", "name", ""), 400)
	if p, _ := s.st.Project("shop"); p.Name != "Web shop" {
		t.Errorf("name %q", p.Name)
	}
}

func TestAdoptFolder(t *testing.T) {
	s := newOffice(t)
	s.prepare(t)
	p := s.sysadmin(t, "sam")
	has(t, p.get("/admin"), "stray")
	form := []string{"id", "stray", "name", "Stray", "group", "ops"}
	w := p.post("/admin/adopt", form...)
	code(t, w, 200)
	has(t, w, "projects/stray", "SSH kulcs", `name="confirm" value="stray"`)
	code(t, p.post("/admin/adopt", append(form, "confirm", "yes")...), 200)
	if _, err := s.st.Project("stray"); err == nil {
		t.Fatal("adopted without confirmation")
	}
	for _, bad := range [][]string{{"id", "none", "name", "X", "group", "ops"}, {"id", "shop", "name", "X", "group", "ops"}, {"id", "../x", "name", "X", "group", "ops"},
		{"id", "stray", "name", "", "group", "ops"}, {"id", "stray", "name", "X", "group", "none"}} {
		if w := p.post("/admin/adopt", append(bad, "confirm", bad[1])...); w.Code != 400 {
			t.Errorf("%q: %d", bad, w.Code)
		}
	}
	redirect(t, p.post("/admin/adopt", append(form, "confirm", "stray")...), "/admin?done=project-adopted")
	s.hasPair(t, "stray", store.ActionProjectCreate, "adopted", "group=ops")
}

func TestGroupsAndMoving(t *testing.T) {
	s := newOffice(t)
	p := s.sysadmin(t, "sam")
	redirect(t, p.post("/admin/groups", "id", "lab", "name", "Lab"), "/admin?done=group-created")
	for _, c := range []struct {
		id, name string
		code     int
	}{{"lab", "X", 409}, {"Lab", "X", 400}, {"", "X", 400}, {"x", "", 400}} {
		if w := p.post("/admin/groups", "id", c.id, "name", c.name); w.Code != c.code {
			t.Errorf("%+v: %d", c, w.Code)
		}
	}
	redirect(t, p.post("/admin/groups/lab/rename", "name", "Labor"), "/admin?done=saved")
	code(t, p.post("/admin/groups/lab/rename", "name", ""), 400)
	redirect(t, p.post("/admin/projects/shop/move", "group", "lab"), "/admin?done=project-moved")
	s.hasPair(t, "shop", "project move", "", "project=shop from=web to=lab")
	// Those who manage the project learn no other group's id.
	hasNot(t, s.person(t, "paul", on("project", "shop", access.Admin)).get("/projects/shop/audit"), "web to=", "from=", "=web")
	code(t, p.post("/admin/projects/shop/move", "group", "none"), 400)
	w := p.post("/admin/groups/lab/delete")
	code(t, w, 409)
	has(t, w, "üres")
	redirect(t, p.post("/admin/projects/shop/move", "group", "web"), "/admin?done=project-moved")
	redirect(t, p.post("/admin/groups/lab/delete"), "/admin?done=group-deleted")
	code(t, p.post("/admin/groups/lab/delete"), 404)
	for _, a := range []string{"group create", "group rename", "group delete"} {
		if !slices.ContainsFunc(s.audit(t), func(r store.AuditRow) bool { return r.Action == a && r.User == p.user.ID }) {
			t.Errorf("no audit row for %s", a)
		}
	}
}

var digestField = regexp.MustCompile(`name="digest" value="([^"]*)"`)

func TestGrants(t *testing.T) {
	s := newOffice(t)
	p := s.sysadmin(t, "sam")
	const target = "/admin/projects/shop/grants"
	digest := func() string { return digestField.FindStringSubmatch(p.get(target).Body.String())[1] }
	logs := t.TempDir()
	must(t, os.WriteFile(filepath.Join(logs, "x.log"), []byte("line\n"), 0o600))
	s.broken(t, "shop", `{"sources":[{"id":"x","label":"X","type":"local","path":"`+filepath.Join(logs, "x.log")+`"}]}`)
	if n := s.d.Manager.Status("shop"); n.Sources != 0 {
		t.Fatalf("status %+v", n)
	}
	old := digest()
	missing := filepath.Join(logs, "later")
	redirect(t, p.post(target, "digest", old, "roots", logs+"/./\r\n\r\n"+missing+"\r\n"+logs, "containers", "web-1\r\n db_1 \r\n"), target+"?done=saved")
	g, err := s.st.Grants("shop")
	must(t, err)
	if !slices.Equal(g.Roots, []string{logs, missing}) || !slices.Equal(g.Containers, []string{"web-1", "db_1"}) {
		t.Errorf("grants %+v", g)
	}
	if n := s.d.Manager.Status("shop"); n.Sources != 1 {
		t.Errorf("the grants are not in effect: %+v", n)
	}
	has(t, p.get(target), "még nem létezik", missing)
	s.hasPair(t, "shop", "grants change", "", logs)
	hasNot(t, s.person(t, "paul", on("project", "shop", access.Admin)).get("/projects/shop/audit"), logs, "web-1")

	w := p.post(target, "digest", old, "roots", "", "containers", "other")
	code(t, w, 409)
	has(t, w, "A beállítás közben megváltozott, töltsd újra", "other")
	before, now := s.dump(t), digest()
	for _, c := range [][2]string{{"roots", "/"}, {"roots", "var/log"}, {"roots", s.d.Settings.DataDir}, {"roots", filepath.Dir(s.d.Settings.DataDir)},
		{"roots", filepath.Join(s.d.Settings.DataDir, "projects", "vault")}, {"containers", "web*"}, {"containers", "-x"}, {"containers", "a b"}, {"containers", "a/b"}} {
		w := p.post(target, "digest", now, c[0], c[1])
		if w.Code != 400 {
			t.Errorf("%q: %d", c, w.Code)
		}
		has(t, w, c[1])
	}
	if s.dump(t) != before {
		t.Error("a refused change was saved")
	}
	redirect(t, p.post(target, "digest", now), target+"?done=saved")
	if n := s.d.Manager.Status("shop"); n.Sources != 0 {
		t.Errorf("the withdrawn grants are in effect: %+v", n)
	}
}

func TestTokens(t *testing.T) {
	s := newOffice(t)
	p := s.person(t, "rita", on("project", "shop", access.Reader))
	has(t, p.get("/tokens"), `<option value="90" selected>`)
	w := p.post("/tokens", "name", "laptop", "days", "90")
	code(t, w, 200)
	secret := regexp.MustCompile(`mlv_[A-Za-z0-9_-]{43}`).FindString(w.Body.String())
	if u, k, err := s.st.TokenUser(secret); err != nil || u.ID != p.user.ID || k.Expires.Sub(k.Created).Hours() != 90*24 {
		t.Fatalf("%q: %+v %v", secret, k, err)
	}
	has(t, w, `claude mcp add --transport http shop https://hub.example/p/shop/mcp --header "Authorization: Bearer `+secret+`"`)
	hasNot(t, w, "/p/blog/mcp", "/p/vault/mcp")
	if strings.Contains(w.Header().Get("Location")+w.Header().Get("Set-Cookie")+s.log.String()+s.dump(t), secret[4:]) {
		t.Error("the secret got into a header, the log or the database")
	}
	page := p.get("/tokens")
	has(t, page, "laptop")
	hasNot(t, page, secret, "Mások")
	if r := s.lastAudit(t); r.Action != "token create" || r.User != p.user.ID || r.Token != "" {
		t.Errorf("audit %+v", r)
	}
	for _, c := range [][2]string{{"", "90"}, {"x", "91"}, {"x", ""}, {"x", "0"}, {"a\nb", "30"}} {
		if w := p.post("/tokens", "name", c[0], "days", c[1]); w.Code != 400 || strings.Contains(w.Body.String(), "mlv_") {
			t.Errorf("%q: %d", c, w.Code)
		}
	}

	_, k, err := s.st.TokenUser(secret)
	must(t, err)
	revoke := "/tokens/" + itoa(k.ID) + "/revoke"
	other := s.person(t, "gina", on("group", "web", access.Admin))
	hasNot(t, other.get("/tokens"), "laptop")
	code(t, other.post(revoke), 404)
	admin := s.sysadmin(t, "sam")
	has(t, admin.get("/tokens"), "laptop", "rita")
	redirect(t, admin.post(revoke), "/tokens?done=token-revoked")
	if _, _, err := s.st.TokenUser(secret); err == nil {
		t.Error("the token still works")
	}
	if r := s.lastAudit(t); r.Action != "token revoke" || r.User != admin.user.ID || !strings.Contains(r.Args, p.user.ID) {
		t.Errorf("audit %+v", r)
	}
	has(t, p.get("/tokens"), "visszavonva")
	p.post("/tokens", "name", "short", "days", "30")
	s.clk.add(31 * 24 * 3600e9)
	p = s.person(t, "rita")
	has(t, p.get("/tokens"), "lejárt")
}

// The command is pasted into a shell, so it must stay one command with the
// words meant. The settings refuse most of these addresses already.
func TestCommandIsSafeInAShell(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh")
	}
	words := func(cmd string) []string {
		t.Helper()
		out, err := exec.Command(sh, "-c", `claude() { printf '%s\n' "$@"; }; `+cmd).Output()
		if err != nil {
			t.Fatalf("%s: %v", cmd, err)
		}
		return strings.Split(strings.TrimSuffix(string(out), "\n"), "\n")
	}
	for _, public := range []string{"https://hub.example", "http://localhost:8080", "https://[::1]:8443", "https://a$(id).test", "https://a;id.test", "https://a&id",
		"https://a'b.test", "https://a`id`.test", `https://a"b.test`, "https://a|id", "https://a<b>c", "https://a*b"} {
		want := []string{"mcp", "add", "--transport", "http", "shop-1", public + "/p/shop-1/mcp", "--header", "Authorization: Bearer mlv_a-_9"}
		if got := words(connect(public, "shop-1", "mlv_a-_9").Command); !slices.Equal(got, want) {
			t.Errorf("%s: %q", public, got)
		}
	}
	for _, id := range []string{"-x", "a b", "a;b", "a$b", "a'b", "", "A"} {
		if store.ValidID(id) {
			t.Errorf("the id %q is valid", id)
		}
	}
}

func TestUsers(t *testing.T) {
	s := newOffice(t)
	p := s.sysadmin(t, "sam")
	rita := s.person(t, "rita")
	has(t, p.get("/users"), "rita@acme.test", "Acme", "sam")
	has(t, p.get("/users?id="+rita.user.ID), "rita@acme.test", "Acme")
	at := func(q *person, what string) string { return "/users/" + q.user.ID + "/" + what }

	redirect(t, p.post(at(rita, "disabled"), "value", "1"), "/users?done=saved")
	redirect(t, rita.get("/"), "/login")
	if r := s.lastAudit(t); r.Action != "user disable" || r.User != p.user.ID || !strings.Contains(r.Args, rita.user.ID) {
		t.Errorf("audit %+v", r)
	}
	redirect(t, p.post(at(rita, "disabled"), "value", "0"), "/users?done=saved")
	redirect(t, p.post(at(rita, "sysadmin"), "value", "1"), "/users?done=saved")
	for _, v := range []string{"", "2", "true"} {
		code(t, p.post(at(rita, "sysadmin"), "value", v), 400)
	}
	code(t, p.post("/users/none/disabled", "value", "1"), 404)

	// There is another administrator, but nobody does it to themself.
	for _, c := range [][2]string{{"disabled", "1"}, {"sysadmin", "0"}} {
		w := p.post(at(p, c[0]), "value", c[1])
		code(t, w, 409)
		has(t, w, "saját")
	}
	redirect(t, p.post(at(rita, "sysadmin"), "value", "0"), "/users?done=saved")

	// An administrator who cannot sign in does not count.
	ghost := s.personAt(t, "initech", "https://id.initech.test", "ghost")
	must(t, s.st.SetSysAdmin(ghost.user.ID, true))
	for _, c := range [][2]string{{"disabled", "1"}, {"sysadmin", "0"}} {
		w := p.post(at(p, c[0]), "value", c[1])
		code(t, w, 409)
		has(t, w, "utolsó működő rendszeradmin")
	}
	if u, _ := s.st.User(p.user.ID); u.Disabled || !u.SysAdmin {
		t.Errorf("changed: %+v", u)
	}
	has(t, p.get("/users"), "nem tud belépni")
	has(t, p.get("/users?id="+ghost.user.ID), "nincs beállítva")
}

func TestLastAdmin(t *testing.T) {
	s := newOffice(t)
	p, q := s.sysadmin(t, "sam"), s.sysadmin(t, "sue")
	users := func() []store.User { u, err := s.st.Users(); must(t, err); return u }
	if s.lastAdmin(users(), p.user.ID) {
		t.Error("sue does not count")
	}
	must(t, s.st.SetDisabled(q.user.ID, true))
	if !s.lastAdmin(users(), p.user.ID) || s.lastAdmin(users(), q.user.ID) {
		t.Error("a disabled administrator counts")
	}
	s.d.Settings.AdminUser, s.d.Settings.AdminPassword = adminName, adminPass
	if s.lastAdmin(users(), p.user.ID) {
		t.Error("the local admin does not count")
	}
}

func TestLocalAdminRowIsFixed(t *testing.T) {
	s := newSite(t)
	b := s.browser(t)
	b.adminLogin(adminPass)
	u, err := s.st.UpsertLogin(store.User{Provider: "acme", Issuer: s.acme.URL, Subject: "1", Name: "Ann"})
	must(t, err)
	must(t, s.st.SetSysAdmin(u.ID, true))
	id, csrf, err := s.st.CreateSession(u.ID)
	must(t, err)
	p := &person{s.browser(t), u, csrf}
	p.cookies["hub_session"] = &http.Cookie{Name: "hub_session", Value: id, Path: "/"}
	for _, c := range [][2]string{{"disabled", "1"}, {"sysadmin", "0"}} {
		w := p.post("/users/"+store.LocalAdminID+"/"+c[0], "value", c[1])
		code(t, w, 409)
		has(t, w, "helyi admin")
	}
	// With the local admin the last company administrator may go.
	a := &person{b, store.User{ID: store.LocalAdminID}, csrfOf(t, b.get("/"))}
	redirect(t, a.post("/users/"+u.ID+"/sysadmin", "value", "0"), "/users?done=saved")
	code(t, p.get("/users"), 403)
}

func TestAuditPages(t *testing.T) {
	s := newOffice(t)
	// An earlier project of the same id. That it went and the new one came is
	// not in the log, as when these rows cannot be written.
	must(t, s.st.Audit(store.AuditRow{User: "gone", Token: "desk", Project: "shop", Action: "earlier_call", Args: "earlier-args"}))
	old, err := s.st.Project("shop")
	must(t, err)
	must(t, s.st.DeleteProject("shop"))
	must(t, s.st.CreateProject(old))
	p := s.person(t, "paul", on("project", "shop", access.Admin))
	for _, r := range []store.AuditRow{
		{User: p.user.ID, Token: "laptop", Project: "shop", Action: "search_logs", Source: "web", Args: `{"q":"<b>"}`, Result: "ok"},
		{User: p.user.ID, Token: "laptop", Project: "vault", Action: "vault_call"},
		{User: p.user.ID, Action: "login", Result: "ok"},
	} {
		must(t, s.st.Audit(r))
	}
	w := p.get("/projects/shop/audit")
	has(t, w, "search_logs", "laptop", "paul", `{"q":"<b>"}`, "<details>", localTime(s.clk.now()))
	// Also not by asking for older rows or another project.
	for _, q := range []string{"", "?before=2", "?before=3", "?project=vault", "?project=", "?before=x", "?before=-5"} {
		w := p.get("/projects/shop/audit" + q)
		code(t, w, 200)
		hasNot(t, w, "vault_call", "earlier_call", "earlier-args", "login")
	}
	if !regexp.MustCompile(`^2026-01-1\d \d\d:\d\d:\d\d \S+$`).MatchString(localTime(s.clk.now())) {
		t.Errorf("time %q", localTime(s.clk.now()))
	}

	admin := s.sysadmin(t, "sam")
	has(t, admin.get("/audit"), "vault_call", "search_logs", "earlier_call", "login")
	w = admin.get("/audit?project=vault")
	has(t, w, "vault_call")
	hasNot(t, w, "search_logs")
	for range auditPage {
		must(t, s.st.Audit(store.AuditRow{Project: "vault", Action: "newer_call"}))
	}
	w = admin.get("/audit?project=vault")
	hasNot(t, w, "vault_call")
	next := regexp.MustCompile(`href="(/audit\?[^"]*before=\d+[^"]*)"`).FindStringSubmatch(w.Body.String())
	if next == nil {
		t.Fatalf("no link to older rows: %s", w.Body)
	}
	w = admin.get(html.UnescapeString(next[1]))
	has(t, w, "vault_call")
	hasNot(t, w, "newer_call", "search_logs")
}

// Refusals and failures are pages without the cause.
func TestInternalErrorsStayInTheLog(t *testing.T) {
	s := newOffice(t)
	w := httptest.NewRecorder()
	s.internal(w, httptest.NewRequest("GET", "/", nil), "the test failed", store.ErrExists)
	code(t, w, 500)
	has(t, w, lang.Pick(lang.English, msgInternal))
	hasNot(t, w, store.ErrExists.Error())
	if !strings.Contains(s.log.String(), "the test failed | already exists") {
		t.Errorf("log %s", s.log)
	}
}

// Anybody can claim an address at a provider that does not verify it, so an
// administrator must not take it for the person's.
func TestUnverifiedEmailIsMarked(t *testing.T) {
	s := newOffice(t)
	u, err := s.st.UpsertLogin(store.User{Provider: "globex", Issuer: "https://id.globex.test", Subject: "7", Name: "Sam", Email: "boss@acme.test"})
	must(t, err)
	must(t, s.st.Audit(store.AuditRow{User: u.ID, Project: "shop", Action: "x"}))
	p := s.sysadmin(t, "sam")
	has(t, p.get("/users"), "boss@acme.test (nem ellenőrzött)")
	has(t, p.get("/users?id="+u.ID), "boss@acme.test (nem ellenőrzött)")
	has(t, p.get("/audit"), "boss@acme.test nem ellenőrzött")
}

func TestFormWithTheCSRFValueInAHeader(t *testing.T) {
	s := newOffice(t)
	p := s.person(t, "rita")
	p.header.Set("X-CSRF-Token", p.csrf)
	code(t, p.do("POST", "/tokens", map[string][]string{"name": {"laptop"}, "days": {"30"}}), 200)
}

// The snippet for a repository has the real address and no token.
func TestProjectPageHasASnippetForARepository(t *testing.T) {
	s := newOffice(t)
	w := s.person(t, "rita", on("project", "shop", access.Reader)).get("/projects/shop")
	has(t, w, ".mcp.json", "MCPLOGVIEW_TOKEN")
	var file struct {
		Servers map[string]struct {
			Type, URL string
			Headers   map[string]string
		} `json:"mcpServers"`
	}
	for _, public := range []string{"https://hub.example", `https://a"b.test`} {
		must(t, json.Unmarshal([]byte(connect(public, "shop", "mlv_secret").Shared()), &file))
		if v := file.Servers["shop"]; len(file.Servers) != 1 || v.Type != "http" || v.URL != public+"/p/shop/mcp" || v.Headers["Authorization"] != "Bearer ${MCPLOGVIEW_TOKEN}" {
			t.Errorf("%+v", file)
		}
	}
}
