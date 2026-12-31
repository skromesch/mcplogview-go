package web

import (
	"bytes"
	"fmt"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/skromesch/mcplogview-go/internal/hub/access"
	"github.com/skromesch/mcplogview-go/internal/hub/project"
)

// needyPlugin does not load without the option host.
const needyPlugin = `return { api_version = 1, setup = function(o)
  mcp.log.info("setting up")
  if not o or not o.host then error("opts.host is missing") end
  mcp.log.info("the host is " .. o.host)
  mcp.source.register{ id = "needy-src", label = "Needy", children = function() return {} end, read = function() return { lines = {} } end }
  mcp.tool.register{ name = "needy_find", description = "x", schema = { type = "object" }, handler = function() error("no luck") end }
end }`

// act sends a form about the plugin with the present digest.
func (s *site) act(t *testing.T, p *person, what, name string, kv ...string) *httptest.ResponseRecorder {
	t.Helper()
	return p.post(plugURL+what, append([]string{"digest", s.digest(t, "shop"), "name", name}, kv...)...)
}

// A plugin that needs options is added, set up, tried and switched on.
func TestSetUpAPlugin(t *testing.T) {
	s := newOffice(t)
	s.broken(t, "shop", `{}`)
	sam := s.sysadmin(t, "sam")
	rita := s.person(t, "rita", on("project", "shop", access.Reader))
	serves := func(want bool) {
		t.Helper()
		if got := s.served(t, rita, "shop"); strings.Contains(got, "needy-src") != want {
			t.Errorf("want %t: %s", want, got)
		}
	}
	page := func(texts ...string) {
		t.Helper()
		w := sam.get(plugURL + "?name=needy")
		checkPage(t, "steps", w)
		has(t, detailOf(t, w), texts...)
	}
	w := sam.get(plugURL + "/new")
	checkPage(t, "new", w)
	has(t, w, "Feltöltött zipből", "Git repóból", "A fájlokat később adom hozzá", "csak a nevével, kikapcsolva", "Felvétel kész JSON blokkal")
	hasNot(t, w, `value="folder"`) // which is empty
	redirect(t, s.act(t, sam, "", "needy", "from", "upload", "file", string(zipOf(t, "x/init.lua", needyPlugin)), "stay", "1"), plugURL+"?done=plugin-files-off&name=needy")
	if f := s.file(t, "shop"); !strings.Contains(f, `"enabled": false`) || s.installed(t, "needy") != needyPlugin {
		t.Error(f)
	}
	serves(false)
	page("Lépések a bekapcsolásig", "kész", "nincs megadva semmi", "saját leírásában", `"opts": {`, "még nem volt", "Bekapcsolás: needy", "Még nincs benne semmi")

	redirect(t, s.act(t, sam, "/try", "needy", "stay", "1"), plugURL+"?done=plugin-try-failed&name=needy")
	if r := s.lastChange(t); r.Action != "plugin try" || r.Result != "error" || r.Args != `name="needy"` {
		t.Errorf("%+v", r)
	}
	page("nem sikerült", "A kipróbálás nem sikerült: a plugin nem indult el", "needy/init.lua:3:", "opts.host is missing", "Amit közben naplózott", "setting up", "(próba)")
	hasNot(t, sam.get(plugURL+"?name=needy"), `kipróbálás <span class="muted">(próba)`)

	w = s.act(t, sam, "/disabled", "needy", "value", "0")
	code(t, w, 400)
	has(t, w, "nem kapcsolható be", "opts.host is missing", "kikapcsolva")
	if r := s.lastChange(t); r.Action != "plugin enable" || r.Result != "error" {
		t.Errorf("%+v", r)
	}
	if !strings.Contains(s.file(t, "shop"), `"enabled": false`) {
		t.Error("switched on")
	}
	// Nor can the block switch it on as it is.
	w = s.act(t, sam, "/edit", "needy", "block", `{"name":"needy","enabled":true}`)
	code(t, w, 400)
	has(t, w, "opts.host is missing", `"enabled": true`, "A hub nem mentette")

	redirect(t, s.act(t, sam, "/edit", "needy", "block", `{"name":"needy","enabled":false,"opts":{"host":"10.0.0.5"}}`), plugURL+"?done=saved")
	page("megadva", "azóta változott valami", "Azóta megváltozott")
	redirect(t, s.act(t, sam, "/try", "needy"), plugURL+"?done=plugin-tried")
	page("sikerült", "A kipróbálás sikerült: a plugin elindult", "needy-src", "needy_find", "the host is 10.0.0.5")
	serves(false)
	redirect(t, s.act(t, sam, "/disabled", "needy", "value", "0"), plugURL+"?done=plugin-enabled")
	serves(true)
	page("A futó plugint ez nem zavarja", "Mit tud", "újratöltés", "Sikerült: 1 forrás, 1 tool.")

	// A broken update is refused, the plugin stays on, and its log says why.
	w = s.act(t, sam, "/upload", "needy", "file", string(zipOf(t, "init.lua", `error("boom")`)))
	code(t, w, 400)
	has(t, w, "nem indul el", " needy/init.lua:1: boom. Ha", "új beállítás", "kapcsold ki")
	serves(true)

	// The errors of calls are in the log, too, and can be picked.
	s.call(t, rita, "needy_find", obj{})
	page("no luck", "needy_find", "setting up")
	w = sam.get(plugURL + "?name=needy&level=error")
	checkPage(t, "log", w)
	_, log, _ := strings.Cut(w.Body.String(), `aria-label="A plugin naplója"`)
	log, _, _ = strings.Cut(log, "</table>")
	if !strings.Contains(log, "no luck") || strings.Contains(log, "setting up") {
		t.Error(log)
	}
}

