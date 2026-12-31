package web

import (
	"html"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/skromesch/mcplogview-go/internal/hub/access"
	"github.com/skromesch/mcplogview-go/internal/hub/project"
	"github.com/skromesch/mcplogview-go/internal/hub/store"
)

const serversLua = `return { api_version = 1, setup = function(o)
  mcp.log.info("setting up")
  if type(o) ~= "table" or not o.release or not o.mode then error("no release") end
  mcp.source.register{ id = "webservers", label = "Web servers", children = function() return {} end, read = function() return { lines = {} } end }
end }`

const serversJSON = `{
  "description": {"en": "Logs of the web servers", "hu": "A webszerverek logjai"},
  "options": {
    "release": {"type": "string", "required": true, "title": {"en": "Release", "hu": "Kiadás"}, "description": "Three numbers", "example": "1.2.3", "pattern": "^\\d+\\.\\d+\\.\\d+$"},
    "folder": {"type": "string", "default": "/var/log/shop"},
    "mode": {"type": "string", "enum": ["fast", "slow"], "required": true},
    "count": {"type": "integer"},
    "deep": {"type": "boolean", "default": false},
    "servers": {"type": "array", "example": [{"name": "web1", "weight": 5}]}
  }
}`

// manifestFile gives an installed plugin its plugin.json.
func (s *site) manifestFile(t *testing.T, name, text string) {
	t.Helper()
	must(t, os.WriteFile(filepath.Join(s.paths(t, "shop").Plugins(), name, "plugin.json"), []byte(text), 0o600))
}

var (
	formPart = regexp.MustCompile(`(?s)<input ([^>]*)>|<textarea ([^>]*)>(.*?)</textarea>|<select ([^>]*)>(.*?)</select>`)
	attrName = regexp.MustCompile(`(?:^| )name="([^"]*)"`)
	attrVal  = regexp.MustCompile(`(?:^| )value="([^"]*)"`)
	chosen   = regexp.MustCompile(`<option value="([^"]*)" selected>`)
)

// settingsOf reads the form for the settings as a browser would send it, with
// the fields kv changed.
func settingsOf(t *testing.T, w *httptest.ResponseRecorder, kv ...string) (out []string) {
	t.Helper()
	_, form, ok := strings.Cut(w.Body.String(), `action="`+plugURL+`/settings"`)
	if !ok {
		t.Fatalf("no form: %s", w.Body)
	}
	form, _, _ = strings.Cut(form, "</form>")
	first := func(re *regexp.Regexp, s string) string {
		if m := re.FindStringSubmatch(s); m != nil {
			return html.UnescapeString(m[1])
		}
		return ""
	}
	for _, m := range formPart.FindAllStringSubmatch(form, -1) {
		name, value := first(attrName, m[1]+m[2]+m[4]), ""
		switch {
		case m[1] != "":
			if value = first(attrVal, m[1]); strings.Contains(m[1], `type="checkbox"`) && !strings.Contains(m[1], " checked") {
				continue
			}
		case m[2] != "":
			value = strings.ReplaceAll(strings.ReplaceAll(strings.TrimPrefix(html.UnescapeString(m[3]), "\n"), "\r\n", "\n"), "\n", "\r\n")
		default:
			value = first(chosen, m[5])
		}
		if name != "csrf" {
			out = append(out, name, value)
		}
	}
	for i := 0; i < len(kv); i += 2 {
		at := slices.Index(out, kv[i])
		if at < 0 || at%2 != 0 {
			t.Fatalf("no field %s in %q", kv[i], out)
		}
		out[at+1] = kv[i+1]
	}
	return out
}

func (s *site) settle(t *testing.T, p *person, name string, kv ...string) *httptest.ResponseRecorder {
	t.Helper()
	w := p.get(plugURL + "?name=" + name)
	code(t, w, 200)
	return p.post(plugURL+"/settings", settingsOf(t, w, kv...)...)
}

// block is the block of the plugin as the file has it, without white space.
func (s *site) block(t *testing.T, name string) string {
	t.Helper()
	g, err := s.st.Grants("shop")
	must(t, err)
	set, err := project.ReadPlugins(s.paths(t, "shop"), g)
	must(t, err)
	return regexp.MustCompile(`\n\s*|(": )`).ReplaceAllStringFunc(string(set.Entries[set.Find(name)].Raw), func(m string) string { return strings.TrimRight(m, " \n") })
}

func (s *site) webservers(t *testing.T, more string) *person {
	t.Helper()
	s.pluginFile(t, "webservers", serversLua)
	s.manifestFile(t, "webservers", serversJSON)
	s.broken(t, "shop", `{"plugins":[{"name":"webservers"`+more+`}]}`)
	return s.sysadmin(t, "sam")
}

