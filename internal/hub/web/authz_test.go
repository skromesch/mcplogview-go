package web

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/skromesch/mcplogview-go/internal/hub/access"
	"github.com/skromesch/mcplogview-go/internal/hub/oidc"
	"github.com/skromesch/mcplogview-go/internal/hub/project"
	"github.com/skromesch/mcplogview-go/internal/hub/settings"
	"github.com/skromesch/mcplogview-go/internal/hub/store"
	"github.com/skromesch/mcplogview-go/internal/pluginmgr"
)

const acmeIssuer = "https://id.acme.test"

// newOffice is a hub without a local admin and with providers that are never
// called: people get their sessions from the store. It has the groups web (with
// the projects shop and blog) and ops (with the project vault).
func newOffice(t *testing.T) *site {
	t.Helper()
	s := &site{log: &testLog{}, clk: &clock{t: time.Date(2026, 1, 10, 12, 0, 0, 0, time.UTC)}}
	set := settings.Settings{DataDir: t.TempDir(), PublicURL: "https://hub.example", PluginDir: t.TempDir(), PluginGitHosts: []string{"git.example"}, Providers: []settings.Provider{
		{ID: "acme", Label: "Acme", Kind: settings.KindGitLab, Issuer: acmeIssuer},
		{ID: "globex", Label: "Globex", Kind: settings.KindEntra, Issuer: "https://id.globex.test"}}}
	var err error
	if s.st, err = store.Open(filepath.Join(set.DataDir, "hub.db"), s.clk.now); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.st.Close() })
	m := project.NewManager(set.DataDir, s.st, s.log)
	t.Cleanup(m.Close)
	for _, g := range []store.Group{{ID: "web", Name: "Web team"}, {ID: "ops", Name: "Ops team"}} {
		must(t, s.st.CreateGroup(g))
	}
	for _, p := range []store.Project{{ID: "shop", GroupID: "web", Name: "Shop"}, {ID: "blog", GroupID: "web", Name: "Blog"}, {ID: "vault", GroupID: "ops", Name: "Vault"}} {
		must(t, m.Create(p))
	}
	s.Handler = New(Deps{Settings: set, Store: s.st, Manager: m, OIDC: oidc.New(set.Providers, set.PublicURL), Log: s.log, Now: s.clk.now})
	s.fetch = pluginRepo("c1", echoPlugin("one")) // no test may ask a real host
	s.latest = func(context.Context, pluginmgr.Repo) (string, error) { return "c1", nil }
	return s
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// person is a signed-in user of acme with a verified email name@acme.test.
type person struct {
	*browser
	user store.User
	csrf string
}

func (s *site) person(t *testing.T, name string, rules ...store.Member) *person {
	t.Helper()
	return s.personAt(t, "acme", acmeIssuer, name, rules...)
}

func (s *site) personAt(t *testing.T, provider, issuer, name string, rules ...store.Member) *person {
	t.Helper()
	u, err := s.st.UpsertLogin(store.User{Provider: provider, Issuer: issuer, Subject: name, Name: name, Email: name + "@acme.test", EmailUsable: true})
	must(t, err)
	for _, m := range rules {
		m.Rule.Kind, m.Rule.Provider, m.Rule.Value = access.KindEmail, provider, u.Email
		must(t, s.st.AddMember(m.Scope, m.Rule))
	}
	id, csrf, err := s.st.CreateSession(u.ID)
	must(t, err)
	b := s.browser(t)
	b.cookies["hub_session"] = &http.Cookie{Name: "hub_session", Value: id, Path: "/"}
	return &person{b, u, csrf}
}

func (s *site) sysadmin(t *testing.T, name string) *person {
	t.Helper()
	p := s.person(t, name)
	must(t, s.st.SetSysAdmin(p.user.ID, true))
	return p
}

