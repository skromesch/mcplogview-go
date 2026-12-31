package web

import (
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/skromesch/mcplogview-go/internal/hub/access"
	"github.com/skromesch/mcplogview-go/internal/hub/store"
)

// treePlugin gives the source id and the tool id_find. None of its functions
// may run for a page.
func treePlugin(id string) string {
	return strings.ReplaceAll(`return { api_version = 1, setup = function(opts)
  local function no() error("ran") end
  mcp.source.register{ id = "ID", label = "Label of ID", description = "About ID", hint = "Hint of ID", children = no, read = no }
  mcp.tool.register{ name = "ID_find", description = "Finds in ID", handler = no, schema = { required = { "day" }, properties = {
    limit = { type = "integer", description = "How many" }, day = { type = "string", description = "Which day" }, any = { title = "x" } } } }
end }`, "ID", id)
}

// listed is what list_logs gives, by "plugin/id".
func (s *site) listed(t *testing.T, p *person) map[string]map[string]any {
	t.Helper()
	var answer struct {
		Result struct{ Content []struct{ Text string } }
	}
	body := s.served(t, p, "shop")
	if i := strings.Index(body, "data: "); i >= 0 {
		body = strings.SplitN(body[i+len("data: "):], "\n", 2)[0]
	}
	must(t, json.Unmarshal([]byte(body), &answer))
	var list struct{ Logs []map[string]any }
	must(t, json.Unmarshal([]byte(answer.Result.Content[0].Text), &list))
	out := map[string]map[string]any{}
	for _, l := range list.Logs {
		plugin, _ := l["plugin"].(string)
		out[fmt.Sprint(plugin, "/", l["id"])] = l
	}
	return out
}

var itemLink = regexp.MustCompile(`<a class="item" href="([^"]*)"`)

// onPage are the addresses of the sources on a page, by "plugin/id".
func onPage(t *testing.T, body string) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, m := range itemLink.FindAllStringSubmatch(body, -1) {
		target := strings.ReplaceAll(m[1], "&amp;", "&")
		u, err := url.Parse(target)
		must(t, err)
		out[u.Query().Get("plugin")+"/"+u.Query().Get("id")] = target
	}
	return out
}

// The page shows a reader the sources of list_logs and nothing else, whatever
// state the plugins are in.
func TestReaderSeesTheSourcesOfListLogs(t *testing.T) {
	s := newOffice(t)
	s.key(t, "shop", "deploy")
	for _, n := range []string{"one", "two", "off", "refused", "twice"} {
		s.pluginFile(t, n, treePlugin(n))
	}
	s.pluginFile(t, "clash", strings.ReplaceAll(treePlugin("clash"), `id = "clash"`, `id = "web"`))
	s.pluginFile(t, "crash", strings.Replace(treePlugin("crash"), "\nend }", "\n  error('SECRET')\nend }", 1))
	s.pluginFile(t, "quiet", `return { api_version = 1 }`)
	own := func(id string, kv ...any) string {
		b, err := json.Marshal(sshSource(id, kv...))
		must(t, err)
		return string(b)
	}
	rita := s.person(t, "rita", on("project", "shop", access.Reader))
	const secret = "SECRET-TEXT"
	about := `"description":"` + secret + `"`
	for name, c := range map[string]struct {
		sources, plugins string
		want             []string
	}{
		"both": {own("web") + "," + own("mute", "disabled", true) + "," + own("wrong", "user", "a b"),
			`{"name":"one",` + about + `,"opts":{"x":"` + secret + `"}},{"name":"two"},{"name":"clash",` + about + `},{"name":"off",` + about + `,"enabled":false},{"name":"refused",` + about + `,"allow":["fs"]},{"name":"crash",` + about + `},{"name":"quiet",` + about + `},{"name":"lost",` + about + `}`,
			[]string{"/web", "one/one", "two/two"}},
		"plugins only":        {"", `{"name":"two"}`, []string{"two/two"}},
		"hidden own":          {own("mute", "disabled", true), `{"name":"two"}`, []string{"two/two"}},
		"none":                {"", "", nil},
		"none works":          {own("mute", "disabled", true), `{"name":"crash",` + about + `},{"name":"quiet",` + about + `}`, nil},
		"the id of a refused": {own("web", "user", "a b"), `{"name":"clash"}`, []string{"clash/web"}},
		"a second block":      {"", `{"name":"twice"},{"name":"twice",` + about + `}`, []string{"twice/twice"}},
		"the second block":    {"", `{"name":"twice","enabled":false},{"name":"twice",` + about + `}`, nil},
	} {
		t.Run(name, func(t *testing.T) {
			s.broken(t, "shop", `{"sources":[`+c.sources+`],"plugins":[`+c.plugins+`]}`)
			w, list := rita.get(srcURL), s.listed(t, rita)
			code(t, w, 200)
			checkPage(t, name, w)
			page := onPage(t, w.Body.String())
			for _, names := range [][]string{keys(page), keys(list)} {
				if !slices.Equal(names, c.want) {
					t.Errorf("%q, want %q", names, c.want)
				}
			}
			hasNot(t, w, secret, plugURL, "mute", "wrong", "crash", "quiet", "lost", "refused")
			if len(c.want) == 0 {
				has(t, w, "Nincs elérhető forrás.")
				hasNot(t, w, "plugin")
			}
			for id, target := range page {
				d := rita.get(target)
				code(t, d, 200)
				hasNot(t, d, secret, plugURL, "Szerkesztés", "Ellenőrzés", "<form method=\"post\" action=\""+srcURL)
				if e := list[id]; e["plugin"] != nil {
					has(t, detailOf(t, d), e["id"].(string), e["label"].(string), e["description"].(string), e["hint"].(string), e["plugin"].(string))
				}
			}
			unknown := rita.get(srcURL + "?id=nope")
			for _, q := range []string{"?plugin=off&id=off", "?plugin=crash&id=crash", "?plugin=quiet", "?plugin=&id=web", "?plugin=one&id=two", "?plugin=refused&id=refused", "?plugin=clash&id=clash"} {
				if w := rita.get(srcURL + q); w.Code != 404 || w.Body.String() != unknown.Body.String() {
					t.Errorf("%s: %d", q, w.Code)
				}
			}
		})
	}
}