// Somebody who never saw a block sets the plugin up.
func TestSettingsFromTheFile(t *testing.T) {
	s := newOffice(t)
	sam := s.webservers(t, `,"enabled":false`)
	const page = plugURL + "?name=webservers"
	w := sam.get(page)
	checkPage(t, "empty", w)
	has(t, detailOf(t, w), "A webszerverek logjai", "2 kötelező beállítás hiányzik: Kiadás (release), mode", "Kiadás", "(kötelező)", "(nem kötelező)", "Three numbers", "1.2.3", `placeholder="/var/log/shop"`, `"name": "web1"`)
	hasNot(t, w, "plugin saját leírása")
	redirect(t, sam.post("/language", "lang", "en", "next", page), page)
	w = sam.get(page)
	has(t, w, "Logs of the web servers", "2 required settings are missing: Release (release), mode", "Release", "(required)")
	hasNot(t, w, "Kiadás")
	sam.post("/language", "lang", "hu")

	for what, form := range map[string][]string{"/try": nil, "/disabled": {"value", "0"}, "/edit": {"block", `{"name":"webservers","enabled":true}`}} {
		w := s.act(t, sam, what, "webservers", form...)
		code(t, w, 400)
		has(t, w, "2 kötelező beállítás hiányzik: Kiadás (release), mode")
	}
	if l := s.d.Manager.PluginLog("shop", "webservers"); len(l.Lines) != 0 || l.Trial != nil {
		t.Errorf("it ran: %+v", l)
	}

	redirect(t, s.settle(t, sam, "webservers", "opt.mode", "fast"), page[:len(plugURL)]+"?done=saved&name=webservers")
	if r := s.lastChange(t); r.Action != "plugin edit" || r.Args != `name="webservers"` || r.Result != "ok" {
		t.Errorf("%+v", r)
	}
	has(t, sam.get(page), "1 kötelező beállítás hiányzik: Kiadás (release)")
	if got := s.block(t, "webservers"); got != `{"name":"webservers","enabled":false,"opts":{"mode":"fast"}}` {
		t.Error(got)
	}

	// What does not fit is refused with the reason at its field, and nothing is lost.
	before := s.file(t, "shop")
	w = s.settle(t, sam, "webservers", "opt.release", "1.2.3.4", "opt.count", "many", "opt.servers", "[1,", "opt.folder", "/srv/kept")
	code(t, w, 400)
	checkPage(t, "refused", w)
	has(t, w, "em olyan alakú", "például 1.2.3", "gész szám", "em érvényes JSON", `value="1.2.3.4"`, `value="many"`, `value="/srv/kept"`, "[1,")
	if s.file(t, "shop") != before {
		t.Error("saved")
	}
	redirect(t, s.settle(t, sam, "webservers", "opt.release", " 1.2.3 ", "opt.deep", "true", "opt.servers", `[{"name": "web1", "weight": 12345678901234567890}]`), plugURL+"?done=saved&name=webservers")
	if got := s.block(t, "webservers"); got != `{"name":"webservers","enabled":false,"opts":{"mode":"fast","release":"1.2.3","deep":true,"servers":[{"name":"web1","weight":12345678901234567890}]}}` {
		t.Error(got)
	}
	w = sam.get(page)
	has(t, w, "megadva")
	hasNot(t, w, "beállítás hiányzik")
	redirect(t, s.act(t, sam, "/try", "webservers"), plugURL+"?done=plugin-tried")
	redirect(t, s.act(t, sam, "/disabled", "webservers", "value", "0"), plugURL+"?done=plugin-enabled")
	w = sam.get(page)
	checkPage(t, "running", w)
	has(t, w, ">fut<", "opt.release")

	// A project admin gets the description and no more.
	w = s.person(t, "paul", on("project", "shop", access.Admin)).get(page)
	code(t, w, 200)
	has(t, w, "A webszerverek logjai")
	hasNot(t, w, "1.2.3", "release", "Kiadás", "/settings", "plugin.json")
}

// The form changes the keys that were touched and nothing else.
func TestSettingsKeepTheRest(t *testing.T) {
	s := newOffice(t)
	const block = `,"zz":12345678901234567890,"opts":{"x":[1.50,1e3],"servers":[{"b":1.0,"a":98765432109876543210}],"mode":"slow","release":"1.2.3","folder":"a\n b\r\nc","count":7,"Mode":1},"instances":2,"allow":["http"],"http":{"baseURL":"https://api.example"},"enabled":false`
	sam := s.webservers(t, block)
	w := sam.get(plugURL + "?name=webservers")
	has(t, w, "úgy maradnak", "<code>opts.x</code>", "<code>opts.Mode</code>", "<code>instances</code>", "<code>http</code>", "<code>zz</code>")
	before := s.file(t, "shop")
	redirect(t, s.settle(t, sam, "webservers"), plugURL+"?done=saved&name=webservers")
	if s.file(t, "shop") != before {
		t.Errorf("untouched, but changed: %s", s.file(t, "shop"))
	}
	redirect(t, s.settle(t, sam, "webservers", "opt.count", "", "opt.release", "1.2.4"), plugURL+"?done=saved&name=webservers")
	want := `{"name":"webservers","zz":12345678901234567890,"opts":{"x":[1.50,1e3],"servers":[{"b":1.0,"a":98765432109876543210}],"mode":"slow","release":"1.2.4","folder":"a\n b\r\nc","Mode":1},"instances":2,"allow":["http"],"http":{"baseURL":"https://api.example"},"enabled":false}`
	if got := s.block(t, "webservers"); got != want {
		t.Errorf("%s\nwant %s", got, want)
	}
}