func TestLogOfAPluginIsForSystemAdmins(t *testing.T) {
	s := newOffice(t)
	s.pluginFile(t, "talk", `mcp.log.info("SAID <b>this</b>") return { api_version = 1 }`)
	s.broken(t, "shop", `{"plugins":[{"name":"talk"}]}`)
	sam := s.sysadmin(t, "sam")
	redirect(t, s.act(t, sam, "/try", "talk"), plugURL+"?done=plugin-tried")
	target := plugURL + "?name=talk"
	w := sam.get(target)
	has(t, w, "SAID <b>this</b>", "A plugin naplója", "újraindításakor ez elvész")
	if strings.Contains(w.Body.String(), "<b>this") {
		t.Error("not escaped")
	}
	paul := s.person(t, "paul", on("project", "shop", access.Admin))
	code(t, paul.get(target), 200)
	hasNot(t, paul.get(target), "SAID", "Napló</h2>", "Kipróbálás")
	for who, want := range map[access.Role]int{access.Reader: 403} {
		w := s.person(t, "rita", on("project", "shop", who)).get(target)
		code(t, w, want)
		hasNot(t, w, "SAID")
	}
	w = s.person(t, "nora").get(target)
	code(t, w, 404)
	hasNot(t, w, "SAID")
	if strings.Contains(s.log.String(), "SAID") {
		t.Error("the hub's log has it")
	}
}

func TestLogHidesTheToken(t *testing.T) {
	s := newOffice(t)
	s.pluginFile(t, "prices", `return { api_version = 1, setup = function(o) if o and o.said then mcp.log.info("got " .. o.said) end end }`)
	s.prices(t, obj{"baseURL": "https://api.example", "tokenFile": "secrets/prices"}, "opts", obj{"said": "tok-12345678"}, "enabled", false)
	sam := s.sysadmin(t, "sam")
	has(t, sam.get(plugURL+"?name=prices"), "hiányzik a token")
	redirect(t, s.act(t, sam, "/token", "prices", "token", "tok-12345678"), plugURL+"?done=plugin-token-set")
	redirect(t, s.act(t, sam, "/try", "prices"), plugURL+"?done=plugin-tried")
	w := sam.get(plugURL + "?name=prices")
	has(t, w, "got ***")
	hasNot(t, w, "tok-12345678")
}

