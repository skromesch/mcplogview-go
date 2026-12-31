package web

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/skromesch/mcplogview-go/internal/hub/access"
	"github.com/skromesch/mcplogview-go/internal/hub/lang"
)

// skilled gives the source tree with the skill text, and bare without one.
func skilled(text string) string {
	var quoted strings.Builder // Lua has no \u
	for _, b := range []byte(text) {
		fmt.Fprintf(&quoted, `\%03d`, b)
	}
	return `return { api_version = 1, setup = function()
  local function no() error("ran") end
  mcp.source.register{ id = "tree", label = "The tree", children = no, read = no }
  mcp.source.register{ id = "bare", label = "Bare", children = no, read = no }
  mcp.skill.register{ source = "tree", text = "` + quoted.String() + `" }
end }`
}

func TestSkillsOfPlugins(t *testing.T) {
	const text = "# How to read it\n\n<script>alert(1)</script>\nbegin with the errors"
	const page = skillURL + "?plugin=demo&id=tree"
	s := newOffice(t)
	s.pluginFile(t, "demo", skilled(text))
	s.broken(t, "shop", `{"plugins":[{"name":"demo"}]}`)
	paul := s.person(t, "paul", on("project", "shop", access.Admin))
	rita := s.person(t, "rita", on("project", "shop", access.Reader))

	w := paul.get(skillURL)
	code(t, w, 200)
	checkPage(t, "skills", w)
	has(t, w, "Pluginekből", "tree", "bare", ">van<", ">nincs<", skillURL+"?")
	hasNot(t, w, "még nincs forrás", "Saját források")
	if at := onPage(t, w.Body.String()); at["demo/tree"] == "" || at["demo/bare"] == "" || len(at) != 2 {
		t.Errorf("%v", at)
	}
	w = paul.get(page)
	code(t, w, 200)
	checkPage(t, "skill", w)
	has(t, detailOf(t, w), "<h1>tree</h1>", "# How to read it", "begin with the errors", ">demo</a> plugin adja", "itt nem szerkeszthető", plugURL+"?name=demo")
	if b := w.Body.String(); strings.Contains(b, "<script>alert") || !strings.Contains(b, "&lt;script&gt;alert") {
		t.Error("the text is not escaped")
	}
	hasNot(t, w, "/skills/edit", "/skills/delete")
	w = paul.get(skillURL + "?plugin=demo&id=bare")
	has(t, detailOf(t, w), "A plugin ehhez a forráshoz nem ad skillt")
	hasNot(t, w, "/skills/edit")
	for _, target := range []string{"?plugin=demo&id=none", "?plugin=other&id=tree", "?plugin=demo", "?id=tree"} {
		code(t, paul.get(skillURL+target), 404)
	}
	code(t, paul.get(skillURL+"/edit?id=tree"), 404)

	// It is what the agents of the project get, also those of its admin.
	for _, p := range []*person{paul, rita} {
		if got := s.logSkill(t, p, "tree"); !strings.Contains(got, "begin with the errors") {
			t.Error(got)
		}
	}
	code(t, rita.get(page), 403)
	code(t, s.person(t, "nora").get(page), 404)

	// A file with the id does not count, over MCP or here.
	s.skill(t, "shop", "tree", "from a file")
	if got := s.logSkill(t, rita, "tree"); strings.Contains(got, "from a file") {
		t.Error(got)
	}
	hasNot(t, paul.get(page), "from a file")

	// Beside the project's own.
	s.key(t, "shop", "deploy")
	own, err := json.Marshal(obj{"sources": []obj{sshSource("web")}, "plugins": []obj{{"name": "demo"}}})
	must(t, err)
	s.broken(t, "shop", string(own))
	has(t, paul.get(skillURL), "Saját források", "Pluginekből", "<b>web</b>")
	has(t, paul.get(skillURL+"/edit?id=web"), "Pluginekből")

	w = paul.get(plugURL + "?name=demo")
	checkPage(t, "plugin", w)
	has(t, detailOf(t, w), skillURL+"?id=tree&plugin=demo", "nincs skillje")
	paul.post("/language", "lang", "en")
	has(t, paul.get(page), "From plugins", "It comes from the plugin", "changes with a new version", "cannot be edited here")

	s.broken(t, "shop", `{"plugins":[{"name":"demo","enabled":false}]}`)
	code(t, paul.get(page), 404)
	hasNot(t, paul.get(skillURL), "From plugins", "tree")
}

func TestLongSkillOfAPlugin(t *testing.T) {
	s := newOffice(t)
	s.pluginFile(t, "demo", skilled("start "+lang.T("one", "two")+strings.Repeat(" word", maxSkillShown/5)+" THE-END"))
	s.broken(t, "shop", `{"plugins":[{"name":"demo"}]}`)
	w := s.person(t, "paul", on("project", "shop", access.Admin)).get(skillURL + "?plugin=demo&id=tree")
	checkPage(t, "long", w) // it has no marks of the languages
	has(t, w, "start ", "Itt csak az eleje látható")
	hasNot(t, w, "THE-END")
}

// The page tells about characters that a reader of it cannot see.
func TestHiddenCharactersInASkill(t *testing.T) {
	const hidden, cut = "olyan karakterek is vannak, amelyek itt nem látszanak", "csak az eleje"
	full := strings.Repeat("w", maxSkillShown)
	for text, want := range map[string][2]bool{ // hidden, cut
		"a\r\n\n\n\n\tb\u00a0ő\n": {},
		"a\u200bb":                {true, false},
		"a\u202eb":                {true, false},
		"\u200b":                  {true, false},
		full + "\n\n":             {},
		"a\n" + strings.Repeat("\n", maxSkillShown): {},
		full + "\u200b": {true, false},
		full + "w":      {false, true},
	} {
		s := newOffice(t)
		s.pluginFile(t, "demo", skilled(text))
		s.broken(t, "shop", `{"plugins":[{"name":"demo"}]}`)
		b := s.person(t, "paul", on("project", "shop", access.Admin)).get(skillURL + "?plugin=demo&id=tree").Body.String()
		if got := [2]bool{strings.Contains(b, hidden), strings.Contains(b, cut)}; got != want {
			t.Errorf("%.20q: %v, want %v", text, got, want)
		}
	}

	s := newOffice(t)
	paul := s.person(t, "paul", on("project", "shop", access.Admin))
	s.sources(t, "shop", sshSource("web"), sshSource("db"))
	s.skill(t, "shop", "web", "a\u200bb")
	s.skill(t, "shop", "db", "plain\r\n\ttext\n")
	w := paul.get(skillURL + "?id=web")
	checkPage(t, "own", w)
	has(t, w, hidden)
	hasNot(t, paul.get(skillURL+"?id=db"), hidden)
}

func TestTrialNamesTheSkills(t *testing.T) {
	s := newOffice(t)
	s.pluginFile(t, "demo", skilled("x"))
	s.broken(t, "shop", `{"plugins":[{"name":"demo","enabled":false}]}`)
	sam := s.sysadmin(t, "sam")
	redirect(t, s.act(t, sam, "/try", "demo"), plugURL+"?done=plugin-tried")
	w := sam.get(demoPage)
	checkPage(t, "trial", w)
	has(t, w, "<dt>Skillt ad ehhez</dt><dd><code>tree</code></dd>")
	s.pluginFile(t, "demo", echoPlugin("one"))
	s.clk.add(time.Second)
	s.act(t, sam, "/try", "demo")
	has(t, sam.get(demoPage), "<dt>Skillt ad ehhez</dt><dd>egyikhez sem</dd>")
}