// post sends a form. With a field "file" it is one with that file.
func (p *person) post(target string, kv ...string) *httptest.ResponseRecorder {
	p.t.Helper()
	for i := 0; i < len(kv); i += 2 {
		if kv[i] == "file" {
			return p.upload(target, kv[i+1], slices.Delete(slices.Clone(kv), i, i+2)...)
		}
	}
	f := url.Values{"csrf": {p.csrf}}
	for i := 0; i < len(kv); i += 2 {
		f.Add(kv[i], kv[i+1])
	}
	return p.do("POST", target, f)
}

func on(kind, id string, r access.Role) store.Member {
	return store.Member{Scope: store.Scope{Kind: kind, ID: id}, Rule: access.Rule{Role: r}}
}

// dump is everything a request could have changed.
func (s *site) dump(t *testing.T) string {
	t.Helper()
	var b strings.Builder
	groups, err := s.st.Groups()
	must(t, err)
	projects, err := s.st.Projects()
	must(t, err)
	fmt.Fprintln(&b, groups, projects)
	for _, g := range groups {
		m, err := s.st.Members(store.Scope{Kind: "group", ID: g.ID})
		must(t, err)
		fmt.Fprintln(&b, m)
	}
	for _, p := range projects {
		m, err := s.st.Members(store.Scope{Kind: "project", ID: p.ID})
		must(t, err)
		g, err := s.st.Grants(p.ID)
		must(t, err)
		fmt.Fprintln(&b, m, g)
	}
	users, err := s.st.Users()
	must(t, err)
	for _, u := range users {
		k, err := s.st.Tokens(u.ID)
		must(t, err)
		fmt.Fprintln(&b, u, k)
	}
	fmt.Fprintln(&b, s.audit(t))
	must(t, filepath.WalkDir(filepath.Join(s.d.Settings.DataDir, "projects"), func(p string, d fs.DirEntry, err error) error {
		fmt.Fprintln(&b, p)
		if err == nil && d.Type().IsRegular() {
			text, err := os.ReadFile(p)
			fmt.Fprintf(&b, "%x %v\n", sha256.Sum256(text), err)
		}
		return err
	}))
	return b.String()
}

// The columns of the matrix, in this order.
var personas = []string{"anonymous", "no role", "project reader", "project admin", "group reader", "group admin", "sysadmin"}

func (s *site) persona(t *testing.T, name string) *person {
	t.Helper()
	switch name {
	case "no role": // but one elsewhere
		return s.person(t, "nora", on("project", "vault", access.Admin))
	case "project reader":
		return s.person(t, "rita", on("project", "shop", access.Reader))
	case "project admin":
		return s.person(t, "paul", on("project", "shop", access.Admin))
	case "group reader":
		return s.person(t, "greg", on("group", "web", access.Reader))
	case "group admin":
		return s.person(t, "gina", on("group", "web", access.Admin))
	case "sysadmin":
		return s.sysadmin(t, "sam")
	}
	return &person{browser: s.browser(t)}
}

type expectation struct {
	target string // of the project shop, the group web, or a user or token made for the test
	form   []string
	want   [7]int
}

