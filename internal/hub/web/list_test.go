package web

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/skromesch/mcplogview-go/internal/hub/access"
	"github.com/skromesch/mcplogview-go/internal/hub/store"
)

// detailOf is the page without its list, whose items hold texts for the filter.
func detailOf(t *testing.T, w *httptest.ResponseRecorder) *httptest.ResponseRecorder {
	t.Helper()
	_, detail, ok := strings.Cut(w.Body.String(), `id="detail"`)
	if !ok {
		t.Fatalf("no details: %s", w.Body)
	}
	return &httptest.ResponseRecorder{Code: w.Code, Body: bytes.NewBufferString(detail)}
}

var itemTag = regexp.MustCompile(`(?s)<li([^>]*)><a class="item" href="([^"]*)"([^>]*)>.*?</li>`)

// shown are the names of the items that the filter leaves, selected those that
// are marked.
func shown(w *httptest.ResponseRecorder) (names, selected []string) {
	for _, m := range itemTag.FindAllStringSubmatch(w.Body.String(), -1) {
		u, _ := url.Parse(strings.ReplaceAll(m[2], "&amp;", "&"))
		name := u.Query().Get("id") + u.Query().Get("name")
		if name == "" {
			name = strings.TrimPrefix(u.Path, "/projects/")
		}
		if !strings.Contains(m[1], "hidden") {
			names = append(names, name)
		}
		if strings.Contains(m[3], `aria-current="true"`) {
			selected = append(selected, name)
		}
	}
	return names, selected
}

func TestGroupSources(t *testing.T) {
	for _, c := range []struct{ ids, hosts, want []string }{
		{[]string{"north-web", "north-db", "south-web", "south-db"}, []string{"a", "a", "b", "b"}, []string{"north", "north", "south", "south"}},
		{[]string{"web", "db", "mail", "solo-x"}, []string{"a", "a", "b", ""}, []string{"a", "a", rest, rest}},
		{[]string{"-x", "-y", "x-", "x-", ""}, []string{"", "", "", "", ""}, []string{rest, rest, rest, rest, rest}},
		{nil, nil, nil},
	} {
		got, pre := groupSources(c.ids, c.hosts)
		if !slices.Equal(got, c.want) {
			t.Errorf("%q: %q, want %q", c.ids, got, c.want)
		}
		for i, n := range pre {
			if n > 0 && c.ids[i][:n] != got[i]+c.ids[i][n-1:n] {
				t.Errorf("%q: prefix of %d", c.ids[i], n)
			}
		}
	}
}

func TestListFilterAndSelection(t *testing.T) {
	s := newOffice(t)
	s.key(t, "shop", "deploy")
	s.sources(t, "shop", sshSource("north-web"), sshSource("north-db", "disabled", true), sshSource("south-web", "host", "10.0.0.7"), sshSource("south-db"), sshSource("north-web", "label", "Twin"))
	p := s.person(t, "paul", on("project", "shop", access.Admin))
	for _, c := range []struct {
		query          string
		want, selected []string
	}{
		{"", []string{"north-web", "north-db", "north-web", "south-web", "south-db"}, nil},
		{"?q=north", []string{"north-web", "north-db", "north-web"}, nil},
		{"?q=+WEB++sou+", []string{"south-web"}, nil},
		{"?q=10.0.0.7", []string{"south-web"}, nil},
		{"?q=kikapcsolva", []string{"north-db"}, nil},
		{"?q=nothing", nil, nil},
		{"?q=south&id=south-db&n=3", []string{"south-web", "south-db"}, []string{"south-db"}},
		{"?id=north-web&n=4", []string{"north-web", "north-db", "north-web", "south-web", "south-db"}, []string{"north-web"}},
	} {
		w := p.get(srcURL + c.query)
		code(t, w, 200)
		checkPage(t, c.query, w)
		got, selected := shown(w)
		if !slices.Equal(got, c.want) || !slices.Equal(selected, c.selected) {
			t.Errorf("%s: %q and %q", c.query, got, selected)
		}
		if n := strings.Count(w.Body.String(), "<h1"); n != 1 {
			t.Errorf("%s: %d first headings", c.query, n)
		}
	}
	has(t, detailOf(t, p.get(srcURL+"?id=north-web&n=4")), "Twin")
	// Links keep the filter, and the filter keeps the selection.
	w := p.get(srcURL + "?q=south&id=south-db&n=3")
	has(t, w, `href="`+srcURL+`?id=south-web&n=2&q=south"`, `<input type="hidden" name="id" value="south-db">`, `<a href="`+srcURL+`?q=south">Vissza a listához</a>`)
	// The text of the filter is text.
	w = p.get(srcURL + "?q=" + url.QueryEscape(`"><script>x`) + strings.Repeat("%F0%9F%98%80", 5000) + "%FF")
	code(t, w, 200)
	checkPage(t, "a wild filter", w)
	for _, q := range []string{"?id=nope", "?id=", "?n=0", "?id=nope&n=0"} {
		code(t, p.get(srcURL+q), 404)
	}
	code(t, p.get(skillURL+"?id=nope"), 404)
	code(t, p.get(plugURL+"?name=nope"), 404)
	code(t, p.get(plugURL+"?n=0"), 404)
	code(t, s.sysadmin(t, "sam").get("/users?id=nope"), 404)
}

