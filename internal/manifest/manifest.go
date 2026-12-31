// Package manifest reads plugin.json, the file beside a plugin's init.lua that
// says which options it takes and what it wants to reach. It is for people and
// forms only: it grants nothing, and the plugin's setup decides what it accepts.
//
// Whoever wrote the plugin wrote the file, so it is not trusted: its size, depth
// and counts are limited, and its texts are plain, short and without characters
// that control the display.
package manifest

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"regexp/syntax"
	"slices"
	"strconv"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"github.com/skromesch/mcplogview-go/internal/config"
	"github.com/skromesch/mcplogview-go/internal/pluginmgr"
)

const (
	// File is the name of the file.
	File = "plugin.json"
	// MaxSize is how large it may be.
	MaxSize = 64 << 10

	maxDepth       = 16
	maxOptions     = 100
	maxEnum        = 100
	maxName        = 64 // characters of the name of an option
	maxTitle       = 100
	maxDescription = 500
	maxChoice      = 200  // characters of a value of an enum
	maxShown       = 2000 // characters of a default or example
	maxPattern     = 200  // characters
	maxPatternSize = 1000 // characters and operators, with the repeated ones counted
	maxPatterns    = 5000 // the same of all patterns of a file
	maxQuoted      = 100  // characters of an example in an error
	maxParsed      = 128  // files that are remembered
	maxMatched     = 1024 // bytes of a value that a pattern is held against
)

// The types of options.
const (
	String  = "string"
	Integer = "integer"
	Number  = "number"
	Boolean = "boolean"
	Array   = "array"
	Object  = "object"
)

// Text is a text in the languages of the hub. Both are set, or neither.
type Text struct{ English, Hungarian string }

// Problem is an error that is told in both languages. It is safe to show.
type Problem Text

func (p *Problem) Error() string { return p.English }

// problem formats both languages with the same arguments.
func problem(english, hungarian string, args ...any) *Problem {
	return &Problem{fmt.Sprintf(english, args...), fmt.Sprintf(hungarian, args...)}
}

// Manifest is what the file says.
type Manifest struct {
	Description Text
	Options     []Option // in the order of the file
	Needs       []Need   // the same
	Digest      string   // of the file
}

// Option is one key of "opts".
type Option struct {
	Name     string
	Type     string
	Required bool // never with a Default, which then stands in for it
	// Default and Example are nil without one. For people: Show them.
	Default, Example   json.RawMessage
	Enum               []json.RawMessage
	Title, Description Text

	enum    []any
	pattern *regexp.Regexp

	patternSize int
}

// Need is a capability that the plugin wants, with values that it suggests.
type Need struct {
	Capability string // as in config.CapSSH
	Optional   bool
	User       string // for ssh, as is Port; "" and 0 without a suggestion
	Port       int
	Token      bool // for http: the API needs one
}

type member struct {
	key string
	val json.RawMessage
}

// members returns the keys of a JSON object in their order.
func members(raw json.RawMessage) (out []member, ok bool) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return nil, false
	}
	for dec.More() {
		t, err := dec.Token()
		if err != nil {
			return nil, false
		}
		var v json.RawMessage
		if err := dec.Decode(&v); err != nil {
			return nil, false
		}
		out = append(out, member{t.(string), v})
	}
	return out, true
}

func value(all []member, key string) json.RawMessage {
	for _, m := range all {
		if m.key == key {
			return m.val
		}
	}
	return nil
}

var tooDeep = problem("its values are nested too deeply", "túl mélyen egymásba ágyazott értékek vannak benne")

// checkJSON makes sure that text is one JSON value that everybody reads in the
// same way, no deeper than depth.
func checkJSON(text []byte, depth int) *Problem {
	if !utf8.Valid(text) {
		return problem("it is not a text in UTF-8", "nem UTF-8 kódolású szöveg")
	}
	var v json.RawMessage
	if err := json.Unmarshal(text, &v); err != nil {
		at := len(text)
		if syn := (*json.SyntaxError)(nil); errors.As(err, &syn) {
			at = max(0, min(int(syn.Offset), at))
		}
		if strings.Contains(err.Error(), "max depth") {
			return tooDeep
		}
		return problem("it is not valid JSON (line %[1]d)", "nem érvényes JSON (%[1]d. sor)", 1+bytes.Count(text[:at], []byte{'\n'}))
	}
	type level struct {
		seen  map[string]bool // nil for a list
		value bool            // comes next, not a key
	}
	var open []*level
	dec := json.NewDecoder(bytes.NewReader(text))
	dec.UseNumber()
	for {
		t, err := dec.Token()
		if err != nil {
			return nil // the end
		}
		d, isDelim := t.(json.Delim)
		if isDelim && (d == '}' || d == ']') {
			open = open[:len(open)-1]
			continue
		}
		if len(open) > 0 {
			in := open[len(open)-1]
			if in.seen != nil && !in.value {
				key := t.(string)
				if in.seen[key] {
					return problem("a key is in the same object more than once: %[1]s", "egy kulcs többször szerepel ugyanabban az objektumban: %[1]s", showName(key))
				}
				in.seen[key], in.value = true, true
				continue
			}
			in.value = false
		}
		if isDelim {
			if len(open) == depth {
				return tooDeep
			}
			l := &level{}
			if d == '{' {
				l.seen = map[string]bool{}
			}
			open = append(open, l)
		}
	}
}

