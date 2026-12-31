package web

import (
	"bytes"
	"context"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/skromesch/mcplogview-go/internal/hub/access"
	"github.com/skromesch/mcplogview-go/internal/pluginmgr"
)

// headOf is the part of the page of a plugin above its facts and steps.
func headOf(t *testing.T, w *httptest.ResponseRecorder) *httptest.ResponseRecorder {
	t.Helper()
	body := detailOf(t, w).Body.String()
	_, head, ok := strings.Cut(body, `<div class="head">`)
	for _, end := range []string{"<dl", "<section"} {
		head, _, _ = strings.Cut(head, end)
	}
	if !ok {
		t.Fatalf("no head: %s", body)
	}
	return &httptest.ResponseRecorder{Code: w.Code, Body: bytes.NewBufferString(head)}
}

var foldedStep = regexp.MustCompile(`<li id="step-(\w+)"><details( open)?>`)

// opened names the steps that are not folded.
func opened(w *httptest.ResponseRecorder) (out string) {
	for _, m := range foldedStep.FindAllStringSubmatch(w.Body.String(), -1) {
		if m[2] != "" {
			out += m[1] + " "
		}
	}
	return strings.TrimSpace(out)
}

// The switch stands beside the title, tells what keeps it from being pressed, and
// is the one of its kind.
func TestSwitchInTheHead(t *testing.T) {
	const (
		page   = plugURL + "?name=far"
		turnOn = `aria-label="Bekapcsolás: far"`
		off    = `aria-label="Kikapcsolás: far"`
		cannot = `<button type="button" aria-disabled="true" aria-describedby="switch-why" aria-label="Bekapcsolás: far">`
	)
	s := newOffice(t)
	s.key(t, "shop", "deploy")
	s.broken(t, "shop", `{"plugins":[{"name":"far","enabled":false}]}`)
	sam := s.sysadmin(t, "sam")
	see := func(steps string, texts ...string) *httptest.ResponseRecorder {
		t.Helper()
		w := sam.get(page)
		checkPage(t, steps, w)
		has(t, headOf(t, w), texts...)
		if n := strings.Count(w.Body.String(), turnOn) + strings.Count(w.Body.String(), off); n != 1 {
			t.Errorf("%d switches", n)
		}
		if got := opened(w); got != steps {
			t.Errorf("open: %q, want %q", got, steps)
		}
		return w
	}
	first := func(w *httptest.ResponseRecorder, want string) {
		t.Helper()
		if got := primaries(w); len(got) != 1 || got[0] != want {
			t.Errorf("primary buttons %q, want %q", got, want)
		}
	}
	first(see("files", ">kikapcsolva<", cannot, `id="switch-why"`, "Még nincsenek fájljai a szerveren", `href="#step-files"`), "Feltöltés és telepítés")

	s.pluginFile(t, "far", `return { api_version = 1, setup = function(o) if o and o.region == "bad" then error("boom") end
  mcp.source.register{ id = "far", label = "Far", children = function() return {} end, read = function() return { lines = {} } end } end }`)
	s.manifestFile(t, "far", `{"options":{"region":{"type":"string","required":true}},"needs":{"ssh":{}}}`)
	w := see("settings", cannot, "2 kötelező beállítás hiányzik: region, SSH hozzáférés", `href="#step-settings"`)
	first(w, "Beállítások mentése")
	hasNot(t, headOf(t, w), plugURL+`/disabled"`)
	w = s.settle(t, sam, "far", "opt.region", "eu", "need.ssh.networks", "10.0.0.0/99")
	code(t, w, 400)
	first(w, "Beállítások mentése")
	has(t, headOf(t, w), cannot, "Amit beírtál, még nincs elmentve. 2 kötelező beállítás hiányzik")

	// Ready, before a trial.
	fill := func(region string) {
		t.Helper()
		redirect(t, s.settle(t, sam, "far", "opt.region", region, "need.ssh.networks", "10.0.1.0/24", "need.ssh.user", "logs", "need.ssh.key", "ssh/keys/deploy"), plugURL+"?done=saved&name=far")
	}
	fill("eu")
	w = see("try", plugURL+`/disabled"`, `class="primary" `+turnOn, "A hub bekapcsolás előtt kipróbálja")
	first(w, "Bekapcsolás")
	hasNot(t, headOf(t, w), "aria-disabled")
	has(t, w, `href="#plugin-switch"`)

	// A refused form is open, with what was entered.
	w = s.settle(t, sam, "far", "opt.region", "")
	redirect(t, w, plugURL+"?done=saved&name=far")
	fill("eu")
	w = s.settle(t, sam, "far", "need.ssh.networks", "10.0.0.0/99")
	code(t, w, 400)
	has(t, w, "10.0.0.0/99")
	if got := opened(w); got != "settings" {
		t.Errorf("open after a refusal: %q", got)
	}
	// Switching on would drop it.
	first(w, "Beállítások mentése")
	has(t, headOf(t, w), "Amit beírtál, még nincs elmentve.", `href="#step-settings"`, plugURL+`/disabled"`)
	hasNot(t, headOf(t, w), "aria-disabled")
	if b := w.Body.String(); strings.Count(b, `<summary><h3 class="step">`) != 3 || strings.Contains(b, `role="heading"`) {
		t.Error("the titles of the steps are no headings")
	}

	redirect(t, s.act(t, sam, "/try", "far"), plugURL+"?done=plugin-tried")
	first(see("try", "Az utolsó kipróbálás sikerült", `href="#step-try"`), "Bekapcsolás")
	fill("bad")
	redirect(t, s.act(t, sam, "/try", "far"), plugURL+"?done=plugin-try-failed")
	w = see("settings try", "Az utolsó kipróbálás nem sikerült", "boom", `href="#step-try"`, plugURL+`/disabled"`)
	first(w, "Beállítások mentése")
	hasNot(t, headOf(t, w), "aria-disabled", `class="primary" `+turnOn)

	fill("eu")
	redirect(t, s.act(t, sam, "/disabled", "far", "value", "0", "stay", "1"), plugURL+"?done=plugin-enabled&name=far")
	w = sam.get(page + "&done=plugin-enabled")
	has(t, headOf(t, w), "Következő lépések:", `href="#host-title"`, "olvass bele")
	hasNot(t, headOf(t, w), "kapcsold be")
	w = see("", ">fut<", off, plugURL+`/disabled"`)
	hasNot(t, headOf(t, w), "Következő", `class="primary" `+off, "danger", "aria-disabled")
	has(t, w, "Eltávolítás</h2>")
	hasNot(t, w, "Kikapcsolás vagy eltávolítás")
	sam.post("/language", "lang", "en")
	has(t, headOf(t, sam.get(page)), "running", "Switch off: far")

	// The others see the state at the same place, but no switch.
	paul := s.person(t, "paul", on("project", "shop", access.Admin))
	w = paul.get(page)
	has(t, headOf(t, w), ">fut<")
	hasNot(t, w, off, turnOn, "switch-why")
}