// matrix has every route behind a sign-in. A new route needs a line here; the
// form must be one that would change something.
var matrix = map[string]expectation{
	"GET /{$}":                 {"/", nil, [7]int{303, 200, 200, 200, 200, 200, 200}},
	"POST /logout":             {"/logout", nil, [7]int{401, 303, 303, 303, 303, 303, 303}},
	"GET /tokens":              {"/tokens", nil, [7]int{303, 200, 200, 200, 200, 200, 200}},
	"POST /tokens":             {"/tokens", []string{"name", "laptop", "days", "90"}, [7]int{401, 200, 200, 200, 200, 200, 200}},
	"POST /tokens/{id}/revoke": {"/tokens/TOKEN/revoke", nil, [7]int{401, 404, 404, 404, 404, 404, 303}},

	"GET /projects/{p}":                           {"/projects/shop", nil, [7]int{303, 404, 200, 200, 200, 200, 200}},
	"GET /projects/{p}/sources":                   {"/projects/shop/sources", nil, [7]int{303, 404, 200, 200, 200, 200, 200}},
	"GET /projects/{p}/sources/new":               {"/projects/shop/sources/new", nil, [7]int{303, 404, 403, 200, 403, 200, 200}},
	"GET /projects/{p}/sources/edit":              {"/projects/shop/sources/edit?id=web&n=0", nil, [7]int{303, 404, 403, 200, 403, 200, 200}},
	"GET /projects/{p}/sources/copy":              {"/projects/shop/sources/copy?id=web&n=0", nil, [7]int{303, 404, 403, 200, 403, 200, 200}},
	"POST /projects/{p}/sources":                  {"/projects/shop/sources", []string{"digest", "CONFIG", "type", "ssh", "id", "db", "label", "DB", "host", "127.0.0.1", "user", "app", "identityFile", "ssh/keys/deploy", "path", "/x"}, [7]int{401, 404, 403, 303, 403, 303, 303}},
	"POST /projects/{p}/sources/edit":             {"/projects/shop/sources/edit", []string{"digest", "CONFIG", "old", "web", "n", "0", "type", "ssh", "id", "db", "label", "DB", "host", "127.0.0.1", "user", "app", "identityFile", "ssh/keys/deploy", "path", "/x"}, [7]int{401, 404, 403, 303, 403, 303, 303}},
	"POST /projects/{p}/sources/disabled":         {"/projects/shop/sources/disabled", []string{"digest", "CONFIG", "id", "web", "n", "0", "value", "1"}, [7]int{401, 404, 403, 303, 403, 303, 303}},
	"POST /projects/{p}/sources/delete":           {"/projects/shop/sources/delete", []string{"digest", "CONFIG", "id", "web", "n", "0", "confirm", "yes"}, [7]int{401, 404, 403, 303, 403, 303, 303}},
	"POST /projects/{p}/sources/check":            {"/projects/shop/sources/check", []string{"id", "web", "n", "0"}, [7]int{401, 404, 403, 200, 403, 200, 200}},
	"POST /projects/{p}/sources/trust":            {"/projects/shop/sources/trust", []string{"id", "web", "n", "0", "host", "127.0.0.1", "port", "1", "type", "ssh-ed25519", "fingerprint", "x"}, [7]int{401, 404, 403, 200, 403, 200, 200}},
	"POST /projects/{p}/sources/browse":           {"/projects/shop/sources/browse", []string{"type", "ssh", "host", "127.0.0.1", "port", "1", "user", "app", "identityFile", "ssh/keys/deploy", "dir", "/"}, [7]int{401, 404, 403, 200, 403, 200, 200}},
	"GET /projects/{p}/keys":                      {"/projects/shop/keys", nil, [7]int{303, 404, 403, 200, 403, 200, 200}},
	"POST /projects/{p}/keys":                     {"/projects/shop/keys", []string{"name", "new", "key", "PRIVATE"}, [7]int{401, 404, 403, 303, 403, 303, 303}},
	"POST /projects/{p}/keys/generate":            {"/projects/shop/keys/generate", []string{"name", "new"}, [7]int{401, 404, 403, 303, 403, 303, 303}},
	"POST /projects/{p}/keys/delete":              {"/projects/shop/keys/delete", []string{"name", "spare", "confirm", "yes"}, [7]int{401, 404, 403, 303, 403, 303, 303}},
	"GET /projects/{p}/plugins":                   {"/projects/shop/plugins", nil, [7]int{303, 404, 403, 200, 403, 200, 200}},
	"GET /projects/{p}/plugins/new":               {"/projects/shop/plugins/new", nil, [7]int{303, 404, 403, 403, 403, 403, 200}},
	"GET /projects/{p}/plugins/edit":              {"/projects/shop/plugins/edit?name=demo", nil, [7]int{303, 404, 403, 403, 403, 403, 200}},
	"POST /projects/{p}/plugins":                  {"/projects/shop/plugins", []string{"digest", "CONFIG", "block", `{"name":"other"}`}, [7]int{401, 404, 403, 403, 403, 403, 303}},
	"POST /projects/{p}/plugins/edit":             {"/projects/shop/plugins/edit", []string{"digest", "CONFIG", "name", "demo", "block", `{"name":"demo","instances":2}`}, [7]int{401, 404, 403, 403, 403, 403, 303}},
	"POST /projects/{p}/plugins/settings":         {"/projects/shop/plugins/settings", []string{"digest", "CONFIG", "name", "asks", "form", "MANIFEST", "opt.host", "10.0.0.5"}, [7]int{401, 404, 403, 403, 403, 403, 303}},
	"POST /projects/{p}/plugins/disabled":         {"/projects/shop/plugins/disabled", []string{"digest", "CONFIG", "name", "demo", "value", "1"}, [7]int{401, 404, 403, 403, 403, 403, 303}},
	"POST /projects/{p}/plugins/try":              {"/projects/shop/plugins/try", []string{"digest", "CONFIG", "name", "orders"}, [7]int{401, 404, 403, 403, 403, 403, 303}},
	"POST /projects/{p}/plugins/delete":           {"/projects/shop/plugins/delete", []string{"digest", "CONFIG", "name", "demo", "confirm", "yes"}, [7]int{401, 404, 403, 403, 403, 403, 303}},
	"POST /projects/{p}/plugins/sync":             {"/projects/shop/plugins/sync", []string{"digest", "CONFIG", "name", "demo"}, [7]int{401, 404, 403, 403, 403, 403, 303}},
	"POST /projects/{p}/plugins/update-check":     {"/projects/shop/plugins/update-check", []string{"digest", "CONFIG", "name", "demo"}, [7]int{401, 404, 403, 403, 403, 403, 303}},
	"POST /projects/{p}/plugins/upload":           {"/projects/shop/plugins/upload", []string{"digest", "CONFIG", "name", "orders", "file", "ZIPFILE"}, [7]int{401, 404, 403, 403, 403, 403, 303}},
	"POST /projects/{p}/plugins/install":          {"/projects/shop/plugins/install", []string{"digest", "CONFIG", "name", "orders"}, [7]int{401, 404, 403, 403, 403, 403, 303}},
	"POST /projects/{p}/plugins/restore":          {"/projects/shop/plugins/restore", []string{"digest", "CONFIG", "name", "orders", "previous", "PREVIOUS"}, [7]int{401, 404, 403, 403, 403, 403, 303}},
	"POST /projects/{p}/plugins/token":            {"/projects/shop/plugins/token", []string{"digest", "CONFIG", "name", "prices", "token", "new-token"}, [7]int{401, 404, 403, 403, 403, 403, 303}},
	"POST /projects/{p}/plugins/token/delete":     {"/projects/shop/plugins/token/delete", []string{"digest", "CONFIG", "name", "prices", "confirm", "yes"}, [7]int{401, 404, 403, 403, 403, 403, 303}},
	"POST /projects/{p}/plugins/git":              {"/projects/shop/plugins/git", []string{"digest", "CONFIG", "name", "demo", "git", "https://git.example/other.git"}, [7]int{401, 404, 403, 403, 403, 403, 303}},
	"POST /projects/{p}/plugins/git-token":        {"/projects/shop/plugins/git-token", []string{"digest", "CONFIG", "name", "demo", "git-token", "new-token"}, [7]int{401, 404, 403, 403, 403, 403, 303}},
	"POST /projects/{p}/plugins/git-token/delete": {"/projects/shop/plugins/git-token/delete", []string{"digest", "CONFIG", "name", "demo", "confirm", "yes"}, [7]int{401, 404, 403, 403, 403, 403, 303}},
	"POST /projects/{p}/plugins/check":            {"/projects/shop/plugins/check", []string{"name", "orders", "host", "127.0.0.1"}, [7]int{401, 404, 403, 200, 403, 200, 200}},
	"POST /projects/{p}/plugins/trust":            {"/projects/shop/plugins/trust", []string{"name", "orders", "host", "127.0.0.1", "type", "ssh-ed25519", "fingerprint", "x"}, [7]int{401, 404, 403, 200, 403, 200, 200}},
	"GET /projects/{p}/skills":                    {"/projects/shop/skills", nil, [7]int{303, 404, 403, 200, 403, 200, 200}},
	"GET /projects/{p}/skills/edit":               {"/projects/shop/skills/edit?id=web", nil, [7]int{303, 404, 403, 200, 403, 200, 200}},
	"POST /projects/{p}/skills/edit":              {"/projects/shop/skills/edit", []string{"digest", "SKILL", "id", "web", "text", "# New"}, [7]int{401, 404, 403, 303, 403, 303, 303}},
	"POST /projects/{p}/skills/delete":            {"/projects/shop/skills/delete", []string{"digest", "SKILL", "id", "web", "confirm", "yes"}, [7]int{401, 404, 403, 303, 403, 303, 303}},
	"GET /projects/{p}/members":                   {"/projects/shop/members", nil, [7]int{303, 404, 403, 200, 403, 200, 200}},
	"POST /projects/{p}/members":                  {"/projects/shop/members", []string{"kind", "email", "provider", "acme", "value", "new@acme.test", "role", "admin"}, [7]int{401, 404, 403, 303, 403, 303, 303}},
	"POST /projects/{p}/members/{id}/delete":      {"/projects/shop/members/RULE/delete", nil, [7]int{401, 404, 403, 303, 403, 303, 303}},
	"GET /projects/{p}/audit":                     {"/projects/shop/audit", nil, [7]int{303, 404, 403, 200, 403, 200, 200}},
	"GET /projects/{p}/download":                  {"/projects/shop/download", nil, [7]int{303, 404, 403, 200, 403, 200, 200}},
	"POST /projects/{p}/download":                 {"/projects/shop/download", nil, [7]int{401, 404, 403, 200, 403, 200, 200}},
	"GET /projects/{p}/settings":                  {"/projects/shop/settings", nil, [7]int{303, 404, 403, 403, 403, 200, 200}},
	"POST /projects/{p}/rename":                   {"/projects/shop/rename", []string{"name", "Other"}, [7]int{401, 404, 403, 403, 403, 303, 303}},
	"POST /projects/{p}/delete":                   {"/projects/shop/delete", []string{"confirm", "shop"}, [7]int{401, 404, 403, 403, 403, 303, 303}},
	"GET /groups/{g}":                             {"/groups/web", nil, [7]int{303, 404, 404, 404, 403, 200, 200}},
	"POST /groups/{g}/projects":                   {"/groups/web/projects", []string{"id", "wiki", "name", "Wiki"}, [7]int{401, 404, 404, 404, 403, 303, 303}},
	"POST /groups/{g}/members":                    {"/groups/web/members", []string{"kind", "email", "provider", "acme", "value", "new@acme.test", "role", "admin"}, [7]int{401, 404, 404, 404, 403, 303, 303}},
	"POST /groups/{g}/members/{id}/delete":        {"/groups/web/members/GROUPRULE/delete", nil, [7]int{401, 404, 404, 404, 403, 303, 303}},
	"GET /users":                                  {"/users", nil, [7]int{303, 403, 403, 403, 403, 403, 200}},
	"POST /users/{id}/disabled":                   {"/users/USER/disabled", []string{"value", "1"}, [7]int{401, 403, 403, 403, 403, 403, 303}},
	"POST /users/{id}/sysadmin":                   {"/users/USER/sysadmin", []string{"value", "1"}, [7]int{401, 403, 403, 403, 403, 403, 303}},
	"GET /audit":                                  {"/audit", nil, [7]int{303, 403, 403, 403, 403, 403, 200}},
	"GET /admin":                                  {"/admin", nil, [7]int{303, 403, 403, 403, 403, 403, 200}},
	"POST /admin/groups":                          {"/admin/groups", []string{"id", "new", "name", "New"}, [7]int{401, 403, 403, 403, 403, 403, 303}},
	"POST /admin/adopt":                           {"/admin/adopt", []string{"id", "stray", "name", "Stray", "group", "web", "confirm", "stray"}, [7]int{401, 403, 403, 403, 403, 403, 303}},
	"POST /admin/groups/{g}/rename":               {"/admin/groups/web/rename", []string{"name", "Other"}, [7]int{401, 404, 404, 404, 403, 403, 303}},
	"POST /admin/groups/{g}/delete":               {"/admin/groups/web/delete", nil, [7]int{401, 404, 404, 404, 403, 403, 409}},
	"POST /admin/projects/{p}/move":               {"/admin/projects/shop/move", []string{"group", "ops"}, [7]int{401, 404, 403, 403, 403, 403, 303}},
	"GET /admin/projects/{p}/grants":              {"/admin/projects/shop/grants", nil, [7]int{303, 404, 403, 403, 403, 403, 200}},
	"POST /admin/projects/{p}/grants":             {"/admin/projects/shop/grants", []string{"digest", "DIGEST", "containers", "web-1"}, [7]int{401, 404, 403, 403, 403, 403, 303}},
}