func keys[V any](m map[string]V) (out []string) {
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

// Between a change of the file and its effect the old plugins still run. The
// page then shows less than there is, never more.
func TestNoStaleOffers(t *testing.T) {
	s := newOffice(t)
	s.pluginFile(t, "one", treePlugin("one"))
	s.pluginFile(t, "late", treePlugin("late"))
	config := func(text string) {
		t.Helper()
		must(t, os.WriteFile(filepath.Join(s.d.Settings.DataDir, "projects", "shop", "mcplogview.json"), []byte(text), 0o600))
	}
	s.broken(t, "shop", `{"plugins":[{"name":"one"}]}`)
	rita, paul := s.person(t, "rita", on("project", "shop", access.Reader)), s.person(t, "paul", on("project", "shop", access.Admin))
	has(t, detailOf(t, paul.get(plugURL+"?name=one")), "fut", "About one", "one_find")

	for _, text := range []string{`{"plugins":[{"name":"one","enabled":false}]}`, `{"plugins":[{"name":"one","allow":["fs"]}]}`, `{"plugins":[]}`, `{`} {
		config(text)
		for _, p := range []*person{rita, paul} {
			w := p.get(srcURL)
			code(t, w, 200)
			if got := onPage(t, w.Body.String()); len(got) != 0 {
				t.Errorf("%s: %v", text, got)
			}
			hasNot(t, w, "About one")
			if text != `{"plugins":[]}` {
				hasNot(t, w, "Még nincs forrás")
			}
		}
		if strings.Contains(text, "one") {
			w := detailOf(t, paul.get(plugURL+"?name=one"))
			has(t, w, "Mit tud", "akkor jelennek meg itt, amikor a plugin fut")
			hasNot(t, w, "About one", "one_find")
		}
	}
	// A plugin that is not loaded yet does not run.
	config(`{"plugins":[{"name":"one"},{"name":"late"}]}`)
	w := detailOf(t, paul.get(plugURL+"?name=late"))
	has(t, w, "nem ismert", "akkor jelennek meg itt, amikor a plugin fut")
	hasNot(t, w, ">fut<", "About late")
	must(t, s.d.Manager.Refresh("shop"))
	has(t, detailOf(t, paul.get(plugURL+"?name=late")), ">fut<", "About late")
}

// A project that is not loaded says so instead of having no sources.
func TestSourcesOfAProjectThatLoads(t *testing.T) {
	s := newOffice(t)
	must(t, s.st.CreateProject(store.Project{ID: "slow", GroupID: "web", Name: "Slow"})) // the manager has not seen it
	must(t, os.MkdirAll(filepath.Join(s.d.Settings.DataDir, "projects", "slow"), 0o700))
	for _, p := range []*person{s.person(t, "rita", on("project", "slow", access.Reader)), s.person(t, "paul", on("project", "slow", access.Admin))} {
		w := p.get("/projects/slow/sources")
		code(t, w, 200)
		has(t, w, "A projekt épp betöltődik")
		hasNot(t, w, "Még nincs forrás", "Nincs elérhető")
		code(t, p.get("/projects/slow/sources?plugin=x&id=y"), 200)
	}
}

func TestSourcesOfPluginsForAnAdmin(t *testing.T) {
	s := newOffice(t)
	s.key(t, "shop", "deploy")
	s.pluginFile(t, "one", treePlugin("one"))
	s.pluginFile(t, "quiet", `return { api_version = 1 }`)
	paul := s.person(t, "paul", on("project", "shop", access.Admin))
	blocks := `"plugins":[{"name":"one"},{"name":"quiet"}]`
	s.broken(t, "shop", `{`+blocks+`}`)
	w := paul.get(srcURL)
	has(t, w, "Pluginekből", "A projekt logjai pluginekből jönnek.", "Új forrás", "Szűrés 1 forrás között")
	hasNot(t, w, "Még nincs forrás", "kikapcsolva", "Saját források<")
	w = paul.get(srcURL + "?plugin=one&id=one&q=hint")
	checkPage(t, "a plugin's source", w)
	has(t, w, "<title>one, Shop", `<input type="hidden" name="plugin" value="one">`)
	has(t, detailOf(t, w), "Label of one", "About one", "Hint of one", `href="`+plugURL+`?name=one"`)
	hasNot(t, detailOf(t, w), "<form", "Másolat", "<button")
	if _, selected := shown(w); !slices.Equal(selected, []string{"one"}) {
		t.Errorf("selected %q", selected)
	}
	b, err := json.Marshal(sshSource("web"))
	must(t, err)
	s.broken(t, "shop", `{"sources":[`+string(b)+`],`+blocks+`}`)
	has(t, paul.get(srcURL), "Saját források", "Pluginekből", "Szűrés 2 forrás között", "<dt>pluginekből</dt><dd>1</dd>")
	// Neither the form nor a check loses them from the list.
	has(t, paul.get(srcURL+"/edit?id=web&n=0"), "Pluginekből")

	s.broken(t, "shop", `{"plugins":[{"name":"quiet"}]}`)
	w = paul.get(srcURL)
	has(t, w, "egyik sem ad forrást", `href="`+plugURL+`"`)
	hasNot(t, w, "Még nincs forrás")
	s.broken(t, "shop", `{}`)
	has(t, paul.get(srcURL), "Még nincs forrás.")
}

func TestContentsOfProjects(t *testing.T) {
	s := newOffice(t)
	s.key(t, "shop", "deploy")
	s.pluginFile(t, "one", treePlugin("one"))
	s.pluginFile(t, "quiet", `return { api_version = 1 }`)
	b, err := json.Marshal(sshSource("web"))
	must(t, err)
	reader, admin := s.person(t, "rita", on("project", "shop", access.Reader)), s.person(t, "gina", on("group", "web", access.Admin))
	for _, c := range []struct{ config, reader, admin string }{
		{`{"plugins":[{"name":"one"},{"name":"quiet"}]}`, "1 plugin", "2 plugin"},
		{`{"plugins":[{"name":"quiet"}]}`, "0 forrás", "1 plugin"},
		{`{"plugins":[{"name":"one"}],"sources":[` + string(b) + `]}`, "1 forrás, 1 plugin", "1 forrás, 1 plugin"},
		{`{"sources":[` + string(b) + `]}`, "1 forrás", "1 forrás"},
		{`{}`, "0 forrás", "0 forrás"},
	} {
		s.broken(t, "shop", c.config)
		for p, want := range map[*person]string{reader: c.reader, admin: c.admin} {
			has(t, p.get("/"), `<span class="item-note">`+want+`</span>`)
			has(t, detailOf(t, p.get("/projects/shop")), "<dt>Tartalom</dt><dd>"+want+"</dd>")
		}
		has(t, admin.get("/groups/web"), `data-label="Tartalom">`+c.admin+"</td>")
	}
}

func TestWhatAPluginDoes(t *testing.T) {
	s := newOffice(t)
	s.pluginFile(t, "one", treePlugin("one"))
	s.pluginFile(t, "two", treePlugin("two"))
	s.pluginFile(t, "quiet", `return { api_version = 1 }`)
	s.pluginFile(t, "crash", `error("x")`)
	about := "Reads the orders of the shop, " + strings.Repeat("day by day ", 12) + "to the end."
	s.broken(t, "shop", `{"plugins":[{"name":"one","description":"`+about+`"},{"name":"two"},{"name":"quiet"},{"name":"crash"},{"name":"off","enabled":false}]}`)
	sam, paul := s.sysadmin(t, "sam"), s.person(t, "paul", on("project", "shop", access.Admin))
	const hint, later = "A pluginnek nincs leírása.", "akkor jelennek meg itt, amikor a plugin fut"
	for _, p := range []*person{sam, paul} {
		w := p.get(plugURL + "?name=one")
		checkPage(t, "one", w)
		d := detailOf(t, w)
		has(t, d, "<p>"+about+"</p>", "Mit tud", `href="`+srcURL+`?id=one&plugin=one"`, "Label of one", "About one", "one_find", "Finds in one", "3 paraméter", "szöveg, kötelező", "Which day", "egész szám", "How many")
		hasNot(t, d, hint, later, "About two", "two_find", "Lua plugin")
		if b := d.Body.String(); strings.Index(b, ">day<") > strings.Index(b, ">any<") {
			t.Error("the parameter that is needed is not first")
		}
		has(t, w, `<span class="item-sub">Reads the orders of the shop, day by day`, "…</span>")
		if got, _ := shown(p.get(plugURL + "?q=to+the+end")); !slices.Equal(got, []string{"one"}) {
			t.Errorf("the filter finds %q by the description", got)
		}
		has(t, detailOf(t, p.get(plugURL+"?name=quiet")), "nem ad sem forrást, sem toolt")
		for _, n := range []string{"crash", "off"} {
			d := detailOf(t, p.get(plugURL+"?name="+n))
			if n == "off" && p == sam { // who sees the steps instead
				hasNot(t, d, "Mit tud", later)
				continue
			}
			has(t, d, "Mit tud", later)
			hasNot(t, d, "nem ad sem")
		}
	}
	has(t, sam.get(plugURL+"?name=two"), hint, "<code>description</code>")
	hasNot(t, paul.get(plugURL+"?name=two"), hint)
	// No code of a plugin has run.
	if strings.Contains(s.log.String(), "ran") {
		t.Error(s.log.String())
	}
}

func TestDescriptionInTheForm(t *testing.T) {
	s := newOffice(t)
	s.broken(t, "shop", `{}`)
	sam := s.sysadmin(t, "sam")
	w := sam.get(plugURL + "/new")
	has(t, w, `"description": ""`, "Ezt a projektadminok is látják", "Csak olyat telepíts")
	digest := digestOf(t, w)
	for text, want := range map[string]string{`"` + strings.Repeat("x", 501) + `"`: "legfeljebb 500 karakter", "7": "megfelelő típusú"} {
		w := sam.post(plugURL, "digest", digest, "block", `{"name":"a","description":`+text+`}`)
		code(t, w, 400)
		has(t, w, want)
	}
	redirect(t, sam.post(plugURL, "digest", digest, "block", `{"name":"a","description":"What it does"}`), plugURL+"?done=plugin-added")
	has(t, sam.get(plugURL+"?name=a"), "What it does")
	has(t, sam.get(plugURL+"/edit?name=a"), `"description": "What it does"`)
}

// The texts are the author's: no markup, no hidden characters, no end.
func TestTextsOfPluginsAreHarmless(t *testing.T) {
	s := newOffice(t)
	const evil = `<script>alert(1)</script><img src=x>`
	long := strings.Repeat("word ", 2000)
	s.pluginFile(t, "one", `return { api_version = 1, setup = function()
  local evil, long = [[`+evil+"\u202e"+`]], [[`+long+`]]
  mcp.source.register{ id = "tree", label = evil .. long, description = evil .. long, hint = evil .. long, children = function() end, read = function() end }
  mcp.tool.register{ name = "ask", description = evil .. long, handler = function() end, schema = { required = { "a" }, properties = {
    [evil .. long] = { type = "string", description = evil .. long }, a = { type = { "string", "null" }, description = "x" }, b = true } } }
end }`)
	b, err := json.Marshal(evil)
	must(t, err)
	s.broken(t, "shop", `{"plugins":[{"name":"one","description":`+string(b)+`}]}`)
	for _, p := range []*person{s.sysadmin(t, "sam"), s.person(t, "paul", on("project", "shop", access.Admin)), s.person(t, "rita", on("project", "shop", access.Reader))} {
		for _, target := range []string{plugURL + "?name=one", plugURL, srcURL, srcURL + "?plugin=one&id=tree"} {
			w := p.get(target)
			if w.Code == 403 && p.user.Name == "rita" {
				continue
			}
			code(t, w, 200)
			body := w.Body.String()
			if strings.Contains(body, "<script>") || strings.Contains(body, "<img") || strings.Contains(body, "\u202e") || strings.Contains(body, strings.Repeat("word ", 300)) {
				t.Errorf("%s: %s", target, body)
			}
			checkPage(t, target, w)
		}
	}
}

// An own source with the id of a plugin's source would take the plugin down.
func TestOwnSourceWithTheIDOfAPlugin(t *testing.T) {
	s := newOffice(t)
	s.key(t, "shop", "deploy")
	s.pluginFile(t, "one", treePlugin("tree"))
	paul := s.person(t, "paul", on("project", "shop", access.Admin))
	config := func(sources ...obj) string {
		b, err := json.Marshal(obj{"sources": sources, "plugins": []obj{{"name": "one"}}})
		must(t, err)
		return string(b)
	}
	form := func(id string) []string {
		return []string{"type", "ssh", "id", id, "label", "Typed", "host", "127.0.0.1", "user", "app", "identityFile", "ssh/keys/deploy", "path", "/x"}
	}
	const taken = "Ezt az azonosítót egy plugin forrása használja: one."
	refused := func(target string, kv ...string) {
		t.Helper()
		before := s.file(t, "shop")
		w := paul.post(target, append(kv, "digest", digestOf(t, paul.get(srcURL+"/new")))...)
		code(t, w, 400)
		has(t, w, taken)
		if s.file(t, "shop") != before {
			t.Error("the file was changed")
		}
		has(t, detailOf(t, paul.get(plugURL+"?name=one")), ">fut<")
	}
	// The third one does not work, so it does not hold the id yet.
	s.broken(t, "shop", config(sshSource("web"), sshSource("mute", "disabled", true), sshSource("tree", "user", "a b")))
	refused(srcURL, form("tree")...) // also what the form of a copy sends
	refused(srcURL+"/edit", append(form("tree"), "old", "web", "n", "0")...)
	refused(srcURL+"/edit", append(form("tree"), "old", "mute", "n", "1")...)
	refused(srcURL+"/edit", append(form("tree"), "old", "tree", "n", "2")...)
	has(t, paul.post(srcURL, append(form("tree"), "digest", digestOf(t, paul.get(srcURL+"/new")))...), `value="Typed"`)

	// The file has a source that the hub has not taken up yet.
	must(t, s.write(config(sshSource("tree", "disabled", true))))
	refused(srcURL+"/disabled", "id", "tree", "n", "0", "value", "0")
	redirect(t, paul.post(srcURL+"/disabled", "digest", digestOf(t, paul.get(srcURL+"/new")), "id", "tree", "n", "0", "value", "1"), srcURL+"?done=source-disabled")

	// A plugin that is off holds no id.
	s.broken(t, "shop", `{"plugins":[{"name":"one","enabled":false}]}`)
	redirect(t, paul.post(srcURL, append(form("tree"), "digest", digestOf(t, paul.get(srcURL+"/new")))...), srcURL+"?done=source-added")
}

// Whoever adds or switches on a plugin whose id is taken reads that on the page
// that follows, and whoever syncs it, on the page that refuses it.
func TestPluginWithATakenID(t *testing.T) {
	s := newOffice(t)
	s.key(t, "shop", "deploy")
	s.pluginFile(t, "one", treePlugin("web"))
	sam, paul, rita := s.sysadmin(t, "sam"), s.person(t, "paul", on("project", "shop", access.Admin)), s.person(t, "rita", on("project", "shop", access.Reader))
	const taken = "Foglalt forrásazonosító: web. A projektnek már van ilyen azonosítójú saját forrása"
	s.sources(t, "shop", sshSource("web"))
	digest := func() string { return digestOf(t, sam.get(plugURL+"/new")) }
	page := plugURL + "?name=one"
	redirect(t, sam.post(plugURL, "digest", digest(), "block", `{"name":"one","git":"https://git.example/one.git","ref":"v1","enabled":true}`), plugURL+"?done=plugin-added")
	has(t, detailOf(t, sam.get(page)), taken, "hiba")
	redirect(t, sam.post(plugURL+"/disabled", "digest", digest(), "name", "one", "value", "1"), plugURL+"?done=plugin-disabled")
	has(t, sam.get(page), "kikapcsolva")
	hasNot(t, paul.get(page), taken)
	w := sam.post(plugURL+"/disabled", "digest", digest(), "name", "one", "value", "0")
	code(t, w, 400)
	has(t, w, "nem kapcsolható be", taken)
	s.broken(t, "shop", strings.Replace(s.file(t, "shop"), `"enabled": false`, `"enabled": true`, 1))
	has(t, detailOf(t, sam.get(page)), taken)
	s.fetch = pluginRepo(strings.Repeat("a", 40), treePlugin("web"))
	// Files that cannot run are not put into the place of others.
	w = sam.post(plugURL+"/sync", "digest", digest(), "name", "one", "confirm", "yes")
	code(t, w, 400)
	has(t, w, "nem indul el", taken, "eddigi változata maradt")
	has(t, detailOf(t, sam.get(page)), taken)
	has(t, detailOf(t, paul.get(page)), taken)
	for _, target := range []string{"/", "/projects/shop", srcURL, srcURL + "?id=web"} {
		hasNot(t, rita.get(target), "Foglalt", ">one<", "name=one")
	}
	if log := s.log.String(); !strings.Contains(log, `the source id "web" is taken by a source of the project`) {
		t.Error(log)
	}
	// It runs as soon as the id is free.
	redirect(t, sam.post(srcURL+"/delete", "digest", digestOf(t, sam.get(srcURL+"/new")), "id", "web", "n", "0", "confirm", "yes"), srcURL+"?done=source-deleted")
	has(t, detailOf(t, sam.get(page)), ">fut<")
}

func TestLongListsOfAPlugin(t *testing.T) {
	s := newOffice(t)
	s.pluginFile(t, "one", `return { api_version = 1, setup = function(o)
  local function no() end
  local props = {}
  for i = 1, o.n do props[string.format("p%03d", i)] = { type = "string" } end
  for i = 1, o.n do
    mcp.source.register{ id = string.format("s%03d", i), children = no, read = no }
    mcp.tool.register{ name = string.format("t%03d", i), handler = no, schema = i == 1 and { required = { "p202" }, properties = props } or nil }
  end
end }`)
	paul := s.person(t, "paul", on("project", "shop", access.Admin))
	s.broken(t, "shop", `{"plugins":[{"name":"one","instances":1,"opts":{"n":200}}]}`)
	d := detailOf(t, paul.get(plugURL+"?name=one"))
	has(t, d, ">s200<", ">t200<", ">p200<", "200 paraméter")
	hasNot(t, d, "és még")
	s.broken(t, "shop", `{"plugins":[{"name":"one","instances":1,"opts":{"n":202}}]}`)
	d = detailOf(t, paul.get(plugURL+"?name=one"))
	has(t, d, ">s200<", ">t200<", ">p199<", ">p202<", "202 paraméter", "és még 2 forrás", "és még 2 tool", "és még 2 paraméter")
	hasNot(t, d, ">s201<", ">t201<", ">p200<")
	// The page of the sources has a filter and all of them, like list_logs.
	if n := len(onPage(t, paul.get(srcURL).Body.String())); n != 202 {
		t.Errorf("%d sources", n)
	}
}
