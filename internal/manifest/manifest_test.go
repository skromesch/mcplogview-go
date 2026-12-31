package manifest

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

const webservers = `{
  "description": {"en": "Logs of the web servers", "hu": "A webszerverek logjai"},
  "later": {"any": [1, {"x": null}]},
  "options": {
    "release": {"type": "string", "required": true, "title": "Release", "description": "Three numbers", "example": "1.2.3", "pattern": "^\\d+\\.\\d+\\.\\d+$", "later": 1},
    "folder": {"type": "string", "default": "/var/log/shop"},
    "mode": {"type": "string", "enum": ["fast", "slow"], "required": true},
    "count": {"type": "integer", "default": 12345678901234567890},
    "rate": {"type": "number"},
    "deep": {"type": "boolean", "default": false},
    "servers": {"type": "array", "example": [{"name": "web1", "weight": 5}]},
    "names": {"type": "object"},
    "kept": {"type": "string", "required": true, "default": "x"}
  },
  "needs": {"ssh": {"user": "logs", "port": 2222}, "fs": {"optional": true}, "http": {"token": true}, "later": {}}
}`

func mustParse(t *testing.T, text string) *Manifest {
	t.Helper()
	m, err := Parse([]byte(text))
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func TestParse(t *testing.T) {
	m := mustParse(t, "\ufeff"+webservers)
	if m.Description != (Text{"Logs of the web servers", "A webszerverek logjai"}) || m.Digest == "" {
		t.Errorf("%+v", m)
	}
	var names []string
	for _, o := range m.Options {
		names = append(names, o.Name)
	}
	if got := strings.Join(names, " "); got != "release folder mode count rate deep servers names kept" {
		t.Error(got)
	}
	if o := m.Options[0]; !o.Required || o.Title != (Text{"Release", "Release"}) || Show(o.Example) != "1.2.3" {
		t.Errorf("%+v", o)
	}
	if o := m.Options[3]; Show(o.Default) != "12345678901234567890" {
		t.Errorf("%s", o.Default)
	}
	if m.Options[8].Required { // the default stands in for it
		t.Error("required in spite of its default")
	}
	want := []Need{{Capability: "ssh", User: "logs", Port: 2222}, {Capability: "fs", Optional: true}, {Capability: "http", Token: true}}
	if fmt.Sprint(m.Needs) != fmt.Sprint(want) {
		t.Errorf("%+v", m.Needs)
	}
	for _, text := range []string{`{}`, `{"options":{},"needs":{}}`, `{"needs":{"ssh":{}}}`} {
		mustParse(t, text)
	}
	if d := mustParse(t, `{"description":{"hu":"Csak így"}}`).Description; d.English != "Csak így" || d.Hungarian != "Csak így" {
		t.Errorf("%+v", d)
	}
}

func TestMalformed(t *testing.T) {
	option := func(s string) string { return `{"options":{"mode":` + s + `}}` }
	many := func(n int, item string) string {
		var b strings.Builder
		for i := range n {
			fmt.Fprintf(&b, `,"o%d":%s`, i, item)
		}
		return `{"options":{` + b.String()[1:] + `}}`
	}
	for name, c := range map[string][2]string{
		"empty":            {``, "not valid JSON"},
		"syntax":           {"{\n\"options\": {,}}", "line 2"},
		"two values":       {`{} {}`, "not valid JSON"},
		"list":             {`[]`, "JSON object"},
		"null":             {`null`, "JSON object"},
		"huge":             {`{"x":"` + strings.Repeat("x", MaxSize) + `"}`, "64 KB"},
		"deep":             {`{"x":` + strings.Repeat("[", 30000) + strings.Repeat("]", 30000) + `}`, "nested"},
		"deep object":      {`{"x":` + strings.Repeat(`{"a":`, 40) + "1" + strings.Repeat("}", 40) + `}`, "nested"},
		"not UTF-8":        {"{\"x\":\"\xff\"}", "UTF-8"},
		"repeated":         {`{"options":{"a":{"type":"string"},"a":{"type":"integer"}}}`, "more than once: a"},
		"repeated, spelt":  {`{"options":{},"opt\u0069ons":{}}`, "more than once: options"},
		"repeated, inside": {option(`{"type":"object","example":{"x":1,"x":2}}`), "more than once: x"},
		"options":          {`{"options":[]}`, "options"},
		"needs":            {`{"needs":[]}`, "needs"},
		"thousands":        {many(4000, `{}`), "100 options"},
		"no object":        {option(`"string"`), "mode"},
		"no type":          {option(`{}`), "mode"},
		"other type":       {option(`{"type":"date"}`), "mode"},
		"type of type":     {option(`{"type":["string"]}`), "mode"},
		"required":         {option(`{"type":"string","required":"yes"}`), "required"},
		"default":          {option(`{"type":"integer","default":"1"}`), "default"},
		"example":          {option(`{"type":"array","example":{}}`), "example"},
		"enum type":        {option(`{"type":"string","enum":["a",1]}`), "enum"},
		"enum empty":       {option(`{"type":"string","enum":[]}`), "enum"},
		"enum list":        {option(`{"type":"array","enum":[[1]]}`), "enum"},
		"enum marks":       {option(`{"type":"string","enum":["a\ufdd0"]}`), "enum"},
		"enum default":     {option(`{"type":"string","enum":["a"],"default":"b"}`), "default"},
		"pattern":          {option(`{"type":"string","pattern":"("}`), "pattern"},
		"pattern lookback": {option(`{"type":"string","pattern":"(?=x)"}`), "pattern"},
		"pattern number":   {option(`{"type":"integer","pattern":"1"}`), "pattern"},
		"pattern large":    {option(`{"type":"string","pattern":"(a{500}b{400}){1,1}(c{900})(d{900})(e{900})"}`), "pattern"},
		"patterns large":   {`{"options":{"a":{"type":"string"}` + manyPatterns(20) + `}}`, "together"},
		"pattern default":  {option(`{"type":"string","pattern":"^a$","default":"b"}`), "default"},
		"text":             {option(`{"type":"string","title":5}`), "title"},
		"text inside":      {option(`{"type":"string","title":{"en":5}}`), "title"},
		"empty name":       {`{"options":{"":{"type":"string"}}}`, "name"},
		"marks in a name":  {`{"options":{"a\ufdd0b":{"type":"string"}}}`, "name"},
		"long name":        {`{"options":{"` + strings.Repeat("n", 65) + `":{"type":"string"}}}`, "name"},
		"need":             {`{"needs":{"ssh":true}}`, "ssh"},
		"need user":        {`{"needs":{"ssh":{"user":"-oProxyCommand=x"}}}`, "ssh"},
		"need port":        {`{"needs":{"ssh":{"port":70000}}}`, "ssh"},
		"need token":       {`{"needs":{"http":{"token":"MARK"}}}`, "http"},
		"need optional":    {`{"needs":{"fs":{"optional":1}}}`, "fs"},
	} {
		m, err := Parse([]byte(c[0]))
		var p *Problem
		if m != nil || !errors.As(err, &p) {
			t.Errorf("%s: %+v %v", name, m, err)
			continue
		}
		if !strings.Contains(p.English, c[1]) || p.Hungarian == "" || p.Hungarian == p.English || strings.Contains(p.English+p.Hungarian, "%!") {
			t.Errorf("%s: %+v", name, p)
		}
		if strings.ContainsAny(p.English, "\ufdd0\ufdd1\ufdd2") || strings.Contains(p.English, "MARK") {
			t.Errorf("%s: %q", name, p.English)
		}
	}
}

func TestTextsAreCleanAndShort(t *testing.T) {
	long := strings.Repeat("ő", 5000)
	b, err := json.Marshal(map[string]any{"description": "<b>a</b>\n\n\u202eb\ufdd0c\x00 " + long, "options": map[string]any{"a": map[string]any{
		"type": "string", "title": long, "description": long, "default": "x\ufdd1" + long, "example": long}}})
	if err != nil {
		t.Fatal(err)
	}
	m := mustParse(t, string(b))
	if d := m.Description.English; !strings.HasPrefix(d, "<b>a</b> bc ő") || utf8.RuneCountInString(d) > maxDescription+1 {
		t.Errorf("%q", d)
	}
	o := m.Options[0]
	for _, s := range []string{o.Title.English, o.Description.Hungarian, Show(o.Default), Show(o.Example)} {
		if n := utf8.RuneCountInString(s); n == 0 || n > maxShown+1 || strings.Contains(s, "\ufdd1") {
			t.Errorf("%d %q", n, s)
		}
	}
}

func TestHides(t *testing.T) {
	for _, s := range []string{
		"", "plain text\n\twith white space", "Magyarul: űrhajó", "e\u0301", "\u2764\uFE0F", "1\uFE0F\u20E3", "한국어",
	} {
		if Hides(s) {
			t.Errorf("Hides(%+q) = true", s)
		}
	}
	for _, s := range []string{
		"a\u200Bb", "a\u202Eb", "a\xffb",
		"a\uFE00", "a\uFE01b", "\u2764\uFE0E", "a\U000E0100", "a\U000E01EF", // variation selectors
		"a\u034Fb", "a\u180Bb", "a\u180Cb", "a\u180Db", "a\u180Fb",
		"\uFE0F", " \uFE0F", "\n\uFE0F", "\u2764\uFE0F\uFE0F", "\u200B\uFE0F", "\u3164\uFE0F", // U+FE0F without a visible character before it
		"a\u3164b", "a\u115Fb", "a\u1160b", "a\uFFA0b", "a\u2800b", "a\u17B4b", "a\u17B5b", // blank, though Unicode calls them letters or symbols
	} {
		if !Hides(s) {
			t.Errorf("Hides(%+q) = false", s)
		}
	}
	// Clean leaves them alone.
	for _, s := range []string{"a\uFE00b", "\u2764\uFE0F", "a\U000E0100b", "a\u3164b", "a\u115Fb", "a\u1160b", "a\uFFA0b", "a\u2800b"} {
		if got := Clean(s, 100); got != s {
			t.Errorf("Clean(%+q) = %+q", s, got)
		}
	}
}

func TestCheck(t *testing.T) {
	m := mustParse(t, webservers)
	check := func(opts string) string {
		t.Helper()
		var v map[string]any
		if err := json.Unmarshal([]byte(opts), &v); err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, u := range m.Unfit(v) {
			out = append(out, u.Name)
		}
		return strings.Join(m.Missing(v), " ") + "|" + strings.Join(out, " ")
	}
	for opts, want := range map[string]string{
		`null`:                        "release mode|",
		`{"release":null,"mode":""}`:  "release mode|",
		`{"release":"1.2.3"}`:         "mode|",
		`{"release":"x","mode":"a"}`:  "|release mode",
		`{"release":10,"mode":["a"]}`: "|release mode",
		`{"release":"1.2.3","mode":"fast","count":1.5,"rate":"1","deep":"true","servers":{},"names":[]}`:                 "|count rate deep servers names",
		`{"release":"1.2.3","mode":"fast","count":1e3,"rate":1.5,"deep":true,"servers":[],"names":{},"other":[1],"a":1}`: "|",
	} {
		if got := check(opts); got != want {
			t.Errorf("%s: %q, want %q", opts, got, want)
		}
	}
	var none *Manifest
	if none.Missing(nil) != nil || none.Unfit(nil) != nil {
		t.Error("a plugin without the file misses nothing")
	}
}

func TestValueOfAText(t *testing.T) {
	m := mustParse(t, webservers)
	for _, c := range [][3]string{
		{"release", "1.2.3", `"1.2.3"`}, {"release", "1.2", ""}, {"folder", `a"<b`, `"a\"<b"`},
		{"mode", "fast", `"fast"`}, {"mode", "other", ""},
		{"count", "12345678901234567890", "12345678901234567890"}, {"count", "1.5", ""}, {"count", "01", ""}, {"count", "x", ""},
		{"rate", "-1.5e3", "-1.5e3"}, {"rate", "1,5", ""}, {"rate", "true", ""}, {"rate", "1e999", ""}, {"rate", `"1"`, ""},
		{"deep", "true", "true"}, {"deep", "yes", ""},
		{"servers", "[ {\"n\": 12345678901234567890} ]", `[{"n":12345678901234567890}]`}, {"servers", "{}", ""}, {"servers", "[1", ""}, {"servers", `[{"a":1,"a":2}]`, ""},
		{"names", `{"b":1,"a":2}`, `{"b":1,"a":2}`}, {"names", "5", ""},
	} {
		for _, o := range m.Options {
			if o.Name != c[0] {
				continue
			}
			raw, err := o.Value(c[1])
			if string(raw) != c[2] || (err == nil) == (c[2] == "") {
				t.Errorf("%v: %s %v", c, raw, err)
			}
		}
	}
}

func manyPatterns(n int) string {
	var b strings.Builder
	for i := range n {
		fmt.Fprintf(&b, `,"o%d":{"type":"string","pattern":"a{400}"}`, i)
	}
	return b.String()
}

// A pattern costs little, whoever wrote it.
func TestPatternsCostLittle(t *testing.T) {
	start := time.Now()
	var b strings.Builder
	for i := range 15 {
		fmt.Fprintf(&b, `,"o%d":{"type":"string","pattern":"(a*a*a*a*b?){20}$"}`, i)
	}
	m := mustParse(t, `{"options":{`+b.String()[1:]+`}}`)
	opts := map[string]any{}
	for _, o := range m.Options {
		opts[o.Name] = strings.Repeat("a", 1<<20)
	}
	m.Unfit(opts)
	if d := time.Since(start); d > 2*time.Second {
		t.Error(d)
	}
}

func TestFind(t *testing.T) {
	first, second := t.TempDir(), t.TempDir()
	write := func(path, text string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	dirs := []string{filepath.Join(first, "none"), first, second}
	write(filepath.Join(second, "a", "init.lua"), "")
	write(filepath.Join(second, "a", File), `{"description":"second"}`)
	if m, err := Find(dirs, "a"); err != nil || m == nil || m.Description.English != "second" {
		t.Errorf("%+v %v", m, err)
	}
	write(filepath.Join(first, "a", File), `{"description":"no plugin"}`) // without init.lua
	if m, _ := Find(dirs, "a"); m == nil || m.Description.English != "second" {
		t.Errorf("%+v", m)
	}
	write(filepath.Join(first, "a.lua"), "") // comes first and has no such file
	if m, err := Find(dirs, "a"); m != nil || err != nil {
		t.Errorf("%+v %v", m, err)
	}
	write(filepath.Join(second, "bare", "init.lua"), "")
	for _, name := range []string{"bare", "missing"} {
		if m, err := Find(dirs, name); m != nil || err != nil {
			t.Errorf("%s: %+v %v", name, m, err)
		}
	}
	if runtime.GOOS == "windows" {
		return
	}
	write(filepath.Join(second, "link", "init.lua"), "")
	write(filepath.Join(second, "link", "other.json"), `{"description":"MARK"}`)
	if err := os.Symlink("other.json", filepath.Join(second, "link", File)); err != nil {
		t.Fatal(err)
	}
	if m, err := Find(dirs, "link"); m != nil || err == nil || strings.Contains(err.Error(), second) {
		t.Errorf("%+v %v", m, err)
	}
	// Developers link the folder of a plugin; init.lua is found there as well.
	if err := os.Symlink(filepath.Join(second, "a"), filepath.Join(second, "dev")); err != nil {
		t.Fatal(err)
	}
	if m, err := Find(dirs, "dev"); err != nil || m == nil {
		t.Errorf("%+v %v", m, err)
	}
}

func TestExamplePlugins(t *testing.T) {
	folders, err := filepath.Glob("../../examples/plugins/*")
	if err != nil || len(folders) == 0 {
		t.Fatal(folders, err)
	}
	for _, dir := range folders {
		if m, err := ReadDir(dir); err != nil || m == nil || m.Description.English == "" {
			t.Errorf("%s: %+v %v", dir, m, err)
		}
	}
}

// A page reads the file at each view, so the same one is read only once.
func TestParseRemembers(t *testing.T) {
	const text = `{"options":{"a":{"type":"string","pattern":"^a$"}}}`
	first, err := Parse([]byte(text))
	if err != nil {
		t.Fatal(err)
	}
	if again, _ := Parse([]byte(text)); again != first {
		t.Error("read again")
	}
	if other, _ := Parse([]byte(text + " ")); other == first || other.Digest == first.Digest {
		t.Error("another file is the same")
	}
	_, err = Parse([]byte("{"))
	if _, again := Parse([]byte("{")); err == nil || again == nil || again.Error() != err.Error() {
		t.Error(err, again)
	}
	for i := range 3 * maxParsed {
		_, _ = Parse(fmt.Appendf(nil, `{"n":%d}`, i))
	}
	if n := len(parsed.files); n > maxParsed {
		t.Errorf("%d are remembered", n)
	}
}

// Usual patterns with a length are not taken for expensive ones.
func TestUsualPatterns(t *testing.T) {
	mustParse(t, `{"options":{"a":{"type":"string","pattern":"^.{1,255}$"},"b":{"type":"string","pattern":"^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$"},"c":{"type":"string","pattern":"^((25[0-5]|2[0-4]\\d|1?\\d?\\d)(\\.|$)){4}$"}}}`)
}

func TestErrorsQuoteLittle(t *testing.T) {
	m := mustParse(t, `{"options":{"a":{"type":"string","pattern":"^x","example":"`+strings.Repeat("x", 1500)+`"}}}`)
	if _, err := m.Options[0].Value("b"); err == nil || len(err.Error()) > 200 {
		t.Error(err)
	}
}