// parsed remembers what files say by their digest: the hub reads them at each view
// of a page, and one can be made to take long.
var parsed = struct {
	sync.Mutex
	files map[[sha256.Size]byte]parsedFile
}{files: map[[sha256.Size]byte]parsedFile{}}

type parsedFile struct {
	m *Manifest
	p *Problem
}

// Parse reads the text of the file. The Manifest is shared, so it must not be
// changed. The error is a *Problem.
func Parse(text []byte) (*Manifest, error) {
	sum := sha256.Sum256(text)
	parsed.Lock()
	f, known := parsed.files[sum]
	parsed.Unlock()
	if !known {
		f.m, f.p = parse(text)
		parsed.Lock()
		for old := range parsed.files {
			if len(parsed.files) < maxParsed {
				break
			}
			delete(parsed.files, old)
		}
		parsed.files[sum] = f
		parsed.Unlock()
	}
	if f.p != nil {
		return nil, f.p
	}
	return f.m, nil
}

func parse(text []byte) (*Manifest, *Problem) {
	if len(text) > MaxSize {
		return nil, problem("it is larger than 64 KB", "nagyobb 64 KB-nál")
	}
	sum := sha256.Sum256(text)
	text = bytes.TrimPrefix(text, []byte("\ufeff"))
	if p := checkJSON(text, maxDepth); p != nil {
		return nil, p
	}
	file, ok := members(text)
	if !ok {
		return nil, problem("it must be a JSON object", "JSON objektum kell legyen")
	}
	m := &Manifest{Digest: hex.EncodeToString(sum[:])}
	if m.Description, ok = textOf(value(file, "description"), maxDescription); !ok {
		return nil, badField("description")
	}
	if raw := value(file, "options"); raw != nil {
		options, ok := members(raw)
		if !ok {
			return nil, problem("“options” must be an object", "az „options” objektum kell legyen")
		}
		if len(options) > maxOptions {
			return nil, problem("it has more than %[1]d options", "%[1]d-nál több beállítás van benne", maxOptions)
		}
		patterns := 0
		for _, o := range options {
			option, p := parseOption(o.key, o.val)
			if p != nil {
				return nil, p
			}
			if patterns += option.patternSize; patterns > maxPatterns {
				return nil, problem("its patterns are too large together", "a „pattern” mezői együtt túl nagyok")
			}
			m.Options = append(m.Options, option)
		}
	}
	if raw := value(file, "needs"); raw != nil {
		needs, ok := members(raw)
		if !ok {
			return nil, problem("“needs” must be an object", "a „needs” objektum kell legyen")
		}
		for _, n := range needs {
			if n.key != config.CapSSH && n.key != config.CapFS && n.key != config.CapHTTP {
				continue // of a later version
			}
			need, ok := parseNeed(n.key, n.val)
			if !ok {
				return nil, problem("“needs” has an unusable value for %[1]s", "a „needs” használhatatlan értéket ad meg ehhez: %[1]s", n.key)
			}
			m.Needs = append(m.Needs, need)
		}
	}
	return m, nil
}

func badField(name string) *Problem {
	return problem("“%[1]s” has an unusable value", "a(z) „%[1]s” értéke használhatatlan", name)
}

// read decodes raw, when it is there, into a value of its type; null is none.
func read(raw json.RawMessage, to any) bool {
	return raw == nil || string(raw) != "null" && json.Unmarshal(raw, to) == nil
}