// prepare makes what the targets of the matrix refer to.
func (s *site) prepare(t *testing.T) *strings.Replacer {
	t.Helper()
	other := s.person(t, "otto", on("project", "shop", access.Reader), on("group", "web", access.Reader))
	_, tok, err := s.st.CreateToken(other.user.ID, "desk", 30)
	must(t, err)
	must(t, os.Mkdir(filepath.Join(s.d.Settings.DataDir, "projects", "stray"), 0o700))
	rule := func(kind, id string) string {
		m, err := s.st.Members(store.Scope{Kind: kind, ID: id})
		must(t, err)
		return fmt.Sprint(m[0].ID)
	}
	config, err := json.Marshal(obj{"sources": []obj{sshSource("web")}, // nothing listens at its port
		"plugins": []obj{{"name": "demo", "git": "https://git.example/demo.git"}, {"name": "orders", "allow": []string{"ssh"}, "ssh": reach(1)},
			{"name": "prices", "allow": []string{"http"}, "http": obj{"baseURL": "https://api.example", "tokenFile": "secrets/prices"}}, {"name": "asks", "enabled": false}}})
	must(t, err)
	must(t, project.SetToken(s.paths(t, "shop"), "prices", []byte("old-token")))
	must(t, project.SetGitToken(s.paths(t, "shop"), "demo", "https://git.example/demo.git", "", "old-token"))
	s.broken(t, "shop", string(config))
	s.pluginFile(t, "asks", echoPlugin("asks"))
	const asks = `{"options":{"host":{"type":"string"}}}`
	s.manifestFile(t, "asks", asks)
	manifest := sha256.Sum256([]byte(asks))
	skill := s.skill(t, "shop", "web", "# Web")
	s.key(t, "shop", "deploy")
	s.key(t, "shop", "spare")
	sum := sha256.Sum256([]byte(s.file(t, "shop")))
	private, _ := privateKey(t, "")
	zipped := string(zipOf(t, "init.lua", echoPlugin("three")))
	s.shelved(t, "orders.zip", zipped)
	previous := s.installTwice(t, "orders")
	s.fromGit(t, "demo", "https://git.example/demo.git")
	return strings.NewReplacer("ZIPFILE", zipped, "MANIFEST", hex.EncodeToString(manifest[:]), "PREVIOUS", previous, "CONFIG", hex.EncodeToString(sum[:]), "SKILL", skill, "PRIVATE", private, "TOKEN", fmt.Sprint(tok.ID), "GROUPRULE", rule("group", "web"), "RULE", rule("project", "shop"),
		"USER", other.user.ID, "DIGEST", grantsDigest(store.Grants{}))
}