// A value that the control cannot hold stays until another one is entered.
func TestSettingsOfTheWrongType(t *testing.T) {
	s := newOffice(t)
	sam := s.webservers(t, `,"enabled":false,"opts":{"release":10,"mode":"other","count":"many","servers":{"a":1},"deep":null}`)
	w := sam.get(plugURL + "?name=webservers")
	checkPage(t, "wrong", w)
	has(t, w, "4 beállítás értéke nem megfelelő: Kiadás (release), mode, count, servers", "Mostani értéke", "other")
	// The file only warns: the trial decides, and it has something against it.
	redirect(t, s.act(t, sam, "/try", "webservers"), plugURL+"?done=plugin-tried")
	redirect(t, s.settle(t, sam, "webservers", "opt.release", "1.2.3", "opt.count", "3"), plugURL+"?done=saved&name=webservers")
	if got := s.block(t, "webservers"); got != `{"name":"webservers","enabled":false,"opts":{"release":"1.2.3","mode":"other","count":3,"servers":{"a":1},"deep":null}}` {
		t.Error(got)
	}
}

func TestSettingsConflicts(t *testing.T) {
	s := newOffice(t)
	sam := s.webservers(t, `,"enabled":false`)
	form := settingsOf(t, sam.get(plugURL+"?name=webservers"), "opt.release", "1.2.3")
	// The file of the plugin changed, so the form was made for another one.
	s.manifestFile(t, "webservers", strings.Replace(serversJSON, "Three", "Some", 1))
	before := s.file(t, "shop")
	w := sam.post(plugURL+"/settings", form...)
	code(t, w, 409)
	// The block changed: the values of the old page must not undo that.
	form = settingsOf(t, sam.get(plugURL+"?name=webservers"), "opt.release", "1.2.3")
	s.broken(t, "shop", `{"plugins":[{"name":"webservers","enabled":false,"opts":{"mode":"fast"}}]}`)
	w = sam.post(plugURL+"/settings", form...)
	code(t, w, 409)
	if got := settingsOf(t, w); got[slices.Index(got, "opt.mode")+1] != "fast" {
		t.Errorf("%q", got)
	}
	if s.file(t, "shop") == before || strings.Contains(s.file(t, "shop"), "1.2.3") {
		t.Error("saved")
	}
	code(t, sam.post(plugURL+"/settings", "digest", s.digest(t, "shop"), "name", "none"), 404)
	s.pluginFile(t, "bare", echoPlugin("x"))
	s.broken(t, "shop", `{"plugins":[{"name":"bare"}]}`)
	code(t, s.act(t, sam, "/settings", "bare", "opt.x", "1"), 409)
	// A block that somebody else would read in another way is not touched.
	s.broken(t, "shop", `{"plugins":[{"name":"webservers","enabled":false,"opts":{"mode":"fast"},"Opts":{"mode":"slow"}}]}`)
	w = sam.get(plugURL + "?name=webservers")
	hasNot(t, w, plugURL+`/settings"`)
	has(t, w, "Opts")
	code(t, s.act(t, sam, "/settings", "webservers", "opt.mode", "slow"), 400)
}

const needsJSON = `{"options":{},"needs":{"ssh":{"user":"logs","port":2222},"fs":{"optional":true},"http":{"token":true}}}`