// A form on the page of an item leads back to it; others lead to the list.
func TestChangesReturnToTheItem(t *testing.T) {
	s := newOffice(t)
	s.key(t, "shop", "deploy")
	s.pluginFile(t, "demo", echoPlugin("e"))
	s.broken(t, "shop", `{"plugins":[{"name":"demo"}],"sources":[{"type":"ssh","id":"web","label":"Web","host":"127.0.0.1","port":1,"user":"app","identityFile":"ssh/keys/deploy","path":"/x"}]}`)
	p := s.sysadmin(t, "sam")
	rita := s.person(t, "rita")
	stay := []string{"stay", "1", "q", "w b"}
	redirect(t, p.post(srcURL+"/disabled", append(stay, "digest", s.digest(t, "shop"), "id", "web", "n", "0", "value", "1")...), srcURL+"?done=source-disabled&id=web&n=0&q=w+b")
	redirect(t, p.post(plugURL+"/disabled", append(stay, "digest", s.digest(t, "shop"), "name", "demo", "value", "1")...), plugURL+"?done=plugin-disabled&name=demo&q=w+b")
	redirect(t, p.post(skillURL+"/edit", append(stay, "digest", "", "id", "web", "text", "x")...), skillURL+"?done=skill-saved&id=web&q=w+b")
	redirect(t, p.post("/users/"+rita.user.ID+"/disabled", "stay", "1", "value", "1"), "/users?done=saved&id="+url.QueryEscape(rita.user.ID))
	w := p.post(srcURL+"/delete", append(stay, "digest", s.digest(t, "shop"), "id", "web", "n", "0")...)
	has(t, w, `name="stay" value="1"`, `name="q" value="w b"`, `href="`+srcURL+`?id=web&n=0&q=w+b">Mégse`)
	redirect(t, p.post(srcURL+"/delete", append(stay, "digest", s.digest(t, "shop"), "id", "web", "n", "0", "confirm", "yes")...), srcURL+"?done=source-deleted&q=w+b")
	// A refusal shows the item with the reason.
	s.sources(t, "shop", sshSource("web"), sshSource("db"))
	w = p.post(srcURL+"/disabled", append(stay, "digest", "old", "id", "db", "n", "1", "value", "1")...)
	code(t, w, 409)
	if _, selected := shown(w); !slices.Equal(selected, []string{"db"}) {
		t.Errorf("selected %q", selected)
	}
}