func TestNewPluginForm(t *testing.T) {
	s := newOffice(t)
	s.broken(t, "shop", `{"plugins":[{"name":"there"}]}`)
	sam := s.sysadmin(t, "sam")
	s.shelved(t, "orders/init.lua", echoPlugin("one"))
	s.shelved(t, "there/init.lua", echoPlugin("two"))
	s.shelved(t, "Bad Name/init.lua", "")
	w := sam.get(plugURL + "/new")
	has(t, w, `value="folder"`, "<code>orders</code>")
	hasNot(t, w, "<code>there</code>", "Bad Name")
	before := s.file(t, "shop")
	for name, c := range map[string]struct {
		form []string
		want string
	}{
		"no name":      {[]string{"name", "", "from", "later"}, "név"},
		"bad name":     {[]string{"name", "../x", "from", "later"}, "név"},
		"taken":        {[]string{"name", "there", "from", "later"}, "there"},
		"no source":    {[]string{"name", "a"}, "honnan jönnek"},
		"no file":      {[]string{"name", "a", "from", "upload"}, "Válassz ki egy zip fájlt"},
		"no zip":       {[]string{"name", "a", "from", "upload", "file", "xx"}, "A zipet újra ki kell választani"},
		"not there":    {[]string{"name", "a", "from", "folder"}, "nincs ilyen nevű plugin: a"},
		"no address":   {[]string{"name", "a", "from", "git"}, "git repó címét"},
		"another host": {[]string{"name", "a", "from", "git", "git", "https://elsewhere.example/a"}, "elsewhere.example"},
	} {
		w := sam.post(plugURL, append([]string{"digest", s.digest(t, "shop")}, c.form...)...)
		if w.Code != 400 || s.file(t, "shop") != before {
			t.Errorf("%s: %d", name, w.Code)
		}
		checkPage(t, name, w)
		has(t, w, c.want)
	}
	code(t, sam.post(plugURL, "digest", "old", "name", "a", "from", "later"), 409)

	redirect(t, s.act(t, sam, "", "orders", "from", "folder"), plugURL+"?done=plugin-files-off")
	redirect(t, s.act(t, sam, "", "remote", "from", "git", "git", "https://git.example/r.git", "ref", "v1"), plugURL+"?done=plugin-files-off")
	redirect(t, s.act(t, sam, "", "empty", "from", "later"), plugURL+"?done=plugin-added")
	if s.installed(t, "orders") != echoPlugin("one") || s.installed(t, "remote") != echoPlugin("one") {
		t.Error("not installed")
	}
	has(t, sam.get(plugURL+"?name=empty"), "hiányoznak")
	// The plugin is there also when its files cannot be had.
	s.fetch = pluginRepo("c2", "return {")
	w = s.act(t, sam, "", "odd", "from", "git", "git", "https://git.example/r.git")
	code(t, w, 400)
	has(t, detailOf(t, w), "<h1>odd</h1>")
	has(t, w, "kikapcsolva felvetted", "nem hibátlan Lua", "odd/init.lua")
	// Files that were copied by hand are replaced only when asked again.
	s.pluginFile(t, "hand", echoPlugin("copied"))
	s.fetch = pluginRepo("c3", echoPlugin("new"))
	w = s.act(t, sam, "", "hand", "from", "git", "git", "https://git.example/r.git")
	code(t, w, 200)
	has(t, w, `action="/projects/shop/plugins/sync"`, `name="confirm"`)
	redirect(t, s.act(t, sam, "/sync", "hand", "confirm", "yes"), plugURL+"?done=plugin-files-off")
}