func TestSettingsForWhatAPluginReaches(t *testing.T) {
	s := newOffice(t)
	s.pluginFile(t, "reach", echoPlugin("reach"))
	s.manifestFile(t, "reach", needsJSON)
	s.broken(t, "shop", `{"plugins":[{"name":"reach","enabled":false}]}`)
	sam := s.sysadmin(t, "sam")
	saved := func(want string, kv ...string) {
		t.Helper()
		redirect(t, s.settle(t, sam, "reach", kv...), plugURL+"?done=saved&name=reach")
		if got := s.block(t, "reach"); got != want {
			t.Errorf("%s\nwant %s", got, want)
		}
	}
	w := sam.get(plugURL + "?name=reach")
	checkPage(t, "needs", w)
	has(t, w, "2 kötelező beállítás hiányzik: SSH hozzáférés, az API címe", "A plugin javaslata", `value="logs"`, `value="2222"`, "még nincs SSH kulcs", "/projects/shop/keys", "nincs engedélyezett mappa", "/admin/projects/shop/grants")
	saved(`{"name":"reach","enabled":false}`) // a suggestion alone is not written

	// Without a key it is saved, but not allowed yet.
	saved(`{"name":"reach","enabled":false,"ssh":{"allowedCIDRs":["10.0.0.0/24","10.0.1.5/32"],"user":"logs","port":2222}}`, "need.ssh.networks", "10.0.0.0/24, 10.0.1.5")
	has(t, sam.get(plugURL+"?name=reach"), "10.0.1.5/32", "SSH hozzáférés (SSH kulcs)")
	code(t, s.act(t, sam, "/try", "reach"), 400)
	s.key(t, "shop", "deploy")
	saved(`{"name":"reach","enabled":false,"ssh":{"allowedCIDRs":["10.0.0.0/24","10.0.1.5/32"],"user":"reader","port":2222,"identityFile":"ssh/keys/deploy"},"allow":["ssh"]}`, "need.ssh.user", "reader", "need.ssh.key", "ssh/keys/deploy")

	// The address of the API brings the place for its token, a new one.
	must(t, project.SetToken(s.paths(t, "shop"), "reach", []byte("of-an-old-plugin")))
	saved(`{"name":"reach","enabled":false,"ssh":{"allowedCIDRs":["10.0.0.0/24","10.0.1.5/32"],"user":"reader","port":2222,"identityFile":"ssh/keys/deploy"},"allow":["ssh","http"],"http":{"baseURL":"https://api.example/v1","tokenFile":"secrets/reach-2"}}`, "need.http.url", "https://api.example/v1")
	has(t, sam.get(plugURL+"?name=reach"), "hiányzik a token", plugURL+`/token"`)

	// Refused with the rules of the block.
	before := s.file(t, "shop")
	for _, c := range [][3]string{
		{"need.ssh.networks", "10.0.0.0/33", "10.0.0.0/33"}, {"need.ssh.user", "-oProxyCommand=x", "felhasználó"}, {"need.ssh.port", "x", "port"},
		{"need.ssh.key", "ssh/keys/../../x", "kulcs"}, {"need.fs.roots", "/etc", "engedélyezett mappában"}, {"need.http.url", "ftp://x", "http"},
	} {
		w := s.settle(t, sam, "reach", c[0], c[1])
		code(t, w, 400)
		checkPage(t, c[0], w)
		has(t, w, c[2])
	}
	if s.file(t, "shop") != before {
		t.Error("saved")
	}
	dir := t.TempDir()
	must(t, s.st.SetGrants("shop", store.Grants{Roots: []string{dir}}))
	has(t, sam.get(plugURL+"?name=reach"), dir)
	redirect(t, s.settle(t, sam, "reach", "need.fs.roots", dir+"\n"), plugURL+"?done=saved&name=reach")
	if got := s.block(t, "reach"); !strings.Contains(got, `"allow":["ssh","http","fs"]`) || !strings.Contains(got, `"fs":{"roots":["`+dir+`"]}`) {
		t.Error(got)
	}
	// Emptied, it is not allowed any more, as the plugin is off.
	redirect(t, s.settle(t, sam, "reach", "need.fs.roots", "", "need.ssh.networks", "", "need.ssh.key", ""), plugURL+"?done=saved&name=reach")
	if got := s.block(t, "reach"); !strings.Contains(got, `"allow":["http"]`) || !strings.Contains(got, `"fs":{}`) {
		t.Error(got)
	}
}

// Access that the block has but does not allow comes back only when asked for.
func TestSettingsAllowNothingBySurprise(t *testing.T) {
	s := newOffice(t)
	s.key(t, "shop", "deploy")
	s.pluginFile(t, "reach", echoPlugin("reach"))
	s.manifestFile(t, "reach", `{"options":{"a":{"type":"string"}},"needs":{"ssh":{}}}`)
	const ssh = `"ssh":{"allowedCIDRs":["10.0.0.0/24"],"user":"logs","identityFile":"ssh/keys/deploy","strictHostKeyChecking":true}`
	s.broken(t, "shop", `{"plugins":[{"name":"reach","enabled":false,`+ssh+`}]}`)
	sam := s.sysadmin(t, "sam")
	w := sam.get(plugURL + "?name=reach")
	has(t, w, `name="need.ssh.allow"`, "<code>ssh.strictHostKeyChecking</code>")
	redirect(t, s.settle(t, sam, "reach", "opt.a", "x", "need.ssh.user", "other"), plugURL+"?done=saved&name=reach")
	if got := s.block(t, "reach"); strings.Contains(got, "allow\"") || !strings.Contains(got, `"user":"other"`) || !strings.Contains(got, "strictHost") {
		t.Error(got)
	}
	redirect(t, sam.post(plugURL+"/settings", append(settingsOf(t, sam.get(plugURL+"?name=reach")), "need.ssh.allow", "1")...), plugURL+"?done=saved&name=reach")
	if got := s.block(t, "reach"); !strings.Contains(got, `"allow":["ssh"]`) {
		t.Error(got)
	}
}

