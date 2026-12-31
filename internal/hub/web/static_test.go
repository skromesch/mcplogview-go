package web

import (
	"io/fs"
	"math"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

const siteFonts = "fonts/"

func TestStaticFiles(t *testing.T) {
	s := newSite(t)
	b := s.browser(t)
	seen := 0
	must(t, fs.WalkDir(files, "static", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		seen++
		name := strings.TrimPrefix(path, "static/")
		want := map[string]string{"css": "text/css; charset=utf-8", "js": "text/javascript; charset=utf-8", "svg": "image/svg+xml", "woff2": "font/woff2", "txt": "text/plain; charset=utf-8"}[name[strings.LastIndexByte(name, '.')+1:]]
		w := b.get("/static/" + name)
		code(t, w, 200)
		if got := w.Header().Get("Content-Type"); got != want || want == "" {
			t.Errorf("%s: type %q, want %q", name, got, want)
		}
		// A browser may keep a file only under the address that names its content.
		cache := "no-cache"
		if strings.HasPrefix(name, siteFonts) {
			cache = "public, max-age=604800"
		}
		if got := w.Header().Get("Cache-Control"); got != cache {
			t.Errorf("%s: cache %q", name, got)
		}
		if got := b.get("/static/" + name + "?v=0000").Header().Get("Cache-Control"); got != cache {
			t.Errorf("%s with a foreign version: cache %q", name, got)
		}
		if got := b.get(asset(name)).Header().Get("Cache-Control"); got != "public, max-age=31536000, immutable" {
			t.Errorf("%s: cache %q", asset(name), got)
		}
		tag := w.Header().Get("ETag")
		b.header.Set("If-None-Match", tag)
		if w := b.get("/static/" + name); tag == "" || w.Code != http.StatusNotModified {
			t.Errorf("%s: %d for the tag %q", name, w.Code, tag)
		}
		b.header.Del("If-None-Match")
		return nil
	}))
	if seen != 12 {
		t.Errorf("%d files", seen)
	}
	for _, f := range []string{"instrument-sans", "jetbrains-mono"} {
		has(t, b.get("/static/fonts/"+f+"-LICENSE.txt"), "SIL Open Font License")
	}
	want := b.get("/nothing").Body.String()
	for _, p := range []string{"/static/", "/static/fonts", "/static/fonts/", "/static/x.css", "/static/app.css/", "/static/../templates/layout.html", "/static/..%2ftemplates%2flayout.html"} {
		if w := b.get(p); w.Code != 404 && w.Code != http.StatusTemporaryRedirect && w.Code != http.StatusMovedPermanently || w.Code == 404 && w.Body.String() != want {
			t.Errorf("%s: %d", p, w.Code)
		}
	}
}

// Everything that a style sheet names is a file of the hub.
func TestStyleSheetsLoadNothingFromOutside(t *testing.T) {
	for _, name := range []string{"tokens.css", "components.css", "app.css"} {
		css, err := files.ReadFile("static/" + name)
		must(t, err)
		if strings.Contains(string(css), "@import") {
			t.Errorf("%s imports", name)
		}
		for _, m := range regexp.MustCompile(`url\(([^)]*)\)`).FindAllStringSubmatch(string(css), -1) {
			if _, err := fs.Stat(files, "static/"+m[1]); err != nil {
				t.Errorf("%s: %v", name, err)
			}
		}
	}
}

// tokens reads the colours of tokens.css for the light and the dark scheme.
func tokens(t *testing.T) (light, dark map[string]string) {
	t.Helper()
	css, err := files.ReadFile("static/tokens.css")
	must(t, err)
	before, after, ok := strings.Cut(string(css), "@media (prefers-color-scheme: dark)")
	if !ok {
		t.Fatal("no dark scheme")
	}
	read := func(css string, into map[string]string) map[string]string {
		for _, m := range regexp.MustCompile(`--([a-z-]+):\s*(#[0-9a-f]{6})\b`).FindAllStringSubmatch(css, -1) {
			into[m[1]] = m[2]
		}
		return into
	}
	light = read(before, map[string]string{})
	dark = map[string]string{}
	for k, v := range light {
		dark[k] = v
	}
	return light, read(after, dark)
}

func luminance(t *testing.T, hex string) float64 {
	t.Helper()
	n, err := strconv.ParseUint(strings.TrimPrefix(hex, "#"), 16, 32)
	if err != nil {
		t.Fatalf("the colour %q", hex)
	}
	part := func(v uint64) float64 {
		c := float64(v&255) / 255
		if c <= 0.04045 {
			return c / 12.92
		}
		return math.Pow((c+0.055)/1.055, 2.4)
	}
	return 0.2126*part(n>>16) + 0.7152*part(n>>8) + 0.0722*part(n)
}

func contrast(t *testing.T, a, b string) float64 {
	t.Helper()
	x, y := luminance(t, a), luminance(t, b)
	return (max(x, y) + 0.05) / (min(x, y) + 0.05)
}

// WCAG 2.2 AA: 4.5 for text, 3 for marks and the edges of fields.
func TestContrast(t *testing.T) {
	light, dark := tokens(t)
	if got := contrast(t, "#000000", "#ffffff"); math.Abs(got-21) > 0.01 {
		t.Fatalf("black on white is %f", got)
	}
	grounds := []string{"list", "surface", "field"}
	pairs := []struct {
		front []string
		back  []string
		min   float64
	}{
		{[]string{"ink", "muted", "ok-text", "warn-text", "bad"}, grounds, 4.5},
		{[]string{"on-rail", "rail-ink", "rail-muted"}, []string{"rail"}, 4.5},
		{[]string{"on-rail"}, []string{"rail-on"}, 4.5},
		{[]string{"on-select"}, []string{"select"}, 4.5},
		{[]string{"on-primary"}, []string{"primary"}, 4.5},
		{[]string{"ink"}, []string{"line"}, 4.5}, // an item under the pointer
		{[]string{"ok", "warn", "bad"}, []string{"line"}, 3},
		{[]string{"ok", "warn", "bad", "edge", "ink"}, grounds, 3},
	}
	for scheme, c := range map[string]map[string]string{"light": light, "dark": dark} {
		for _, p := range pairs {
			for _, f := range p.front {
				for _, b := range p.back {
					got := contrast(t, c[f], c[b])
					t.Logf("%s: %s on %s: %.2f", scheme, f, b, got)
					if got < p.min {
						t.Errorf("%s: %s on %s has %.2f, less than %.1f", scheme, f, b, got, p.min)
					}
				}
			}
		}
	}
}

// The other two sheets take every colour from tokens.css.
func TestColoursAreTokens(t *testing.T) {
	names, _ := tokens(t)
	all, err := files.ReadFile("static/tokens.css")
	must(t, err)
	for _, name := range []string{"components.css", "app.css"} {
		css, err := files.ReadFile("static/" + name)
		must(t, err)
		if m := regexp.MustCompile(`#[0-9a-fA-F]{3,8}\b|\brgba?\(|\bhsla?\(`).FindString(strings.ReplaceAll(string(css), "#type", "")); m != "" {
			t.Errorf("%s has the colour %s", name, m)
		}
		for _, m := range regexp.MustCompile(`var\(--([a-z-]+)\)`).FindAllStringSubmatch(string(css), -1) {
			if names[m[1]] == "" && !strings.Contains(string(all), "--"+m[1]+":") {
				t.Errorf("%s: no token --%s", name, m[1])
			}
		}
	}
}
