package web

import (
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/skromesch/mcplogview-go/internal/hub/access"
)

// Every page below a project says in its details which project it is about. The
// routes come from the handler, so a new page cannot be forgotten.
func TestEveryProjectPageNamesTheProject(t *testing.T) {
	const here, title = `<a href="/projects/shop">Shop</a>`, "<h1>Shop</h1>"
	pages := 0
	for _, r := range newOffice(t).routes {
		if !strings.Contains(r.pattern, "{p}") {
			continue
		}
		name := r.method + " " + r.pattern
		e, ok := matrix[name]
		if !ok {
			t.Errorf("%s: no target", name)
			continue
		}
		// Forms are also sent without what confirms them, and empty.
		var confirm []string
		for i := 0; i < len(e.form); i += 2 {
			if e.form[i] != "confirm" {
				confirm = append(confirm, e.form[i], e.form[i+1])
			}
		}
		forms := [][]string{e.form, confirm, nil}
		if r.method == "GET" {
			forms = forms[:1]
		}
		for _, form := range forms {
			s := newOffice(t)
			fill := s.prepare(t)
			p := s.sysadmin(t, "sam")
			target := fill.Replace(e.target)
			w := p.get(target)
			if r.method == "POST" {
				form = slices.Clone(form)
				for i := range form {
					form[i] = fill.Replace(form[i])
				}
				w = p.post(target, form...)
			}
			body := w.Body.String()
			if strings.Contains(body, "<h1>Rendszer</h1>") {
				continue // a refused move: the page of all projects
			}
			if !strings.Contains(body, "<main") || strings.Contains(body, "<h1>Hiba</h1>") {
				if r.method == "GET" {
					t.Errorf("%s: %d, no page", name, w.Code)
				}
				continue // a redirect, a fragment or an error
			}
			pages++
			if d := detailOf(t, w).Body.String(); !strings.Contains(d, here) && !strings.Contains(d, title) {
				t.Errorf("%s: %d, does not name the project", name, w.Code)
			}
			has(t, w, `<a class="rail-here" href="/projects/shop">Shop</a>`)
		}
	}
	if pages < 35 {
		t.Errorf("only %d pages", pages)
	}
}

func TestConfirmationsNameTheProject(t *testing.T) {
	s := newOffice(t)
	fill := s.prepare(t)
	p := s.sysadmin(t, "sam")
	for _, c := range [][]string{
		{srcURL + "/delete", "digest", "CONFIG", "id", "web", "n", "0"},
		{plugURL + "/delete", "digest", "CONFIG", "name", "demo"},
		{skillURL + "/delete", "digest", "SKILL", "id", "web"},
		{"/projects/shop/keys/delete", "name", "spare"},
	} {
		for i := range c {
			c[i] = fill.Replace(c[i])
		}
		w := p.post(c[0], c[1:]...)
		code(t, w, 200)
		has(t, w, "Mégse", "<title>Shop: ")
		has(t, detailOf(t, w), `<a href="/projects/shop">Shop</a>`)
	}
}

func TestProjectAuditHasItsOwnName(t *testing.T) {
	s := newOffice(t)
	p := s.sysadmin(t, "sam")
	w := p.get("/projects/shop/audit")
	has(t, w, "<h1>Projekt naplója</h1>", `aria-current="page">Projekt naplója</a>`, `<a href="/audit">Napló</a>`)
}

func TestNewItemKeepsTheFilter(t *testing.T) {
	s := newOffice(t)
	s.prepare(t)
	p := s.sysadmin(t, "sam")
	for _, base := range []string{srcURL, plugURL} {
		w := p.get(base + "?q=a+b")
		has(t, w, `href="`+base+`/new?q=a+b"`, `data-base="`+base+`"`)
		has(t, p.get(base+"/new?q=a+b"), `name="q" value="a b"`)
	}
	has(t, p.get("/projects/shop"), `data-base="/"`)
}

// The start page tells what the list tells, by the same rule.
func TestHomeListsProjectsWithProblems(t *testing.T) {
	s := newOffice(t)
	s.key(t, "shop", "deploy")
	s.sources(t, "shop", sshSource("web"), sshSource("bad", "user", "a b"))
	s.broken(t, "blog", "{")
	s.broken(t, "vault", "{")
	admin := detailOf(t, s.person(t, "gus", on("group", "web", access.Admin)).get("/"))
	has(t, admin, "Ahol gond van", `href="/projects/shop"`, "1 figyelmeztetés", `href="/projects/blog"`, "hiba")
	hasNot(t, admin, "Vault")

	w := s.person(t, "rita", on("project", "shop", access.Reader)).get("/")
	code(t, w, 200)
	hasNot(t, w, "Ahol gond van", "figyelmeztetés", "Blog", "Vault", "bad")
	// The list tells a reader that a project does not work, and no more.
	w = s.person(t, "rob", on("project", "blog", access.Reader)).get("/")
	has(t, detailOf(t, w), "Ahol gond van", "Blog", "hiba")
	hasNot(t, w, "JSON", "Shop", "Vault")
	w = s.person(t, "nora").get("/")
	hasNot(t, w, "Ahol gond van")
}