// What a reader may not see is not to be guessed either: not by the filter, by
// an address, by the groups or by a number.
func TestReaderCannotProbeForHiddenThings(t *testing.T) {
	s := newOffice(t)
	s.key(t, "shop", "deploy")
	s.sources(t, "shop", sshSource("off", "disabled", true, "host", "10.1.2.9"), sshSource("web", "host", "10.1.2.3", "hint", "Secret hint", "path", "/opt/x.log"), sshSource("mail", "host", "10.1.2.3"), sshSource("bad", "user", "a b"), sshSource("web", "label", "Twin"))
	p := s.person(t, "rita", on("project", "shop", access.Reader))
	for _, q := range []string{"10.1.2", "secret", "opt", "app", "deploy", "ssh", "kikapcsolva", "nem működik", "off", "bad", "twin"} {
		w := p.get(srcURL + "?q=" + url.QueryEscape(q))
		code(t, w, 200)
		if got, _ := shown(w); len(got) != 0 {
			t.Errorf("%q finds %q", q, got)
		}
	}
	if got, _ := shown(p.get(srcURL + "?q=about+web")); !slices.Equal(got, []string{"web"}) {
		t.Errorf("found %q", got)
	}
	unknown := p.get(srcURL + "?id=nope")
	code(t, unknown, 404)
	for _, q := range []string{"?id=off", "?id=bad", "?id=off&n=0", "?n=0", "?id=&n=3"} {
		if w := p.get(srcURL + q); w.Code != 404 || w.Body.String() != unknown.Body.String() {
			t.Errorf("%s: %d", q, w.Code)
		}
	}
	w := p.get(srcURL + "?id=web&n=4")
	code(t, w, 200)
	hasNot(t, w, "Twin", "n=1", "10.1.2", "Összesen", "nem működik", "kikapcsolva")
	has(t, p.get(srcURL), "Szűrés 2 forrás között")
	// The list of projects, too, has only one's own.
	for _, target := range []string{"/", "/projects/shop"} {
		w := p.get(target + "?q=blog")
		if got, _ := shown(w); len(got) != 0 || strings.Contains(w.Body.String(), "Blog") || !strings.Contains(w.Body.String(), "Szűrés 1 projekt között") {
			t.Errorf("%s: %q", target, got)
		}
	}
	code(t, p.get("/projects/blog?q=x"), 404)
}

// Each page of the split view marks its item and has the way back to the list.
func TestSelectedItemOfEachList(t *testing.T) {
	s := newOffice(t)
	fill := s.prepare(t)
	p := s.sysadmin(t, "sam")
	user := fill.Replace("USER")
	for target, want := range map[string]string{
		"/projects/shop": "shop", srcURL + "?id=web&n=0": "web", srcURL + "/edit?id=web&n=0": "web", srcURL + "/new": "",
		plugURL + "?name=demo": "demo", plugURL + "/edit?name=demo": "demo", plugURL + "/new": "",
		skillURL + "?id=web": "web", skillURL + "/edit?id=web": "web", "/users?id=" + user: user,
	} {
		w := p.get(target)
		code(t, w, 200)
		_, selected := shown(w)
		if got := strings.Join(selected, ","); got != want {
			t.Errorf("%s: %q is selected", target, got)
		}
		has(t, w, "Vissza a listához", `class="split picked"`, `<a class="skip" href="#detail">`)
		if n := strings.Count(w.Body.String(), "<h1"); n != 1 {
			t.Errorf("%s: %d first headings", target, n)
		}
	}
}

func TestOneMainButtonAndHeadingPerPage(t *testing.T) {
	s := newOffice(t)
	fill := s.prepare(t)
	p := s.sysadmin(t, "sam")
	targets := []string{"/login", "/nothing", srcURL + "?id=web", plugURL + "?name=demo", plugURL + "?name=orders", skillURL + "?id=web", "/users?id=" + fill.Replace("USER")}
	for name, e := range matrix {
		if strings.HasPrefix(name, "GET ") {
			targets = append(targets, fill.Replace(e.target))
		}
	}
	for _, target := range targets {
		body := p.get(target).Body.String()
		if n := len(regexp.MustCompile(`class="[^"]*\bprimary\b`).FindAllString(body, -1)); n > 1 {
			t.Errorf("%s: %d main buttons", target, n)
		}
		if n := strings.Count(body, "<h1"); n != 1 && target != "/login" {
			t.Errorf("%s: %d first headings", target, n)
		}
		if strings.Count(body, "<main") != 1 && target != "/login" {
			t.Errorf("%s: no main part", target)
		}
	}
}