// The file never stops a plugin that runs, nor keeps it from being changed.
func TestSettingsOfARunningPlugin(t *testing.T) {
	s := newOffice(t)
	s.pluginFile(t, "runs", echoPlugin("runs-src"))
	s.manifestFile(t, "runs", `{"options":{"region":{"type":"string","required":true},"other":{"type":"string"}},"needs":{"ssh":{}}}`)
	s.broken(t, "shop", `{"plugins":[{"name":"runs"}]}`)
	sam := s.sysadmin(t, "sam")
	rita := s.person(t, "rita", on("project", "shop", access.Reader))
	w := sam.get(plugURL + "?name=runs")
	has(t, w, ">fut<", "2 kötelező beállítás hiányzik: region, SSH hozzáférés")
	redirect(t, s.act(t, sam, "/try", "runs"), plugURL+"?done=plugin-tried")
	redirect(t, s.settle(t, sam, "runs", "opt.other", "x"), plugURL+"?done=saved&name=runs")
	if !strings.Contains(s.served(t, rita, "shop"), "runs-src") {
		t.Error("stopped")
	}
	// Half an access is saved, but not allowed. One that is in use cannot be halved.
	redirect(t, s.settle(t, sam, "runs", "need.ssh.networks", "10.0.0.0/24", "need.ssh.user", "logs"), plugURL+"?done=saved&name=runs")
	if strings.Contains(s.block(t, "runs"), `"allow"`) {
		t.Error(s.block(t, "runs"))
	}
	s.key(t, "shop", "deploy")
	redirect(t, s.settle(t, sam, "runs", "need.ssh.key", "ssh/keys/deploy"), plugURL+"?done=saved&name=runs")
	before := s.file(t, "shop")
	w = s.settle(t, sam, "runs", "need.ssh.user", "")
	code(t, w, 400)
	has(t, w, "kapcsold ki")
	if s.file(t, "shop") != before || !strings.Contains(before, `"ssh"`) {
		t.Error("saved")
	}

	// A new version that needs more and does not load: the refusal names it.
	needs := func(lua string) string {
		return string(zipOf(t, "init.lua", lua, "plugin.json", `{"options":{"zone":{"type":"string","required":true},"other":{"type":"string","required":true}}}`))
	}
	w = s.act(t, sam, "/upload", "runs", "file", needs(`return { api_version = 1, setup = function(o) error("boom") end }`), "confirm", "yes")
	code(t, w, 400)
	has(t, w, "boom", "1 kötelező beállítás hiányzik: zone")
	hasNot(t, w, "opt.zone")
	// One that loads all the same is installed.
	redirect(t, s.act(t, sam, "/upload", "runs", "file", needs(echoPlugin("newer")), "confirm", "yes"), plugURL+"?done=plugin-installed")
	if !strings.Contains(s.served(t, rita, "shop"), "newer") {
		t.Error("not running")
	}
}

func TestPluginWithoutTheFile(t *testing.T) {
	s := newOffice(t)
	s.pluginFile(t, "plain", echoPlugin("x"))
	s.pluginFile(t, "told", echoPlugin("y"))
	s.manifestFile(t, "told", `{"description":"From the file"}`)
	s.pluginFile(t, "own", echoPlugin("z"))
	s.manifestFile(t, "own", `{"description":"From the file"}`)
	s.broken(t, "shop", `{"plugins":[{"name":"plain","enabled":false},{"name":"told","enabled":false},{"name":"own","description":"From the block"}]}`)
	sam := s.sysadmin(t, "sam")
	for _, name := range []string{"plain", "told"} {
		w := sam.get(plugURL + "?name=" + name)
		has(t, w, "Minden pluginnek saját beállításnevei vannak", `"opts": { "`, "nincs megadva semmi")
		hasNot(t, w, plugURL+"/settings", `"server"`, "plugin.json")
	}
	has(t, detailOf(t, sam.get(plugURL+"?name=told")), "From the file")
	w := detailOf(t, sam.get(plugURL+"?name=own"))
	has(t, w, "From the block")
	hasNot(t, w, "From the file")
}

// The file comes from whoever wrote the plugin.
func TestHostileFile(t *testing.T) {
	s := newOffice(t)
	s.pluginFile(t, "evil", echoPlugin("evil-src"))
	s.broken(t, "shop", `{"plugins":[{"name":"evil"}]}`)
	sam := s.sysadmin(t, "sam")
	many := strings.Repeat(`,"a":{}`, 5000)
	for name, c := range map[string][2]string{
		"huge":      {`{"description":"` + strings.Repeat("x", 100<<10) + `"}`, "64 KB"},
		"deep":      {strings.Repeat("[", 60000), "mélyen"},
		"many":      {`{"options":{"b":{}` + many + `}}`, "többször"},
		"pattern":   {`{"options":{"a":{"type":"string","pattern":"("}}}`, "pattern"},
		"duplicate": {`{"options":{},"options":{"<script>alert(1)</script>":{}}}`, "options"},
		"type":      {`{"options":{"<script>alert(1)</script>":{"type":"x"}}}`, "<script>alert(1)</script>"},
	} {
		s.manifestFile(t, "evil", c[0])
		start := time.Now()
		w := sam.get(plugURL + "?name=evil")
		code(t, w, 200)
		checkPage(t, name, w)
		has(t, w, "plugin.json", "nem használható", c[1], ">fut<")
		if strings.Contains(w.Body.String(), "<script>alert") || time.Since(start) > 5*time.Second {
			t.Errorf("%s: %s", name, time.Since(start))
		}
		redirect(t, s.act(t, sam, "/try", "evil"), plugURL+"?done=plugin-tried")
	}
	const x = `\"><script>alert(1)</script>\ufdd0en\ufdd1hu\ufdd2`
	s.manifestFile(t, "evil", `{"description":"`+x+`","options":{"\"><b data-x>":{"type":"string","title":"`+x+`","description":"`+x+`","example":"`+x+`","default":"`+x+`"},"list":{"type":"array","example":["`+x+`"]}}}`)
	w := sam.get(plugURL + "?name=evil")
	checkPage(t, "markup", w)
	if b := w.Body.String(); strings.Contains(b, "<script>alert") || strings.Contains(b, "<b data-x") || strings.Contains(b, "\ufdd0") || !strings.Contains(b, "enhu") {
		t.Error(b)
	}
	redirect(t, s.settle(t, sam, "evil", `opt."><b data-x>`, "fine"), plugURL+"?done=saved&name=evil")
	// A link is not followed.
	path := filepath.Join(s.paths(t, "shop").Plugins(), "evil", "plugin.json")
	must(t, os.Remove(path))
	secret := filepath.Join(t.TempDir(), "secret")
	must(t, os.WriteFile(secret, []byte(`{"description":"SECRET"}`), 0o600))
	must(t, os.Symlink(secret, path))
	w = sam.get(plugURL + "?name=evil")
	has(t, w, "nem használható")
	hasNot(t, w, "SECRET", secret)
}

