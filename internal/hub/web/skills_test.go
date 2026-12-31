package web

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/skromesch/mcplogview-go/internal/hub/access"
	"github.com/skromesch/mcplogview-go/internal/hub/mcpapi"
	"github.com/skromesch/mcplogview-go/internal/hub/project"
)

const skillURL = "/projects/shop/skills"

// skill writes the skill of a source and returns the digest of its file.
func (s *site) skill(t *testing.T, id, source, text string) string {
	t.Helper()
	_, old, err := project.ReadSkill(s.paths(t, id), source)
	must(t, err)
	_, err = project.SaveSkill(s.paths(t, id), source, old, text)
	must(t, err)
	_, digest, err := project.ReadSkill(s.paths(t, id), source)
	must(t, err)
	return digest
}

// digest names the state of the project's config file, as the pages do.
func (s *site) digest(t *testing.T, id string) string {
	t.Helper()
	text := s.file(t, id)
	if text == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:])
}

// digestOf0 is digestOf for a page that may have none.
func digestOf0(w *httptest.ResponseRecorder) string {
	if m := digestField.FindStringSubmatch(w.Body.String()); m != nil {
		return m[1]
	}
	return ""
}

// logSkill asks get_log_skill of the MCP endpoint.
func (s *site) logSkill(t *testing.T, p *person, source string) string {
	t.Helper()
	secret, _, err := s.st.CreateToken(p.user.ID, "laptop", 30)
	must(t, err)
	args, err := json.Marshal(obj{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": obj{"name": "get_log_skill", "arguments": obj{"sourceId": source}}})
	must(t, err)
	r := httptest.NewRequest("POST", "/p/shop/mcp", strings.NewReader(string(args)))
	for k, v := range map[string]string{"Content-Type": "application/json", "Accept": "application/json, text/event-stream", "Authorization": "Bearer " + secret, "Mcp-Protocol-Version": "2025-11-25"} {
		r.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	mcpapi.New(s.st, s.d.Manager, s.Accepts, s.log).ServeHTTP(w, r)
	code(t, w, 200)
	return w.Body.String()
}

func TestSkillPages(t *testing.T) {
	s := newOffice(t)
	s.key(t, "shop", "deploy")
	s.sources(t, "shop", sshSource("web"), sshSource("db"))
	p := s.person(t, "paul", on("project", "shop", access.Admin))
	reader := s.person(t, "rita", on("project", "shop", access.Reader))
	w := p.get(skillURL)
	code(t, w, 200)
	checkPage(t, "skills", w)
	has(t, w, "web", "db", "nincs", skillURL+"?id=web")
	has(t, p.get(skillURL+"?id=web"), skillURL+"/edit?id=web", "Skill írása")
	hasNot(t, w, ">van<")

	w = p.get(skillURL + "/edit?id=web")
	checkPage(t, "skill form", w)
	hasNot(t, w, skillURL+"/delete")
	text := "---\r\nname: web-help\r\n---\r\n# Áttekintés\r\n<script>alert(1)</script>\r\n</textarea>"
	redirect(t, p.post(skillURL+"/edit", "digest", digestOf(t, w), "id", "web", "text", text), skillURL+"?done=skill-saved")
	r := s.lastChange(t)
	if r.Action != "skill edit" || r.Source != "web" || r.Project != "shop" || r.Result != "ok" || r.Args != fmt.Sprintf("bytes=%d", len(strings.ReplaceAll(text, "\r\n", "\n"))) {
		t.Errorf("audit row %+v", r)
	}
	if got := s.logSkill(t, reader, "web"); !strings.Contains(got, "web-help") || !strings.Contains(got, "Áttekintés") || !strings.Contains(got, `\"file\"`) && !strings.Contains(got, `"origin":"file"`) {
		t.Errorf("get_log_skill: %s", got)
	}
	w = p.get(skillURL + "?done=skill-saved")
	has(t, w, ">van<", ">nincs<", "A skillt elmentetted")
	w = p.get(skillURL + "/edit?id=web")
	checkPage(t, "skill form", w) // the text is text
	has(t, w, "name: web-help", "# Áttekintés")
	if strings.Contains(w.Body.String(), "alert(1)</script>") {
		t.Error("the text is not escaped")
	}

	detail := p.get(skillURL + "?id=web")
	checkPage(t, "skill", detail)
	has(t, detail, "name: web-help", "# Áttekintés")
	if strings.Contains(detail.Body.String(), "alert(1)</script>") {
		t.Error("the text is not escaped in the details")
	}

	digest := digestOf(t, w)
	w = p.post(skillURL+"/delete", "digest", digest, "id", "web")
	code(t, w, 200)
	has(t, w, `name="confirm"`, "web")
	redirect(t, p.post(skillURL+"/delete", "digest", digest, "id", "web", "confirm", "yes"), skillURL+"?done=skill-deleted")
	if r := s.lastChange(t); r.Action != "skill delete" || r.Source != "web" {
		t.Errorf("audit row %+v", r)
	}
	if got := s.logSkill(t, reader, "web"); strings.Contains(got, "web-help") {
		t.Errorf("get_log_skill: %s", got)
	}
}

func TestSkillRefusals(t *testing.T) {
	s := newOffice(t)
	s.sources(t, "shop", sshSource("web"), sshSource("../mcplogview"))
	p := s.person(t, "paul", on("project", "shop", access.Admin))
	digest := s.skill(t, "shop", "web", "first")
	changed := s.skill(t, "shop", "web", "second")
	before := s.dump(t)
	save := func(want int, msg, text, digest, id string) {
		t.Helper()
		w := p.post(skillURL+"/edit", "digest", digest, "id", id, "text", text)
		code(t, w, want)
		has(t, w, msg)
		if want != 404 {
			has(t, w, `value="`+digest+`"`, strings.ToValidUTF8(text, "\uFFFD"))
		}
	}
	save(409, "A beállítás közben megváltozott, töltsd újra", "my text", digest, "web")
	save(409, "A beállítás közben megváltozott, töltsd újra", "my text", "", "web")
	save(400, "legfeljebb 256 KB", strings.Repeat("a", 256<<10+1), changed, "web")
	save(400, "érvénytelen karakter", "a\xffb", changed, "web")
	save(400, "üres", "", changed, "web")
	save(400, "nem lehet fájlnév", "{}", "", "../mcplogview")
	save(404, "", "x", "", "nope")
	save(404, "", "x", "", "")
	code(t, p.get(skillURL+"/edit?id=nope"), 404)
	code(t, p.get(skillURL+"/edit?id=../mcplogview"), 400)
	code(t, p.post(skillURL+"/delete", "digest", digest, "id", "web", "confirm", "yes"), 409)
	code(t, p.post(skillURL+"/delete", "digest", "", "id", "../mcplogview", "confirm", "yes"), 400)
	if s.dump(t) != before {
		t.Error("something changed")
	}
}

// The browser sends three bytes for most characters that are no ASCII letters.
func TestLargestSkillFitsTheForm(t *testing.T) {
	s := newOffice(t)
	s.sources(t, "shop", sshSource("web"))
	p := s.person(t, "paul", on("project", "shop", access.Admin))
	line := strings.Repeat("ő", 31) + "\r\n" // 63 bytes when stored
	text := strings.Repeat(line, project.MaxSkill/63)
	redirect(t, p.post(skillURL+"/edit", "digest", "", "id", "web", "text", text), skillURL+"?done=skill-saved")
}

func TestSkillLinksAreNotFollowed(t *testing.T) {
	s := newOffice(t)
	s.sources(t, "shop", sshSource("web"))
	p := s.person(t, "paul", on("project", "shop", access.Admin))
	secret := filepath.Join(t.TempDir(), "secret.md")
	must(t, os.WriteFile(secret, []byte("SECRET"), 0o600))
	dir := s.paths(t, "shop").Skills()
	must(t, os.Symlink(secret, filepath.Join(dir, "web.md")))
	try := func(want int) {
		t.Helper()
		w := p.get(skillURL + "/edit?id=web")
		code(t, w, want)
		hasNot(t, w, "SECRET", s.d.Settings.DataDir)
		hasNot(t, p.get(skillURL+"?id=web"), "SECRET", s.d.Settings.DataDir)
		w = p.post(skillURL+"/edit", "digest", "", "id", "web", "text", "mine")
		code(t, w, want)
		hasNot(t, w, "SECRET", s.d.Settings.DataDir)
		if b, _ := os.ReadFile(secret); string(b) != "SECRET" {
			t.Error("the target changed")
		}
	}
	try(400)
	must(t, os.RemoveAll(dir))
	must(t, os.Symlink(filepath.Dir(secret), dir))
	try(500)
	if entries, _ := os.ReadDir(filepath.Dir(secret)); len(entries) != 1 {
		t.Errorf("the folder outside has %v", entries)
	}
	code(t, p.get(skillURL), 200)
}

func TestSkillsInAnotherFolder(t *testing.T) {
	s := newOffice(t)
	p := s.person(t, "paul", on("project", "shop", access.Admin))
	s.broken(t, "shop", `{"skillsDir":"notes","sources":[{"id":"x","label":"X"}]}`)
	has(t, p.get(skillURL), "másik mappát jelöl ki")
	has(t, p.get(skillURL+"/edit?id=x"), "másik mappát jelöl ki")
}