func textOf(raw json.RawMessage, limit int) (t Text, ok bool) {
	if raw == nil {
		return t, true
	}
	clean := func(s string) string { return Clean(strings.Join(strings.Fields(s), " "), limit) }
	var one string
	if read(raw, &one) {
		one = clean(one)
		return Text{one, one}, true
	}
	all, ok := members(raw)
	if !ok || !read(value(all, "en"), &t.English) || !read(value(all, "hu"), &t.Hungarian) {
		return Text{}, false
	}
	t.English, t.Hungarian = clean(t.English), clean(t.Hungarian)
	if t.English == "" {
		t.English = t.Hungarian
	}
	if t.Hungarian == "" {
		t.Hungarian = t.English
	}
	return t, true
}

func parseOption(name string, raw json.RawMessage) (o Option, p *Problem) {
	if !plain(name, maxName) {
		return o, problem("the name of an option is empty, too long or has a character that cannot be shown", "egy beállítás neve üres, túl hosszú, vagy nem megjeleníthető karakter van benne")
	}
	bad := func(field string) (Option, *Problem) {
		return Option{}, problem("the option %[1]s has an unusable “%[2]s”", "a(z) %[1]s beállítás „%[2]s” mezője használhatatlan", name, field)
	}
	all, ok := members(raw)
	if !ok {
		return o, problem("the option %[1]s must be an object", "a(z) %[1]s beállítás leírása objektum kell legyen", name)
	}
	o.Name = name
	if !read(value(all, "type"), &o.Type) || !slices.Contains([]string{String, Integer, Number, Boolean, Array, Object}, o.Type) {
		return bad("type")
	}
	if !read(value(all, "required"), &o.Required) {
		return bad("required")
	}
	if o.Title, ok = textOf(value(all, "title"), maxTitle); !ok {
		return bad("title")
	}
	if o.Description, ok = textOf(value(all, "description"), maxDescription); !ok {
		return bad("description")
	}
	if raw := value(all, "enum"); raw != nil {
		if !read(raw, &o.Enum) || len(o.Enum) == 0 || len(o.Enum) > maxEnum || o.Type == Boolean || o.Type == Array || o.Type == Object {
			return bad("enum")
		}
		for i, raw := range o.Enum {
			var v any
			if !read(raw, &v) || o.ofType(v) != nil {
				return bad("enum")
			}
			if s, isText := v.(string); isText && !plain(s, maxChoice) {
				return bad("enum")
			}
			o.Enum[i], o.enum = compact(raw), append(o.enum, v)
		}
	}
	if raw := value(all, "pattern"); raw != nil {
		var text string
		if o.Type != String || !read(raw, &text) {
			return bad("pattern")
		}
		if o.pattern, o.patternSize, ok = compile(text); !ok {
			return bad("pattern")
		}
	}
	// What people are shown as right has to be.
	for _, f := range []struct {
		key string
		to  *json.RawMessage
	}{{"default", &o.Default}, {"example", &o.Example}} {
		raw := value(all, f.key)
		if raw == nil || string(raw) == "null" {
			continue
		}
		var v any
		if !read(raw, &v) || o.Fits(v) != nil {
			return bad(f.key)
		}
		*f.to = raw
	}
	o.Required = o.Required && o.Default == nil
	return o, nil
}

func parseNeed(name string, raw json.RawMessage) (n Need, ok bool) {
	all, ok := members(raw)
	n.Capability = name
	if !ok || !read(value(all, "optional"), &n.Optional) {
		return n, false
	}
	switch name {
	case config.CapSSH:
		if !read(value(all, "user"), &n.User) || !read(value(all, "port"), &n.Port) || n.Port < 0 || n.Port > 65535 {
			return n, false
		}
		return n, n.User == "" || plain(n.User, maxName) && config.ValidSSHTarget("localhost", n.User) == nil
	case config.CapHTTP:
		return n, read(value(all, "token"), &n.Token)
	}
	return n, true
}

// compile takes only a pattern that costs little to compile and to match.
func compile(text string) (re *regexp.Regexp, size int, ok bool) {
	if utf8.RuneCountInString(text) > maxPattern {
		return nil, 0, false
	}
	tree, err := syntax.Parse(text, syntax.Perl)
	if err != nil {
		return nil, 0, false
	}
	if size = patternSize(tree); size > maxPatternSize {
		return nil, 0, false
	}
	re, err = regexp.Compile(text)
	return re, size, err == nil
}

func patternSize(re *syntax.Regexp) int {
	n := 1 + len(re.Rune)/2
	for _, sub := range re.Sub {
		n = min(n+patternSize(sub), maxPatternSize+1)
	}
	if re.Op == syntax.OpRepeat {
		n *= max(1, re.Min, re.Max)
	}
	return min(n, maxPatternSize+1)
}