// A suggestion is for an access that is not set up yet: in one that works without
// a port it would change the port with the next save.
func TestSettingsSuggestNothingForAnAccessInUse(t *testing.T) {
	s := newOffice(t)
	s.key(t, "shop", "deploy")
	s.pluginFile(t, "reach", echoPlugin("reach"))
	s.manifestFile(t, "reach", `{"options":{"a":{"type":"string"}},"needs":{"ssh":{"user":"logs","port":2222}}}`)
	s.broken(t, "shop", `{"plugins":[{"name":"reach","allow":["ssh"],"ssh":{"allowedCIDRs":["10.0.0.0/24"],"user":"logs","identityFile":"ssh/keys/deploy"}}]}`)
	sam := s.sysadmin(t, "sam")
	hasNot(t, sam.get(plugURL+"?name=reach"), `value="2222"`)
	redirect(t, s.settle(t, sam, "reach", "opt.a", "x"), plugURL+"?done=saved&name=reach")
	if got := s.block(t, "reach"); strings.Contains(got, "port") || !strings.Contains(got, `"a":"x"`) {
		t.Error(got)
	}
}

// Only an address that is entered brings a place for the token with it. For one
// that is there somebody has to ask for it.
func TestSettingsAddNoTokenUnasked(t *testing.T) {
	s := newOffice(t)
	s.pluginFile(t, "api", echoPlugin("api-src"))
	s.manifestFile(t, "api", `{"options":{"a":{"type":"string"}},"needs":{"http":{"token":true}}}`)
	sam := s.sysadmin(t, "sam")
	for _, more := range []string{"", `,"enabled":false`} {
		s.broken(t, "shop", `{"plugins":[{"name":"api","allow":["http"],"http":{"baseURL":"https://api.example"}`+more+`}]}`)
		before := s.file(t, "shop")
		has(t, sam.get(plugURL+"?name=api"), `name="need.http.token"`)
		redirect(t, s.settle(t, sam, "api"), plugURL+"?done=saved&name=api")
		if s.file(t, "shop") != before {
			t.Error("untouched, but changed: " + s.file(t, "shop"))
		}
		redirect(t, s.settle(t, sam, "api", "opt.a", "x", "need.http.url", "https://api.example/v2"), plugURL+"?done=saved&name=api")
		if got := s.block(t, "api"); strings.Contains(got, "tokenFile") {
			t.Error(got)
		}
		redirect(t, sam.post(plugURL+"/settings", append(settingsOf(t, sam.get(plugURL+"?name=api")), "need.http.token", "1")...), plugURL+"?done=saved&name=api")
		if got := s.block(t, "api"); !strings.Contains(got, `"tokenFile":"secrets/api"`) {
			t.Error(got)
		}
		w := sam.get(plugURL + "?name=api")
		has(t, w, plugURL+`/token"`)
		hasNot(t, w, `name="need.http.token"`)
	}
}

