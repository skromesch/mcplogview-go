package web

import (
	"go/ast"
	"go/parser"
	"go/token"
	"html"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode"

	"github.com/skromesch/mcplogview-go/internal/hub/access"
	"github.com/skromesch/mcplogview-go/internal/hub/lang"
	"github.com/skromesch/mcplogview-go/internal/hub/store"
)

const accents = "áéíóöőúüűÁÉÍÓÖŐÚÜŰ„"

func TestLanguageOfThePages(t *testing.T) {
	s := newSite(t)
	b := s.browser(t)
	delete(b.cookies, languageCookie)
	b.header.Set("Accept-Language", "hu") // is not what decides
	w := b.get("/login?next=%2Ftokens")
	has(t, w, `<html lang="en">`, "<h1>Sign in</h1>", `name="next" value="/tokens"`)

	// The choice is there before the sign-in and stays after it.
	redirect(t, b.do("POST", "/language", url.Values{"lang": {"hu"}, "next": {"/tokens"}}), "/tokens")
	c := b.cookies[languageCookie]
	if c.Value != "hu" || c.Path != "/" || !c.HttpOnly || !c.Secure || c.SameSite != http.SameSiteLaxMode || c.MaxAge < 300*24*3600 {
		t.Errorf("%+v", c)
	}
	has(t, b.get("/login"), `<html lang="hu">`, "<h1>Belépés</h1>")
	b.adminLogin(adminPass)
	has(t, b.get("/tokens?done=saved&x=1"), `<html lang="hu">`, "Tokenek", `name="next" value="/tokens?x=1"`, `<button type="submit" name="lang" value="en" lang="en">English</button>`)
	redirect(t, b.do("POST", "/language", url.Values{"lang": {"en"}, "next": {"/tokens"}}), "/tokens")
	w = b.get("/tokens")
	has(t, w, `<html lang="en">`, "<h1>Tokens</h1>", `<span lang="en" aria-current="true">English</span>`)
	hasNot(t, w, "Tokenek")

	for in, want := range map[string]string{"": "en", "de": "en", "<script>": "en", "hu": "hu"} {
		b.do("POST", "/language", url.Values{"lang": {in}})
		if got := b.cookies[languageCookie].Value; got != want {
			t.Errorf("%q: %q", in, got)
		}
	}
	for _, to := range []string{"//evil.example", "https://evil.example/", `/\evil.example`, ""} {
		redirect(t, b.do("POST", "/language", url.Values{"lang": {"en"}, "next": {to}}), "/")
	}
	b.header.Set("Sec-Fetch-Site", "cross-site")
	code(t, b.do("POST", "/language", url.Values{"lang": {"hu"}}), 403)
	if b.cookies[languageCookie].Value != "en" {
		t.Error("another site can set the language")
	}
}

// What is shown only once, what was typed and what is not found have no choice.
func TestNoLanguageChoice(t *testing.T) {
	s := newOffice(t)
	p := s.sysadmin(t, "sam")
	w := p.post("/tokens", "name", "laptop", "days", "30")
	code(t, w, 200)
	hasNot(t, w, "/language")
	hasNot(t, p.get("/projects/nope"), "/language")
	b := newSite(t).browser(t)
	w = b.localLogin(adminName, "wrong", "/tokens")
	code(t, w, 401)
	has(t, w, `action="/language"`, `name="next" value="/tokens"`)
}

// Every page is in English for somebody who chose nothing.
func TestEnglishPages(t *testing.T) {
	s := newOffice(t)
	p := s.sysadmin(t, "sam")
	delete(p.cookies, languageCookie)
	words := regexp.MustCompile(`(?i)\b(nincs|vagy|szerver|projekt|kulcs|napló|hiba|mappa|csoport|tagok|fut|kikapcsolva|rendben|letiltva|visszavonva|ismeretlen|igen|nem|van|vissza|token(ek|t)|skillek|pluginek|a hub szerver\w*)\b`)
	p.post("/projects/shop/plugins", "from", "later", "name", "needy")
	p.post("/tokens", "name", "laptop", "days", "30")
	p.post("/tokens/1/revoke")
	seen := 0
	for _, r := range s.routes {
		if r.method != "GET" || strings.Contains(r.pattern, "{file") || strings.Contains(r.pattern, "{provider}") {
			continue
		}
		target := strings.NewReplacer("{p}", "shop", "{g}", "web", "{$}", "").Replace(r.pattern)
		for _, q := range []string{"", "?id=web&n=0", "?name=demo&n=0", "?q=zzz"} {
			w := p.get(target + q)
			seen++
			body := html.UnescapeString(strings.ReplaceAll(w.Body.String(), ">Magyar<", "><"))
			if i := strings.IndexAny(body, accents); i >= 0 {
				t.Errorf("%s: %q", target+q, body[max(0, i-60):min(len(body), i+60)])
			}
			if m := words.FindString(body); m != "" {
				t.Errorf("%s has %q", target+q, m)
			}
		}
	}
	if seen < 60 {
		t.Errorf("only %d pages", seen)
	}
}

