package web

import (
	"fmt"
	"html/template"
	"io/fs"
	"net/http"
	"regexp"
	"strings"
	"text/template/parse"
	"time"

	"github.com/skromesch/mcplogview-go/internal/buildinfo"
	"github.com/skromesch/mcplogview-go/internal/hub/lang"
)

const (
	languageCookie = "hub_lang"
	languageLife   = 365 * 24 * time.Hour
)

// languageOf is the language that this browser chose, or English.
func languageOf(r *http.Request) lang.Lang {
	if c, err := r.Cookie(languageCookie); err == nil {
		return lang.Of(c.Value)
	}
	return lang.English
}

// setLanguage keeps the choice in the browser and goes back to the page. It is
// for everybody, as the sign-in page has the choice as well, and changes nothing
// in the hub, so it needs no CSRF value.
func (h *Handler) setLanguage(w http.ResponseWriter, r *http.Request) {
	if !h.parseForm(w, r, h.formWait) {
		return
	}
	if h.foreign(r) {
		h.errorPage(w, r, http.StatusForbidden, msgCSRF)
		return
	}
	http.SetCookie(w, h.cookie(languageCookie, string(lang.Of(r.PostForm.Get("lang"))), "/", languageLife, http.SameSiteLaxMode))
	http.Redirect(w, r, localPath(r.PostForm.Get("next")), http.StatusSeeOther)
}

// languageChoice is one language on a page.
type languageChoice struct {
	Code, Name string
	On         bool
}

func languageChoices(now lang.Lang) (out []languageChoice) {
	for _, l := range lang.All {
		out = append(out, languageChoice{string(l), l.Name(), l == now})
	}
	return out
}

// backTo is where a choice of the language leads. The answer to a form has no
// choice: it may show what is shown only once, or what was typed. An error has
// none either, as the page for what is not found must not tell its address.
func backTo(r *http.Request, status int, data any) string {
	if d, ok := data.(loginData); ok {
		return d.Next
	}
	if !safeMethod(r) || status != http.StatusOK {
		return ""
	}
	u := *r.URL
	if q := u.Query(); q.Has("done") { // the message was shown
		q.Del("done")
		u.RawQuery = q.Encode()
	}
	return localPath(u.RequestURI())
}

var pages = parsePages()

// both is a text of a template in both languages: [[English||Hungarian]]. Each
// may have actions and elements, as long as they are complete.
var both = regexp.MustCompile(`(?s)\[\[(.*?)\|\|(.*?)\]\]`)

// inLanguage takes one language of the texts of a template. A text without a
// Hungarian version is shown in English.
func inLanguage(l lang.Lang, text string) string {
	return both.ReplaceAllStringFunc(text, func(pair string) string {
		m := both.FindStringSubmatch(pair)
		if l == lang.Hungarian && strings.TrimSpace(m[2]) != "" {
			return m[2]
		}
		return m[1]
	})
}

// parsePages makes the pages in each language. Each page has its own copy of the
// layout and the shared parts.
func parsePages() map[lang.Lang]map[string]*template.Template {
	names, err := fs.Glob(files, "templates/*.html")
	if err != nil {
		panic(err)
	}
	out := map[lang.Lang]map[string]*template.Template{}
	for _, l := range lang.All {
		add := func(t *template.Template, name string) *template.Template {
			text, err := files.ReadFile(name)
			if err != nil {
				panic(err)
			}
			return template.Must(t.Parse(inLanguage(l, string(text))))
		}
		base := template.New("").Funcs(template.FuncMap{"time": localTime, "asset": asset, "snippet": newSnippet, "version": buildinfo.ShortVersion,
			"pick": func(v any) any { return pick(l, v) }})
		add(add(base, "templates/layout.html"), "templates/parts.html")
		out[l] = map[string]*template.Template{}
		for _, n := range names {
			if n == "templates/layout.html" || n == "templates/parts.html" {
				continue
			}
			t := add(template.Must(base.Clone()), n)
			for _, part := range t.Templates() {
				if part.Tree != nil {
					pickAll(part.Tree.Root)
				}
			}
			out[l][strings.TrimPrefix(n, "templates/")] = t
		}
	}
	return out
}

// pick takes the language of a value that a template shows. This is before the
// value is escaped: a mark that somebody typed cannot take anything of the page
// with it.
func pick(l lang.Lang, v any) any {
	switch s := v.(type) {
	case string:
		return lang.Pick(l, s)
	case error:
		return lang.Pick(l, s.Error())
	}
	return v
}

// pickAll adds pick to all that a template shows.
func pickAll(n parse.Node) {
	branch := func(b *parse.BranchNode) {
		pickAll(b.List)
		if b.ElseList != nil {
			pickAll(b.ElseList)
		}
	}
	switch n := n.(type) {
	case *parse.ListNode:
		if n == nil {
			return
		}
		for _, x := range n.Nodes {
			pickAll(x)
		}
	case *parse.ActionNode:
		if len(n.Pipe.Decl) == 0 {
			name := parse.NewIdentifier("pick").SetPos(n.Pos)
			n.Pipe.Cmds = append(n.Pipe.Cmds, &parse.CommandNode{NodeType: parse.NodeCommand, Pos: n.Pos, Args: []parse.Node{name}})
		}
	case *parse.IfNode:
		branch(&n.BranchNode)
	case *parse.RangeNode:
		branch(&n.BranchNode)
	case *parse.WithNode:
		branch(&n.BranchNode)
	case *parse.TextNode, *parse.TemplateNode, *parse.CommentNode, *parse.BreakNode, *parse.ContinueNode:
	default:
		panic(fmt.Sprintf("a template has a node of the type %T", n))
	}
}