func TestPermissionMatrix(t *testing.T) {
	routes := newOffice(t).routes
	seen := map[string]bool{}
	for _, r := range routes {
		name := strings.TrimSpace(r.method + " " + r.pattern)
		if r.level == levelPublic { // listed in TestRouteTable
			continue
		}
		seen[name] = true
		e, ok := matrix[name]
		if !ok {
			t.Errorf("%s: no expectation", name)
			continue
		}
		t.Run(name, func(t *testing.T) {
			var s *site
			var fill *strings.Replacer
			for i, who := range personas {
				allowed := e.want[i] < 400 && i > 0
				if s == nil || allowed { // refusals leave no trace, so they can share a hub
					s = newOffice(t)
					fill = s.prepare(t)
				}
				p := s.persona(t, who)
				send := func(target string) *httptest.ResponseRecorder {
					if r.method == "GET" {
						return p.get(target)
					}
					form := slices.Clone(e.form)
					for i := range form {
						form[i] = fill.Replace(form[i])
					}
					return p.post(target, form...)
				}
				target, before := fill.Replace(e.target), s.dump(t)
				w := send(target)
				if w.Code != e.want[i] {
					t.Errorf("%s: %d, want %d", who, w.Code, e.want[i])
				}
				if i == 0 && r.method == "GET" && !strings.HasPrefix(w.Header().Get("Location"), "/login") {
					t.Errorf("anonymous was sent to %q", w.Header().Get("Location"))
				}
				if !allowed && s.dump(t) != before {
					t.Errorf("%s: the refused request changed something", who)
				}
				if allowed && r.method == "POST" && s.dump(t) == before {
					t.Errorf("%s: the form of the matrix changes nothing", who)
				}
				if w.Code == 404 && i > 0 && strings.ContainsAny(r.pattern, "{") {
					unknown := strings.NewReplacer("/shop", "/nope", "/web", "/nope", "/tokens/", "/tokens/9").Replace(target)
					if u := send(unknown); u.Code != 404 || u.Body.String() != w.Body.String() {
						t.Errorf("%s: %s and %s differ", who, target, unknown)
					}
				}
			}
		})
	}
	for name := range matrix {
		if !seen[name] {
			t.Errorf("%s: an expectation without a route", name)
		}
	}
}