// ofType tells what is wrong with the type of a decoded value.
func (o Option) ofType(v any) *Problem {
	ok := false
	switch v := v.(type) {
	case string:
		ok = o.Type == String
	case bool:
		ok = o.Type == Boolean
	case float64:
		ok = o.Type == Number || o.Type == Integer && v == math.Trunc(v)
	case []any:
		ok = o.Type == Array
	case map[string]any:
		ok = o.Type == Object
	}
	if ok {
		return nil
	}
	switch o.Type {
	case Integer:
		return problem("it must be a whole number", "egész szám kell legyen")
	case Number:
		return problem("it must be a number, with a point for decimals", "szám kell legyen, tizedesponttal")
	case Boolean:
		return problem("it must be yes or no (true or false)", "igen vagy nem lehet (true vagy false)")
	case Array:
		return problem("it must be a JSON list: [ … ]", "JSON lista kell legyen: [ … ]")
	case Object:
		return problem("it must be a JSON object: { … }", "JSON objektum kell legyen: { … }")
	}
	return problem("it must be a text", "szöveg kell legyen")
}

// Holds reports whether a form for the option can show the value: one of its type,
// and one of those to choose from.
func (o Option) Holds(v any) bool {
	return o.ofType(v) == nil && (o.enum == nil || slices.Contains(o.enum, v))
}

// Fits tells what the file has against a value of "opts", nil for nothing.
func (o Option) Fits(v any) *Problem {
	if p := o.ofType(v); p != nil {
		return p
	}
	if o.enum != nil && !slices.Contains(o.enum, v) { // these are never lists or objects
		return problem("it is not one of the values to choose from", "nem a választható értékek egyike")
	}
	if s, ok := v.(string); ok && o.pattern != nil && len(s) <= maxMatched && !o.pattern.MatchString(s) {
		if o.Example != nil {
			return problem("it does not have the form that the plugin expects, such as %[1]s", "nem olyan alakú, amilyet a plugin vár, például %[1]s", show(o.Example, maxQuoted))
		}
		return problem("it does not have the form that the plugin expects", "nem olyan alakú, amilyet a plugin vár")
	}
	return nil
}

var (
	integer = regexp.MustCompile(`^-?(0|[1-9][0-9]*)$`)
	number  = regexp.MustCompile(`^-?(0|[1-9][0-9]*)(\.[0-9]+)?([eE][+-]?[0-9]+)?$`)
)

// Value turns what somebody typed into the JSON value of the option. Numbers stay
// as they were typed. The error is a *Problem.
func (o Option) Value(text string) (json.RawMessage, error) {
	raw := json.RawMessage(strings.TrimSpace(text))
	switch o.Type {
	case String:
		var b bytes.Buffer
		enc := json.NewEncoder(&b)
		enc.SetEscapeHTML(false)
		if err := enc.Encode(text); err != nil {
			return nil, badField(o.Name)
		}
		raw = bytes.TrimSpace(b.Bytes())
	case Integer, Number:
		form := number
		if o.Type == Integer {
			form = integer
		}
		if _, err := strconv.ParseFloat(string(raw), 64); err != nil || !form.Match(raw) {
			return nil, o.ofType(nil)
		}
	case Boolean:
		if s := string(raw); s != "true" && s != "false" {
			return nil, o.ofType(nil)
		}
	default:
		if p := checkJSON(raw, 100); p != nil {
			return nil, p
		}
		raw = compact(raw)
	}
	var v any
	if json.Unmarshal(raw, &v) != nil { // such as a number that is too large
		return nil, o.ofType(nil)
	}
	if p := o.Fits(v); p != nil {
		return nil, p
	}
	return raw, nil
}

// Missing names the required options that opts does not have. An empty text
// counts as none.
func (m *Manifest) Missing(opts map[string]any) (out []string) {
	if m == nil {
		return nil
	}
	for _, o := range m.Options {
		if v := opts[o.Name]; o.Required && (v == nil || v == "") {
			out = append(out, o.Name)
		}
	}
	return out
}

// Unfit is an option whose value is not as the file describes it.
type Unfit struct {
	Name string
	Why  *Problem
}

// Unfit returns the options with such a value.
func (m *Manifest) Unfit(opts map[string]any) (out []Unfit) {
	if m == nil {
		return nil
	}
	for _, o := range m.Options {
		v := opts[o.Name]
		if v == nil || v == "" {
			continue
		}
		if p := o.Fits(v); p != nil {
			out = append(out, Unfit{o.Name, p})
		}
	}
	return out
}