// What a running plugin needs cannot be taken from it with the form.
func TestSettingsLeaveARunningPluginWhatItNeeds(t *testing.T) {
	s := newOffice(t)
	s.key(t, "shop", "deploy")
	dir := t.TempDir()
	must(t, s.st.SetGrants("shop", store.Grants{Roots: []string{dir}}))
	s.pluginFile(t, "runs", echoPlugin("runs-src"))
	const file = `{"options":{"region":{"type":"string","required":true},"zone":{"type":"string","required":true},"list":{"type":"array","required":true},"free":{"type":"string"}},"needs":{"ssh":{},"fs":{},"http":{}}}`
	s.manifestFile(t, "runs", file)
	block := `{"plugins":[{"name":"runs","opts":{"region":"eu","list":[1],"free":"x"},"allow":["ssh","fs","http"],"ssh":{"allowedCIDRs":["10.0.0.0/24"],"user":"logs","port":2222,"identityFile":"ssh/keys/deploy"},"fs":{"roots":["` + dir + `"]},"http":{"baseURL":"https://api.example"}}]}`
	s.broken(t, "shop", block)
	sam := s.sysadmin(t, "sam")
	for _, kv := range [][]string{{"opt.region", " "}, {"opt.list", "\n"}, {"need.fs.roots", ""}, {"need.http.url", ""}, {"need.ssh.networks", "", "need.ssh.key", "", "need.ssh.user", ""}, {"need.ssh.key", ""}} {
		w := s.settle(t, sam, "runs", append(kv, "opt.free", "typed")...)
		code(t, w, 400)
		checkPage(t, kv[0], w)
		has(t, w, "kapcsold ki", `value="typed"`)
		if n := strings.Count(w.Body.String(), `<p class="bad"`); n != len(kv)/2 {
			t.Errorf("%q: %d errors at the fields: %s", kv, n, w.Body)
		}
	}
	if s.file(t, "shop") != block {
		t.Error("saved")
	}
	// The zone was missing before, and does not keep the rest from being saved.
	redirect(t, s.settle(t, sam, "runs", "opt.free", ""), plugURL+"?done=saved&name=runs")
	// An access that the plugin can do without can be taken away.
	s.manifestFile(t, "runs", strings.Replace(file, `"ssh":{}`, `"ssh":{"optional":true}`, 1))
	redirect(t, s.settle(t, sam, "runs", "need.ssh.networks", "", "need.ssh.key", ""), plugURL+"?done=saved&name=runs")
	if got := s.block(t, "runs"); !strings.Contains(got, `"allow":["fs","http"]`) {
		t.Error(got)
	}
	// Off, all of it can be.
	s.broken(t, "shop", strings.Replace(block, `"name":"runs"`, `"name":"runs","enabled":false`, 1))
	redirect(t, s.settle(t, sam, "runs", "opt.region", "", "need.fs.roots", "", "need.http.url", ""), plugURL+"?done=saved&name=runs")
}

// After a refused save the page has what was sent, not suggestions.
func TestRefusedSettingsStayAsSent(t *testing.T) {
	s := newOffice(t)
	s.key(t, "shop", "deploy")
	s.pluginFile(t, "reach", echoPlugin("reach"))
	s.manifestFile(t, "reach", `{"options":{"n":{"type":"integer"}},"needs":{"ssh":{"user":"logs","port":2222},"http":{"token":true}}}`)
	sam := s.sysadmin(t, "sam")
	for _, block := range []string{`{}`, `{"allowedCIDRs":["10.0.0.0/24"],"user":"logs","port":2222,"identityFile":"ssh/keys/deploy"}`} {
		s.broken(t, "shop", `{"plugins":[{"name":"reach","enabled":false,"ssh":`+block+`,"http":{"baseURL":"https://api.example"}}]}`)
		sent := settingsOf(t, sam.get(plugURL+"?name=reach"), "opt.n", "many", "need.ssh.user", "", "need.ssh.port", "")
		sent = append(sent, "need.http.allow", "1", "need.http.token", "1")
		w := sam.post(plugURL+"/settings", sent...)
		code(t, w, 400)
		got := settingsOf(t, w)
		for _, name := range []string{"need.ssh.user", "need.ssh.port"} {
			if v := got[slices.Index(got, name)+1]; v != "" {
				t.Errorf("%s is %q", name, v)
			}
		}
		if !slices.Contains(got, "need.http.allow") || !slices.Contains(got, "need.http.token") {
			t.Errorf("a box is not ticked any more: %q", got)
		}
	}
}

// The pattern can be wrong, so it does not stop anybody.
func TestUnfitSettingsOnlyWarn(t *testing.T) {
	s := newOffice(t)
	long := strings.Repeat("long ", 60)
	s.pluginFile(t, "asks", echoPlugin("asks-src"))
	s.manifestFile(t, "asks", `{"options":{"code":{"type":"string","title":"Code","pattern":"^long ","example":"`+long+`"},"mode":{"type":"string","enum":["a","b"]}}}`)
	s.broken(t, "shop", `{"plugins":[{"name":"asks","enabled":false,"opts":{"code":"short","mode":"c"}}]}`)
	sam := s.sysadmin(t, "sam")
	has(t, sam.get(plugURL+"?name=asks"), "2 beállítás értéke nem megfelelő: Code (code), mode")
	w := s.settle(t, sam, "asks", "opt.code", "other")
	code(t, w, 400)
	has(t, w, "JSON-ként")
	_, notice, _ := strings.Cut(w.Body.String(), `<p class="notice bad"`)
	if notice, _, _ = strings.Cut(notice, "</p>"); len(notice) > 400 {
		t.Error(notice)
	}
	redirect(t, s.act(t, sam, "/try", "asks"), plugURL+"?done=plugin-tried")
	has(t, sam.get(plugURL+"?name=asks"), "sikerült", "nem megfelelő")
	redirect(t, s.act(t, sam, "/disabled", "asks", "value", "0"), plugURL+"?done=plugin-enabled")
}