// Examples have no key "enabled". Without it a plugin that is off stays off, and
// can be saved whether it would load or not.
func TestEditWithoutTheSwitch(t *testing.T) {
	s := newOffice(t)
	s.pluginFile(t, "good", echoPlugin("good-src"))
	s.pluginFile(t, "needy", needyPlugin)
	s.pluginFile(t, "prices", `return { api_version = 1, setup = function() mcp.http.get("/ready") end }`)
	s.broken(t, "shop", `{"plugins":[{"name":"good","enabled":false},{"name":"needy","enabled":false},{"name":"prices","enabled":false},{"name":"runs"}]}`)
	sam := s.sysadmin(t, "sam")
	for name, more := range map[string]string{"good": "", "needy": "", "prices": `,"allow":["http"],"http":{"baseURL":"https://api.example","tokenFile":"secrets/prices"}`, "runs": ""} {
		redirect(t, s.act(t, sam, "/edit", name, "block", `{"name":"`+name+`","description":"new"`+more+`}`), plugURL+"?done=saved")
		if l := s.d.Manager.PluginLog("shop", name); l.Trial != nil {
			t.Errorf("%s was tried", name)
		}
	}
	g, err := s.st.Grants("shop")
	must(t, err)
	set, err := project.ReadPlugins(s.paths(t, "shop"), g)
	must(t, err)
	for _, e := range set.Entries {
		if e.Ref.IsEnabled() != (e.Key == "runs") || e.Description != "new" {
			t.Errorf("%s: %s", e.Key, e.Raw)
		}
	}
	has(t, sam.get(plugURL+"/edit?name=good"), "kikapcsolva marad", `"enabled": true`)
	redirect(t, s.act(t, sam, "/edit", "good", "block", `{"name":"good","enabled":true}`), plugURL+"?done=saved")
	has(t, sam.get(plugURL+"?name=good"), ">fut<", "good-src")
}

func TestPastedBlock(t *testing.T) {
	s := newOffice(t)
	s.broken(t, "shop", `{}`)
	sam := s.sysadmin(t, "sam")
	paste := func(block string) *httptest.ResponseRecorder {
		return sam.do("POST", plugURL, url.Values{"csrf": {sam.csrf}, "digest": {s.digest(t, "shop")}, "block": {block}})
	}
	for name, more := range map[string]string{"a": "", "b": `,"enabled":true`, "c": `,"enabled":false`} {
		redirect(t, paste(`{"name":"`+name+`"`+more+`}`), plugURL+"?done=plugin-added")
	}
	g, err := s.st.Grants("shop")
	must(t, err)
	set, err := project.ReadPlugins(s.paths(t, "shop"), g)
	must(t, err)
	for _, e := range set.Entries {
		if e.Ref.IsEnabled() != (e.Key == "b") {
			t.Errorf("%s: %t", e.Key, e.Ref.IsEnabled())
		}
	}
	w := paste(`{"name":"d","disabled":false}`)
	code(t, w, 400)
	has(t, w, "enabled")
}

// A trial does not outlive its project, and answers as for one that never was.
func TestProjectDeletedWhileAPluginIsTried(t *testing.T) {
	s := newOffice(t)
	s.pluginFile(t, "slow", `mcp.log.info("begun") while true do end`)
	s.broken(t, "shop", `{"plugins":[{"name":"slow","enabled":false}]}`)
	sam := s.sysadmin(t, "sam")
	paths := s.paths(t, "shop")
	done := make(chan *httptest.ResponseRecorder)
	digest := s.digest(t, "shop")
	go func() { done <- sam.post(plugURL+"/try", "digest", digest, "name", "slow") }()
	for end := time.Now().Add(10 * time.Second); len(s.d.Manager.PluginLog("shop", "slow").Lines) == 0; time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("the trial did not begin")
		}
	}
	code(t, s.act(t, sam, "/try", "slow"), 409) // one at a time
	must(t, s.d.Manager.Delete("shop"))
	code(t, <-done, 404)
	if _, err := os.Stat(filepath.Dir(paths.Plugins())); !os.IsNotExist(err) {
		t.Error(err)
	}
	if l := s.d.Manager.PluginLog("shop", "slow"); len(l.Lines) != 0 || l.Trial != nil {
		t.Errorf("%+v", l)
	}
}