// The value of the session is checked before anything about the target.
func TestChangesNeedTheCSRFValue(t *testing.T) {
	s := newOffice(t)
	fill := s.prepare(t)
	p := s.sysadmin(t, "sam")
	before := s.dump(t)
	for name, e := range matrix {
		if !strings.HasPrefix(name, "POST ") {
			continue
		}
		f := url.Values{}
		for i := 0; i < len(e.form); i += 2 {
			f.Add(e.form[i], fill.Replace(e.form[i+1]))
		}
		if w := p.do("POST", fill.Replace(e.target), f); w.Code != 403 {
			t.Errorf("%s: %d", name, w.Code)
		}
	}
	if s.dump(t) != before {
		t.Error("something changed")
	}
}

func TestRoutesNeedTheirCheck(t *testing.T) {
	h := &Handler{}
	f := func(http.ResponseWriter, *http.Request) {}
	onP := func(http.ResponseWriter, *http.Request, store.Project) {}
	refused := func(name string, r func() route) {
		t.Helper()
		defer func() {
			if recover() == nil {
				t.Errorf("%s was accepted", name)
			}
		}()
		h.guard(r())
	}
	for _, r := range []route{
		{pattern: "/projects/{p}/x", level: levelProject}, {pattern: "/groups/{g}/x", level: levelGroup}, {pattern: "/x", level: levelSystem},
		{pattern: "/projects/{id}/x", level: levelUser}, {pattern: "/projects/{p}/x", level: levelUser}, {pattern: "/projects/{p}/x", level: levelPublic},
		{pattern: "/projects/", level: levelUser}, {pattern: "/groups/{id}/x", level: levelUser}, {pattern: "/groups/{rest...}", level: levelPublic},
		{pattern: "/admin", level: levelUser}, {pattern: "/admin/x", level: levelUser}, {pattern: "/admin/x/{id}", level: levelPublic},
		{pattern: "/users", level: levelUser}, {pattern: "/users/{id}/x", level: levelUser}, {pattern: "/audit", level: levelUser}, {pattern: "/audit/x", level: levelPublic},
	} {
		r.method, r.handler = "GET", f
		refused(fmt.Sprintf("%s with level %d", r.pattern, r.level), func() route { return r })
	}
	refused("a project route without {p}", func() route { return h.onProject("GET", "/x", ViewProject, onP) })
	refused("a project route with {id}", func() route { return h.onProject("GET", "/projects/{id}", ViewProject, onP) })
	refused("a system route for a project", func() route { return h.onSystem("GET", "/projects/{p}/x", f) })
	refused("a route for a project and a group", func() route { return h.onProject("GET", "/projects/{p}/x/{g}", ViewProject, onP) })
	refused("a route for a group and a project", func() route {
		return h.onGroup("GET", "/groups/{g}/{p}", ManageGroup, func(http.ResponseWriter, *http.Request, store.Group) {})
	})
	refused("an unknown action", func() route { return h.onProject("GET", "/projects/{p}/x", Action(17), onP) })
	refused("a project admin's route under /admin", func() route { return h.onProject("GET", "/admin/projects/{p}/x", ManageProject, onP) })
	h.guard(h.onProject("GET", "/projects/{p}/x", ViewProject, onP))
	h.guard(h.onProject("GET", "/admin/projects/{p}/x", SystemAdmin, onP))
	h.guard(h.onSystem("GET", "/admin/x", f))
}