// sameInBoth are the texts of the templates that need no other language.
var sameInBoth = []string{"mcplogview hub", "– mcplogview hub", "Token", "token", "Lua plugin", "Git", "Port", "Skill:", "page", "split picked",
	`"opts": { "setting-name": "value" }`}

// Each text of a template is written in both languages, and each part of a pair
// is complete.
func TestEnglishStandsInForHungarian(t *testing.T) {
	const text = "<p>[[Name||Név]] [[Only English||]] [[Blank|| ]]</p>"
	if got := inLanguage(lang.Hungarian, text); got != "<p>Név Only English Blank</p>" {
		t.Error(got)
	}
	if got := inLanguage(lang.English, text); got != "<p>Name Only English Blank</p>" {
		t.Error(got)
	}
}

func TestTemplatesHaveBothLanguages(t *testing.T) {
	names, err := fs.Glob(files, "templates/*.html")
	must(t, err)
	for _, n := range names {
		b, err := files.ReadFile(n)
		must(t, err)
		for _, m := range both.FindAllStringSubmatch(string(b), -1) {
			for _, x := range m[1:] {
				if strings.Contains(x, "[[") || strings.Count(x, "{{") != strings.Count(x, "}}") || strings.Count(x, "{{if") != strings.Count(x, "{{end") || strings.Count(x, "<") != strings.Count(x, ">") {
					t.Errorf("%s: %q", n, m[0])
				}
			}
		}
		rest := both.ReplaceAllString(string(b), "")
		if strings.Contains(rest, "[[") || strings.Contains(rest, "]]") || strings.Contains(rest, "||") || strings.ContainsAny(rest, accents) {
			t.Errorf("%s has a text outside of a pair", n)
		}
		rest = regexp.MustCompile(`(?s)<code[^>]*>.*?</code>`).ReplaceAllString(rest, " ")
		rest = regexp.MustCompile(`(?s)\{\{.*?\}\}`).ReplaceAllString(rest, " ")
		texts := regexp.MustCompile(`(?s)<[^>]*>`).Split(rest, -1)
		for _, m := range regexp.MustCompile(`(?:aria-label|placeholder|title|alt)="([^"]*)"`).FindAllStringSubmatch(rest, -1) {
			texts = append(texts, m[1])
		}
		for _, x := range texts {
			if x = strings.Join(strings.Fields(html.UnescapeString(x)), " "); strings.ContainsFunc(x, unicode.IsLetter) && !slices.Contains(sameInBoth, x) {
				t.Errorf("%s: %q is in one language only", n, x)
			}
		}
	}
}