// Show makes a value readable: a text without quotes, the rest as JSON.
func Show(raw json.RawMessage) string { return show(raw, maxShown) }

func show(raw json.RawMessage, limit int) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return Clean(s, limit)
	}
	return Clean(string(compact(raw)), limit)
}

// ShowLong is Show with a list or object on several lines.
func ShowLong(raw json.RawMessage) string {
	var b bytes.Buffer
	if t := bytes.TrimSpace(raw); len(t) == 0 || t[0] != '[' && t[0] != '{' || json.Indent(&b, t, "", "  ") != nil {
		return Show(raw)
	}
	return Clean(b.String(), maxShown)
}

func compact(raw json.RawMessage) json.RawMessage {
	var b bytes.Buffer
	if json.Compact(&b, raw) != nil {
		return raw
	}
	return b.Bytes()
}

// plain reports whether a name can be shown exactly as it is.
func plain(s string, limit int) bool {
	return s != "" && s == Clean(s, limit) && !strings.Contains(s, "\n")
}

func showName(s string) string { return Clean(strings.Join(strings.Fields(s), " "), maxName) }

// hidden is true for what Clean leaves out because it does not show or changes how
// the rest shows, such as direction overrides.
func hidden(r rune) bool {
	return r == utf8.RuneError || !unicode.IsSpace(r) && !unicode.IsPrint(r)
}

// Hides tells whether s has characters that do not show: those that Clean leaves
// out, except white space, and some that it keeps. These are letters and symbols
// that are blank, and variation selectors, which can carry any text unseen. One
// U+FE0F after a character that shows is usual, as in a coloured heart.
func Hides(s string) bool {
	shown := false // the character before r shows
	for _, r := range s {
		selector := r >= 0xFE00 && r <= 0xFE0F || r >= 0xE0100 && r <= 0xE01EF || r >= 0x180B && r <= 0x180F
		switch {
		case r == 0xFE0F && shown:
			shown = false
			continue
		case selector || hidden(r):
			return true
		}
		switch r {
		case 0x3164, 0x115F, 0x1160, 0xFFA0, 0x2800, 0x034F, 0x17B4, 0x17B5:
			return true
		}
		shown = !unicode.IsSpace(r)
	}
	return false
}

// Clean makes a text safe to show that the author of a plugin wrote: without
// characters that control the display, without more than one empty line, and
// with up to limit characters.
func Clean(s string, limit int) string {
	s = strings.Map(func(r rune) rune {
		switch {
		case r == '\n':
			return r
		case r == '\r' || hidden(r):
			return -1
		case unicode.IsSpace(r):
			return ' '
		}
		return r
	}, s)
	for strings.Contains(s, "\n\n\n") {
		s = strings.ReplaceAll(s, "\n\n\n", "\n\n")
	}
	s = strings.TrimSpace(s)
	if utf8.RuneCountInString(s) > limit {
		s = strings.TrimSpace(string([]rune(s)[:limit])) + "…"
	}
	return s
}

// Read reads the file in the folder of a plugin, nil without one. A link is not
// followed. The error is a *Problem.
func Read(folder *os.Root) (*Manifest, error) {
	f, err := pluginmgr.OpenPlain(folder, File)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	var text []byte
	if err == nil {
		defer f.Close()
		text, err = io.ReadAll(io.LimitReader(f, MaxSize+1))
	}
	if err != nil {
		return nil, problem("it is not a regular file that can be read", "nem olvasható közönséges fájl")
	}
	return Parse(text)
}

// Find reads the file of the plugin name, which is looked for in dirs as the
// plugin host does. A plugin of a single file has none.
func Find(dirs []string, name string) (*Manifest, error) {
	regular := func(path string) bool {
		st, err := os.Stat(path)
		return err == nil && st.Mode().IsRegular()
	}
	for _, dir := range dirs {
		if regular(filepath.Join(dir, name+".lua")) {
			return nil, nil
		}
		if folder := filepath.Join(dir, name); regular(filepath.Join(folder, "init.lua")) {
			return ReadDir(folder)
		}
	}
	return nil, nil
}

// ReadDir is Read for the path of the folder.
func ReadDir(folder string) (*Manifest, error) {
	root, err := os.OpenRoot(folder)
	if err != nil {
		return nil, nil // the plugin does not load either, and that is told elsewhere
	}
	defer root.Close()
	return Read(root)
}