// A role that ends counts at the next request of the same session.
func TestRolesAreReadOnEachRequest(t *testing.T) {
	s := newOffice(t)
	p := s.person(t, "paul", on("project", "shop", access.Admin))
	code(t, p.get("/projects/shop/members"), 200)
	sc := store.Scope{Kind: "project", ID: "shop"}
	m, err := s.st.Members(sc)
	must(t, err)
	must(t, s.st.DeleteMember(sc, m[0].ID))
	code(t, p.get("/projects/shop/members"), 404)
	code(t, p.post("/projects/shop/members", "kind", "email", "provider", "acme", "value", "x@acme.test", "role", "admin"), 404)
}

var inline = regexp.MustCompile(`(?i)<script>|<script [^>]*>[^<]|<style|\sstyle=|\son[a-z]+=|javascript:|(src|action)="?https?://`)

// checkPage finds what the Content-Security-Policy would block and fields
// without a label.
func checkPage(t *testing.T, name string, w *httptest.ResponseRecorder) {
	t.Helper()
	body := w.Body.String()
	if m := inline.FindString(body); m != "" {
		t.Errorf("%s: inline or external content %q", name, m)
	}
	for _, f := range regexp.MustCompile(`<(input|select|textarea)[^>]*>`).FindAllString(body, -1) {
		if strings.Contains(f, `type="hidden"`) || strings.Contains(f, "aria-label=") {
			continue
		}
		id := regexp.MustCompile(` id="([^"]+)"`).FindStringSubmatch(f)
		if id == nil || !strings.Contains(body, `for="`+id[1]+`"`) {
			t.Errorf("%s: no label for %s", name, f)
		}
	}
	ids := map[string]bool{}
	for _, m := range regexp.MustCompile(` id="([^"]+)"`).FindAllStringSubmatch(body, -1) {
		if ids[m[1]] {
			t.Errorf("%s: the id %s is used twice", name, m[1])
		}
		ids[m[1]] = true
	}
}

func TestPagesFitThePolicy(t *testing.T) {
	s := newOffice(t)
	fill := s.prepare(t)
	p := s.sysadmin(t, "sam")
	for name, e := range matrix {
		if strings.HasPrefix(name, "GET ") {
			checkPage(t, name, p.get(fill.Replace(e.target)))
		}
	}
	checkPage(t, "new token", p.post("/tokens", "name", "x", "days", "30"))
	checkPage(t, "adopt", p.post("/admin/adopt", "id", "stray", "name", "Stray", "group", "web"))
	js := p.get("/static/app.js")
	if js.Code != 200 || !strings.Contains(js.Header().Get("Content-Type"), "javascript") {
		t.Errorf("app.js: %d %s", js.Code, js.Header())
	}
}