func TestSettingsAreWrittenAsTyped(t *testing.T) {
	s := newOffice(t)
	s.pluginFile(t, "asks", echoPlugin("asks"))
	s.manifestFile(t, "asks", `{"options":{"a<b":{"type":"string"},"l":{"type":"array"}},"needs":{"http":{"token":true}}}`)
	s.broken(t, "shop", `{"plugins":[{"name":"other","enabled":false,"opts":{"q":"x&y"}},{"name":"asks","enabled":false}]}`)
	sam := s.sysadmin(t, "sam")
	redirect(t, s.settle(t, sam, "asks", "opt.a<b", "<a> & b", "opt.l", `["c&d"]`, "need.http.url", "https://api.example/a&b"), plugURL+"?done=saved&name=asks")
	if got := s.file(t, "shop"); strings.Contains(got, `\u00`) || !strings.Contains(got, "<a> & b") || !strings.Contains(got, "x&y") || !strings.Contains(got, "a&b") {
		t.Error(got)
	}
}

func TestSettingsSayWhoWroteThem(t *testing.T) {
	s := newOffice(t)
	sam := s.webservers(t, "")
	for _, more := range []string{"", `,"git":"https://git.example/webservers.git"`, `,"allow":["ssh"]`} {
		s.broken(t, "shop", `{"plugins":[{"name":"webservers"`+more+`}]}`)
		w := sam.get(plugURL + "?name=webservers")
		has(t, w, "a plugin szerzőjétől", `class="from-plugin"`)
		primary := regexp.MustCompile(`class="(?:button )?primary"[^>]*`).FindAllString(w.Body.String(), -1)
		if len(primary) != 1 || !strings.Contains(primary[0], "Beállítások mentése") {
			t.Errorf("%s: %q", more, primary)
		}
	}
	// Nothing of the access is there yet, so there is nothing that could be emptied.
	s.manifestFile(t, "webservers", `{"needs":{"ssh":{}}}`)
	redirect(t, s.settle(t, sam, "webservers", "need.ssh.networks", " "), plugURL+"?done=saved&name=webservers")
}

// Somebody took the network of the hint for the one to enter.
func TestSettingsOfTheExample(t *testing.T) {
	s := newOffice(t)
	s.key(t, "shop", "deploy")
	s.pluginFile(t, "reach", echoPlugin("reach"))
	s.manifestFile(t, "reach", `{"options":{"prefix":{"type":"string","example":"10.0.0"}},"needs":{"ssh":{}}}`)
	s.broken(t, "shop", `{"plugins":[{"name":"reach","enabled":false}]}`)
	sam := s.sysadmin(t, "sam")
	const page = plugURL + "?name=reach"
	const atField, atStep = "Ez a fenti példa hálózata. Biztosan ebben vannak a szervereid?", "a hálózat a példáé: biztosan a tiéd?"
	w := sam.get(page)
	has(t, w, "A te szervereid hálózata", "a szerverek üzemeltetője tudja", "Csak példa a jelölésre", "Csak példa, a sajátodat írd be:", "más jelöléssel ugyanezt a hálózatot")
	hasNot(t, w, atField, atStep)
	body := w.Body.String()
	if strings.Index(body, "A te szervereid") > strings.Index(body, "10.0.0.0/24") {
		t.Error("the example is first")
	}
	save := func(networks string) *httptest.ResponseRecorder {
		t.Helper()
		redirect(t, s.settle(t, sam, "reach", "need.ssh.networks", networks, "need.ssh.user", "logs", "need.ssh.key", "ssh/keys/deploy"), plugURL+"?done=saved&name=reach")
		w := sam.get(page)
		checkPage(t, networks, w)
		return w
	}
	for _, networks := range []string{"10.0.0.0/24", "10.0.0.5", "10.0.0.7/24", "10.0.0.0/24\n10.0.0.5"} {
		has(t, save(networks), atField, atStep)
	}
	for _, networks := range []string{"10.0.1.0/24", "10.0.0.0/24, 10.0.1.0/24", "10.0.0.0/25"} {
		hasNot(t, save(networks), atField, atStep)
	}

	// It stops nothing, and a success does not hide it.
	save("10.0.0.0/24")
	redirect(t, s.act(t, sam, "/try", "reach"), plugURL+"?done=plugin-tried")
	w = sam.get(page)
	has(t, w, atStep, "A kipróbálás sikerült")
	if got := primaries(w); len(got) != 1 || got[0] != "Bekapcsolás" {
		t.Errorf("primary buttons %q", got)
	}
	redirect(t, s.act(t, sam, "/disabled", "reach", "value", "0"), plugURL+"?done=plugin-enabled")
	has(t, sam.get(page), atField)
	sam.post("/language", "lang", "en")
	has(t, sam.get(page), "This is the network of the example above. Are your servers really in it?", "The network of your servers", "Only an example of the notation", "the same network in another notation")

	// A plugin without settings has none to compare.
	s.manifestFile(t, "reach", `{"needs":{"ssh":{}}}`)
	hasNot(t, sam.get(page), "in another notation")
}