// Hungarian is only in the second argument of lang.T and the last of lang.Count.
func TestTextsOfTheCodeHaveBothLanguages(t *testing.T) {
	// Texts for a program, a log or an MCP client that look like those of a page.
	fine := regexp.MustCompile(`^"(The project was changed during the call|Host key|Permission denied|WARNING|Bearer|Content-|Cache-|Referrer-|Connection|Origin|Authorization|README|OLVASSEL|SSH|Docker|Sec-Fetch|PuTTY|Retry-After|(ok|bad|x|unknown|changed|trusted)"$)`)
	sentence := regexp.MustCompile(`^"[A-Z][a-z].*`)
	shown := map[string]bool{"Text": true, "State": true, "Note": true, "Title": true, "Button": true, "Error": true, "Msg": true, "Label": true, "NewLabel": true, "Sub": true, "Find": true, "Empty": true}
	verbs := regexp.MustCompile(`%[^%]*?[a-zA-Z]`)
	for _, dir := range []string{".", "../project", "../hubcli", "../mcpapi", "../oidc", "../store"} {
		names, err := filepath.Glob(dir + "/*.go")
		must(t, err)
		for _, n := range names {
			if strings.HasSuffix(n, "_test.go") {
				continue
			}
			set := token.NewFileSet()
			f, err := parser.ParseFile(set, n, nil, 0)
			must(t, err)
			text := func(x ast.Expr) {
				if l, ok := x.(*ast.BasicLit); ok && l.Kind == token.STRING && strings.ContainsFunc(l.Value, unicode.IsLetter) && !fine.MatchString(l.Value) {
					t.Errorf("%s: %s is in one language only", set.Position(l.Pos()), l.Value)
				}
			}
			ast.Inspect(f, func(x ast.Node) bool {
				switch x := x.(type) {
				case *ast.ImportSpec:
					return false
				case *ast.KeyValueExpr:
					if k, ok := x.Key.(*ast.Ident); ok && shown[k.Name] {
						text(x.Value)
					}
				case *ast.AssignStmt:
					for i, to := range x.Lhs {
						if e, ok := to.(*ast.SelectorExpr); ok && shown[e.Sel.Name] && len(x.Lhs) == len(x.Rhs) {
							text(x.Rhs[i])
						}
					}
				case *ast.BasicLit:
					if x.Kind == token.STRING && sentence.MatchString(x.Value) && dir != "../hubcli" {
						text(x)
					}
				}
				if c, ok := x.(*ast.CallExpr); ok {
					if e, ok := c.Fun.(*ast.SelectorExpr); ok {
						if p, ok := e.X.(*ast.Ident); ok && p.Name == "lang" && (e.Sel.Name == "T" || e.Sel.Name == "Count") {
							en, isText := c.Args[len(c.Args)-2].(*ast.BasicLit)
							hu, isToo := c.Args[len(c.Args)-1].(*ast.BasicLit)
							if isText && isToo {
								a, b := verbs.FindAllString(en.Value, -1), verbs.FindAllString(hu.Value, -1)
								if strings.ContainsAny(en.Value, accents) || len(a) != len(b) || strings.Contains(strings.Join(a, ""), "%s") || strings.Contains(strings.Join(a, ""), "%d") {
									t.Errorf("%s: %s", set.Position(c.Pos()), en.Value)
								}
							}
							return false
						}
					}
				}
				if l, ok := x.(*ast.BasicLit); ok && l.Kind == token.STRING && strings.ContainsAny(l.Value, accents) {
					t.Errorf("%s: %s is in one language only", set.Position(l.Pos()), l.Value)
				}
				return true
			})
		}
	}
}

// A mark in a text of somebody changes neither the page nor what is escaped.
func TestMarksInTexts(t *testing.T) {
	s := newOffice(t)
	bad := lang.T("<b>x</b>", `"><script>alert(1)</script>`) + strings.TrimRight(lang.T("", ""), "\ufdd2") + "<i>"
	must(t, s.st.Audit(store.AuditRow{User: bad, Project: "shop", Action: bad, Args: bad, Result: bad}))
	p := s.person(t, "paul", on("project", "shop", access.Admin))
	for _, l := range lang.All {
		p.cookies[languageCookie].Value = string(l)
		r := httptest.NewRequest("GET", "/projects/shop/audit", nil)
		for _, c := range p.cookies {
			r.AddCookie(c)
		}
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		code(t, w, 200)
		if b := w.Body.String(); strings.Contains(b, "<script>a") || strings.Contains(b, "<b>x") || strings.Contains(b, "<i>") || !strings.Contains(b, "</html>") {
			t.Errorf("%s: %s", l, b)
		}
	}
}

// Marks that somebody types are taken out, and cost no time.
func TestTypedMarks(t *testing.T) {
	s := newOffice(t)
	p := s.sysadmin(t, "sam")
	start := time.Now()
	code(t, p.post("/tokens", "name", strings.Repeat("\ufdd0", 180<<10/3), "days", "30"), 400)
	w := p.post("/tokens", "name", "lap\ufdd0a\ufdd1b\ufdd2top", "days", "30")
	code(t, w, 200)
	has(t, w, "lapabtop")
	hasNot(t, p.get("/projects/shop/sources?q=%EF%B7%90x"), "\ufdd0")
	if d := time.Since(start); d > 5*time.Second {
		t.Error(d)
	}
}