func TestSwitchOfABrokenBlock(t *testing.T) {
	s := newOffice(t)
	s.pluginFile(t, "far", echoPlugin("far"))
	s.broken(t, "shop", `{"plugins":[{"name":"far","enabled":false,"allow":["ssh"]}]}`)
	sam := s.sysadmin(t, "sam")
	w := sam.get(plugURL + "?name=far")
	checkPage(t, "broken", w)
	has(t, headOf(t, w), `aria-disabled="true"`, "A blokk hibás", `href="#step-settings"`)
	code(t, s.act(t, sam, "/disabled", "far", "value", "0"), 400)

	// A missing token keeps the plugin from its API only.
	s.prices(t, obj{"baseURL": "https://api.example", "tokenFile": "secrets/prices"}, "enabled", false)
	s.pluginFile(t, "prices", echoPlugin("p"))
	w = sam.get(plugURL + "?name=prices")
	has(t, headOf(t, w), "Hiányzik az API tokenje", `href="#token-title"`, plugURL+`/disabled"`)
	if got := primary.FindAllString(w.Body.String(), -1); len(got) != 1 || !strings.Contains(got[0], "Token mentése: prices") {
		t.Errorf("primary buttons %q", got)
	}
	redirect(t, s.act(t, sam, "/disabled", "prices", "value", "0"), plugURL+"?done=plugin-enabled")
}

// The field for a new server says whose address belongs there.
func TestHintForANewServer(t *testing.T) {
	s := newOffice(t)
	s.key(t, "shop", "deploy")
	s.pluginFile(t, "far", echoPlugin("far"))
	s.broken(t, "shop", `{"plugins":[{"name":"far","allow":["ssh"],"ssh":{"allowedCIDRs":["10.0.7.0/24","10.0.8.0/24"],"user":"logs","identityFile":"ssh/keys/deploy"}}]}`)
	const page = plugURL + "?name=far"
	w := s.sysadmin(t, "sam").get(page)
	checkPage(t, "host", w)
	has(t, w, `aria-describedby="host-hint"`, "Az egyik szervered címe, az engedélyezett hálózatokból:", "<code>10.0.7.0/24</code>, <code>10.0.8.0/24</code>")
	hasNot(t, w, "10.0.0.5")
	// Which addresses the block allows is not for the admins of the project.
	w = s.person(t, "paul", on("project", "shop", access.Admin)).get(page)
	has(t, w, "Az egyik szervered címe, az engedélyezett hálózatokból.")
	hasNot(t, w, "10.0.7.0", "10.0.0.5")
}

func TestExamplesAreInOnePlace(t *testing.T) {
	b, err := os.ReadFile("templates/plugins.html")
	must(t, err)
	if strings.Contains(string(b), "10.0.0") {
		t.Error("the template has an example address of its own")
	}
}

// A panic is a failed check, so the next page does not begin another one.
func TestUpdateCheckThatPanics(t *testing.T) {
	s, sam, _ := followed(t, demoBlock)
	calls := 0
	s.latest = func(context.Context, pluginmgr.Repo) (string, error) { calls++; panic("SECRET") }
	for range 3 {
		sam.get(demoPage)
		s.idle(t)
	}
	w := sam.get(demoPage)
	has(t, w, "nem ellenőrizhető", "A részletek a hub naplójában vannak")
	hasNot(t, w, "SECRET")
	if calls != 1 {
		t.Errorf("%d checks", calls)
	}
	if log := s.log.String(); !strings.Contains(log, "panic") || strings.Contains(log, "SECRET") {
		t.Error(log)
	}
}