// The result says first whether the trial succeeded, and then what it did not test.
func TestTrialTellsWhatItDidNotTest(t *testing.T) {
	const (
		ssh   = `"allow":["ssh"],"ssh":{"allowedCIDRs":["10.0.1.0/24"],"user":"logs","identityFile":"ssh/keys/deploy"}`
		api   = `"allow":["http"],"http":{"baseURL":"https://api.example"}`
		plain = `"opts":{}`
	)
	tool := `return { api_version = 1, setup = function() mcp.tool.register{ name = "far_find", description = "x", schema = { type = "object" }, handler = function() return "x" end } end }`
	const reached = "Ez csak a plugin betöltését ellenőrizte"
	for name, c := range map[string]struct {
		access, lua string
		on          bool
		want, not   []string
	}{
		"ssh, off":        {ssh, echoPlugin("far"), false, []string{reached, "a hub egyetlen szerverhez sem kapcsolódott, hacsak a plugin maga nem tette", "kapcsold be", `href="#host-title"`, "olvass bele az egyik logjába"}, nil},
		"ssh, on":         {ssh, echoPlugin("far"), true, []string{reached, `href="#host-title"`, "olvass bele"}, []string{"kapcsold be"}},
		"http, off":       {api, echoPlugin("far"), false, []string{reached, "kapcsold be", "olvass bele"}, []string{"#host-title"}},
		"http, only tool": {api, tool, true, []string{reached, "hívd meg az egyik toolját"}, []string{"kapcsold be", "olvass bele", "#host-title"}},
		"neither":         {plain, echoPlugin("far"), false, nil, []string{reached, "Következő"}},
		"failed":          {ssh, `error("boom")`, false, []string{"boom"}, []string{reached, "Következő"}},
	} {
		t.Run(name, func(t *testing.T) {
			s := newOffice(t)
			s.key(t, "shop", "deploy")
			s.pluginFile(t, "far", c.lua)
			s.broken(t, "shop", fmt.Sprintf(`{"plugins":[{"name":"far","enabled":%t,%s}]}`, c.on, c.access))
			sam := s.sysadmin(t, "sam")
			done, notice, state := "plugin-tried", "A kipróbálás sikerült. Az eredménye", "A kipróbálás sikerült: a plugin elindult"
			if name == "failed" {
				done, notice, state = "plugin-try-failed", "A kipróbálás nem sikerült. Az oka", "A kipróbálás nem sikerült: a plugin nem indult el"
			}
			w := s.act(t, sam, "/try", "far", "stay", "1")
			redirect(t, w, plugURL+"?done="+done+"&name=far")
			w = sam.get(w.Header().Get("Location"))
			checkPage(t, "tried", w)
			has(t, w, notice, map[bool]string{true: `class="notice bad"`, false: `class="notice ok"`}[name == "failed"])
			_, result, _ := strings.Cut(w.Body.String(), `<div class="result">`)
			result, _, _ = strings.Cut(result, "</div>")
			// Up to here it is in the first of the facts, the sources or tools come after it.
			w = &httptest.ResponseRecorder{Code: 200, Body: bytes.NewBufferString(result)}
			has(t, w, append(c.want, state)...)
			hasNot(t, w, c.not...)
			sam.post("/language", "lang", "en")
			w = sam.get(plugURL + "?name=far&done=" + done)
			if name == "failed" {
				has(t, w, "The trial failed. The reason", "The trial failed: the plugin did not start")
			} else {
				has(t, w, "The trial succeeded. The result", "The trial succeeded: the plugin started")
			}
		})
	}
}
