package web

import (
	"net/http"
	"net/url"
	"strings"
	"unicode/utf8"

	"github.com/skromesch/mcplogview-go/internal/hub/lang"
)

// maxFilter is how much of a filter counts, in characters.
const maxFilter = 200

// listView is the list beside the details of one of its items; the template
// list-column shows it. The filter is in the address, so it also works without
// a script. It looks at nothing but the Text of the items.
type listView struct {
	lang   lang.Lang
	Title  string // of the page without a selection
	Find   string // label of the filter
	Base   string // address without a selection
	Action string // where the filter goes; Base unless the selection is in the path
	Keep   []field
	Q      string
	Picked bool // the page is about one item, or about a new one

	New, NewLabel string // address of the button for a new item; the text also for those of the groups
	Empty         string // text of a list without items
	Groups        []*listGroup
	Total, Found  int
}

type listGroup struct {
	Name string
	URL  string // for those who may manage the group
	New  string // address of the form for a new item of this group
	// Empty stands for a group without items.
	Empty  string
	Items  []listItem
	Found  int
	Hidden bool
}

type listItem struct {
	Pre, Name string // Pre is the part of the name that the group has in common
	Sub       string // second line
	Note      string // at the end of the line
	Dot       string // class of the mark; "" for none
	State     string // what the mark means, for those who do not see it
	URL       string
	On        bool // selected
	Hidden    bool // by the filter
	Text      string
}

// newList begins the list of the page at base.
func newList(r *http.Request, base, title string) *listView {
	return &listView{Title: title, Base: base, Action: base, Q: filterOf(r), lang: languageOf(r)}
}

// values are the query of a page, or the form that was sent to it.
func values(r *http.Request) url.Values {
	if safeMethod(r) {
		return r.URL.Query()
	}
	return r.PostForm
}

func filterOf(r *http.Request) string {
	q := strings.TrimSpace(lang.Drop(strings.ToValidUTF8(values(r).Get("q"), "")))
	if utf8.RuneCountInString(q) > maxFilter {
		q = string([]rune(q)[:maxFilter])
	}
	return q
}

// address is base with the parameters kv, and with the filter q if there is one.
func address(base, q string, kv ...string) string {
	v := url.Values{}
	for i := 0; i < len(kv); i += 2 {
		v.Set(kv[i], kv[i+1])
	}
	if q != "" {
		v.Set("q", q)
	}
	if len(v) == 0 {
		return base
	}
	return base + "?" + v.Encode()
}

// at is the address of the page with the parameters kv and the filter.
func (l *listView) at(kv ...string) string { return address(l.Base, l.Q, kv...) }

// At is the address of the item with the id.
func (l *listView) At(id string) string { return l.at("id", id) }

// Back is the address of the list alone.
func (l *listView) Back() string { return l.at() }

// pick names the selected item for the filter's form.
func (l *listView) pick(kv ...string) {
	l.Picked = true
	for i := 0; i < len(kv); i += 2 {
		l.Keep = append(l.Keep, field{kv[i], kv[i+1]})
	}
}

// done counts the items and hides those that the filter leaves out.
func (l *listView) done() *listView {
	words := strings.Fields(strings.ToLower(l.Q))
	for _, g := range l.Groups {
		for i := range g.Items {
			text := strings.ToLower(lang.Pick(l.lang, g.Items[i].Text))
			for _, w := range words {
				g.Items[i].Hidden = g.Items[i].Hidden || !strings.Contains(text, w)
			}
			if !g.Items[i].Hidden {
				g.Found++
			}
		}
		g.Hidden = g.Found == 0 && len(words) > 0
		l.Total += len(g.Items)
		l.Found += g.Found
	}
	return l
}

// problems are the items whose mark is a warning or an error, also those that the
// filter hides. They tell no more than the list does.
func (l *listView) problems() (out []listItem) {
	for _, g := range l.Groups {
		for _, it := range g.Items {
			if it.Dot == "bad" || it.Dot == "warn" {
				out = append(out, it)
			}
		}
	}
	return out
}

// rest is the group of the sources that have nothing in common with others.
var rest = lang.T("More sources", "További források")

// groupSources gives each source the name of its group: the first part of its
// id if another source has the same, otherwise its host if that is shared. pre
// is the length of the part that the ids of the group have in common.
func groupSources(ids, hosts []string) (names []string, pre []int) {
	first := make([]string, len(ids))
	prefixes, places := map[string]int{}, map[string]int{}
	for i, id := range ids {
		if n := strings.IndexAny(id, "-_./:"); n > 0 && n < len(id)-1 {
			first[i] = id[:n]
			prefixes[first[i]]++
		}
	}
	for i := range ids {
		if prefixes[first[i]] < 2 {
			first[i] = ""
			places[hosts[i]]++
		}
	}
	for i := range ids {
		switch {
		case first[i] != "":
			names, pre = append(names, first[i]), append(pre, len(first[i])+1)
		case hosts[i] != "" && places[hosts[i]] > 1:
			names, pre = append(names, hosts[i]), append(pre, 0)
		default:
			names, pre = append(names, rest), append(pre, 0)
		}
	}
	return names, pre
}

// sourceItems puts the items of sources into groups, in the order of the file.
// Those without a group come last.
func (l *listView) sourceItems(items []listItem, hosts []string) {
	ids := make([]string, len(items))
	for i := range items {
		ids[i] = items[i].Name
	}
	names, pre := groupSources(ids, hosts)
	groups := map[string]*listGroup{}
	for i, it := range items {
		it.Pre, it.Name = it.Name[:pre[i]], it.Name[pre[i]:]
		g := groups[names[i]]
		if g == nil {
			g = &listGroup{Name: names[i]}
			groups[names[i]] = g
			if g.Name != rest {
				l.Groups = append(l.Groups, g)
			}
		}
		g.Items = append(g.Items, it)
	}
	if g := groups[rest]; g != nil {
		l.Groups = append(l.Groups, g)
		if len(l.Groups) == 1 {
			g.Name = ""
		}
	}
}

// doneAt is done for a form that may have come from the page of an item: with
// the field stay the browser goes back to that item, which kv names, and the
// list keeps its filter.
func doneAt(w http.ResponseWriter, r *http.Request, base, what string, kv ...string) {
	if r.PostForm.Get("stay") == "" {
		done(w, r, base, what)
		return
	}
	http.Redirect(w, r, address(base, filterOf(r), append(kv, "done", what)...), http.StatusSeeOther)
}

// kept are the fields that a confirmation passes on for doneAt.
func kept(r *http.Request) (out []field) {
	if r.PostForm.Get("stay") != "" {
		out = append(out, field{"stay", "1"})
		if q := filterOf(r); q != "" {
			out = append(out, field{"q", q})
		}
	}
	return out
}

// snippet is a text to copy with the title above it.
type snippet struct{ Title, Text string }

func newSnippet(title, text string) snippet { return snippet{title, text} }