func TestLongNamesAndBrokenProjects(t *testing.T) {
	s := newOffice(t)
	long := strings.Repeat("x", 64)
	must(t, s.st.RenameProject("shop", long))
	s.broken(t, "blog", "{")
	p := s.sysadmin(t, "sam")
	w := p.get("/")
	has(t, w, long, "hiba")
	if got, _ := shown(p.get("/?q=hiba")); !slices.Equal(got, []string{"blog"}) {
		t.Errorf("the broken ones are %q", got)
	}
	for _, page := range []string{"", "/sources", "/plugins", "/skills"} {
		w := p.get("/projects/blog" + page)
		code(t, w, http.StatusOK)
		has(t, w, "hibás JSON")
	}
	// An address of an item that cannot be looked up is no reason for a 404.
	code(t, p.get("/projects/blog/sources?id=web&n=0"), 200)
}

// The detail addresses of the lists, for the same people as the matrix.
var details = map[string][]expectation{
	"GET /projects/{p}": {{"/projects/shop?q=x", nil, [7]int{303, 404, 200, 200, 200, 200, 200}}},
	"GET /projects/{p}/sources": {
		{"/projects/shop/sources?id=web&n=0", nil, [7]int{303, 404, 200, 200, 200, 200, 200}},
		{"/projects/shop/sources?id=off&n=1", nil, [7]int{303, 404, 404, 200, 404, 200, 200}},
		{"/projects/shop/sources?q=x", nil, [7]int{303, 404, 200, 200, 200, 200, 200}},
	},
	"GET /projects/{p}/plugins": {{"/projects/shop/plugins?name=demo&n=0", nil, [7]int{303, 404, 403, 200, 403, 200, 200}}},
	"GET /projects/{p}/skills":  {{"/projects/shop/skills?id=web", nil, [7]int{303, 404, 403, 200, 403, 200, 200}}},
	"GET /users":                {{"/users?id=USER", nil, [7]int{303, 403, 403, 403, 403, 403, 200}}},
}

func TestDetailMatrix(t *testing.T) {
	s := newOffice(t)
	fill := s.prepare(t)
	s.broken(t, "shop", strings.Replace(s.file(t, "shop"), `"sources":[`, `"sources":[{"type":"ssh","id":"web","label":"W","host":"10.0.0.5","user":"app","identityFile":"ssh/keys/deploy","path":"/x"},{"type":"local","id":"off","label":"O","path":"/y","disabled":true},`, 1))
	var people []*person
	for _, who := range personas {
		people = append(people, s.persona(t, who))
	}
	for name, list := range details {
		if _, ok := matrix[name]; !ok {
			t.Errorf("%s is no route", name)
		}
		for _, e := range list {
			for i, who := range personas {
				p := people[i]
				w := p.get(fill.Replace(e.target))
				if w.Code != e.want[i] {
					t.Errorf("%s, %s: %d, want %d", e.target, who, w.Code, e.want[i])
				}
				if w.Code == 404 {
					if u := p.get(strings.Replace(fill.Replace(e.target), "/shop", "/nope", 1)); u.Code != 404 || u.Body.String() != w.Body.String() {
						t.Errorf("%s, %s: differs from an unknown project", e.target, who)
					}
				}
			}
		}
	}
}

func TestConfirmationKeepsTheProjectsNavigation(t *testing.T) {
	s := newOffice(t)
	s.prepare(t)
	p := s.person(t, "paul", on("project", "shop", access.Admin))
	w := p.post("/projects/shop/keys/delete", "name", "spare")
	code(t, w, 200)
	has(t, w, `<a href="/projects/shop/keys" class="on" aria-current="page">`)
	hasNot(t, w, "/projects/shop/settings") // not theirs
	g := s.person(t, "gus", on("group", "web", access.Admin))
	rules, err := s.st.Members(store.Scope{Kind: "group", ID: "web"})
	must(t, err)
	w = g.post(fmt.Sprintf("/groups/web/members/%d/delete", rules[len(rules)-1].ID))
	code(t, w, 200)
	hasNot(t, w, "rail-title")
}