func TestInvalidSourceShowsItsProblemOnce(t *testing.T) {
	s := newOffice(t)
	s.key(t, "shop", "deploy")
	s.sources(t, "shop", sshSource("web", "user", "a b"))
	d := detailOf(t, s.sysadmin(t, "sam").get(srcURL+"?id=web")).Body.String()
	const reason = "A felhasználónév hiányzik vagy érvénytelen."
	if n := strings.Count(d, reason); n != 1 {
		t.Errorf("told %d times", n)
	}
	if !regexp.MustCompile(`<span class="status bad">nem működik</span> <span class="bad">` + reason).MatchString(d) {
		t.Error("the reason is not beside the state")
	}
}

func TestPluginWarningIsBesideTheButton(t *testing.T) {
	s := newOffice(t)
	s.prepare(t)
	d := detailOf(t, s.sysadmin(t, "sam").get(plugURL+"?name=demo")).Body.String()
	const warning = "Csak olyat telepíts, amelynek a tartalmát átnézted."
	button, warn, fold := strings.Index(d, ">Szinkronizálás</button>"), strings.Index(d, warning), strings.Index(d, "<details")
	if button < 0 || warn < button || fold < warn || strings.Count(d, warning) != 1 {
		t.Errorf("button %d, warning %d, details %d", button, warn, fold)
	}
}

func TestNewTokenComesFirst(t *testing.T) {
	s := newOffice(t)
	one := s.person(t, "rita", on("project", "shop", access.Reader)).post("/tokens", "name", "x", "days", "30")
	has(t, one, "<details open><summary>Bekötés: shop</summary>")
	w := s.sysadmin(t, "sam").post("/tokens", "name", "x", "days", "30")
	has(t, w, "<details><summary>Bekötés: shop</summary>", "<details><summary>Bekötés: blog</summary>")
	hasNot(t, w, "<details open>")
	if b := w.Body.String(); strings.Index(b, ">mlv_") > strings.Index(b, "<details><summary>Bekötés") {
		t.Error("the token is not first")
	}
}

func TestUnknownAddress(t *testing.T) {
	s := newOffice(t)
	p := s.person(t, "rita", on("project", "shop", access.Reader))
	for _, target := range []string{"/nothing", "/projects", "/projects/shop/nothing", "/admin/nothing"} {
		w := p.get(target)
		code(t, w, 404)
		has(t, w, `<a class="button" href="/">Vissza a projektekhez</a>`, "Kilépés")
		hasNot(t, w, "Új belépés")
	}
	// Whether there is something behind an address does not show.
	hidden, unknown := p.get("/projects/vault/sources"), p.get("/projects/nope/sources")
	code(t, hidden, 404)
	if hidden.Body.String() != unknown.Body.String() || hidden.Body.String() != p.get("/projects/nope/nothing").Body.String() {
		t.Error("the answers differ")
	}
	w := s.browser(t).get("/nothing")
	code(t, w, 404)
	has(t, w, "Új belépés")
	hasNot(t, w, "Kilépés")
}

// Each class of a page is one of a style sheet, or picks rows for the script (data-rows).
func TestClassesAreDefined(t *testing.T) {
	var css string
	for _, name := range []string{"components.css", "app.css"} {
		b, err := files.ReadFile("static/" + name)
		must(t, err)
		css += string(b)
	}
	list, err := files.ReadDir("templates")
	must(t, err)
	for _, f := range list {
		b, err := files.ReadFile("templates/" + f.Name())
		must(t, err)
		text := regexp.MustCompile(`\{\{.*?\}\}`).ReplaceAllString(string(b), " ")
		for _, m := range regexp.MustCompile(` class="([^"]*)"`).FindAllStringSubmatch(text, -1) {
			for _, c := range strings.Fields(m[1]) {
				if !regexp.MustCompile(`\.`+c+`\b`).MatchString(css) && !strings.Contains(string(b), ` data-rows="#others .`+c+`"`) {
					t.Errorf("%s: no rule for the class %s", f.Name(), c)
				}
			}
		}
	}
}

func TestLinksToProblemsFollowTheFilter(t *testing.T) {
	s := newOffice(t)
	s.broken(t, "blog", "{")
	w := s.sysadmin(t, "sam").get("/?q=blo")
	has(t, detailOf(t, w), "data-keep", `href="/projects/blog?q=blo"`)
	// On phones they are first, for the keyboard and screen readers as well:
	// once before the list, once after it, and app.css shows one of the two.
	body := w.Body.String()
	first, list, second := strings.Index(body, `class="problems first"`), strings.Index(body, `class="list"`), strings.Index(body, `class="problems"`)
	if first < 0 || first > list || list > second {
		t.Errorf("problems at %d and %d, the list at %d", first, second, list)
	}
	if n := strings.Count(body, `href="/projects/blog?q=blo"`); n != 3 { // with the list
		t.Errorf("%d links", n)
	}
	hasNot(t, s.person(t, "rita", on("project", "shop", access.Reader)).get("/"), "problems")
}
