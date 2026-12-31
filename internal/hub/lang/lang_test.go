package lang

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestPick(t *testing.T) {
	both := T("source", "forrás")
	for _, c := range []struct{ in, en, hu string }{
		{"", "", ""},
		{"plain", "plain", "plain"},
		{both, "source", "forrás"},
		{"a " + both + ", " + T("b", "c") + ".", "a source, b.", "a forrás, c."},
		{T("no "+both, "nincs "+both), "no source", "nincs forrás"},
		{fmt.Sprintf(T("%[1]d of %[2]s", "%[2]s: %[1]d"), 2, both), "2 of source", "forrás: 2"},
		{fmt.Errorf(T("bad: %[1]w", "rossz: %[1]w"), errors.New(both)).Error(), "bad: source", "rossz: forrás"},
		{T("", "x"), "", "x"},
		{T("only English", ""), "only English", "only English"},
		{Count(2, "source", "sources", ""), "2 sources", "2 sources"},
		// Marks of somebody else stay, and do not touch a text beside them.
		{open + "a" + end + both, open + "a" + end + "source", open + "a" + end + "forrás"},
		{both + open + "a", "source" + open + "a", "forrás" + open + "a"},
		{next + end + both, next + end + "source", next + end + "forrás"},
		{open + both, open + "source", open + "forrás"},
	} {
		if got := Pick(English, c.in); got != c.en {
			t.Errorf("English of %q: %q", c.in, got)
		}
		if got := Pick(Hungarian, c.in); got != c.hu {
			t.Errorf("Hungarian of %q: %q", c.in, got)
		}
	}
}

func TestOf(t *testing.T) {
	for code, want := range map[string]Lang{"": English, "en": English, "hu": Hungarian, "HU": English, "de": English, "hu; x": English} {
		if got := Of(code); got != want {
			t.Errorf("%q: %q", code, got)
		}
	}
}

func TestEachAndDrop(t *testing.T) {
	got := Each("x "+T("a", "á"), strings.ToUpper)
	if Pick(English, got) != "X A" || Pick(Hungarian, got) != "X Á" || Each("a", strings.ToUpper) != "A" {
		t.Errorf("%q", got)
	}
	if got := Drop("x" + T("a", "b")); got != "xab" {
		t.Errorf("%q", got)
	}
}

func TestCount(t *testing.T) {
	for n, want := range map[int]string{0: "0 sources", 1: "1 source", 2: "2 sources"} {
		if got := Count(n, "source", "sources", "forrás"); Pick(English, got) != want || Pick(Hungarian, got) != want[:1]+" forrás" {
			t.Errorf("%d: %q", n, got)
		}
	}
}

// Anybody who is signed in can send such texts.
func TestPickIsLinear(t *testing.T) {
	const n = 1 << 20 / len(open)
	deep := strings.Repeat(open, n/3) + strings.Repeat("x", 1<<19) + strings.Repeat(next+end, n/3)
	for name, s := range map[string]string{"open": strings.Repeat(open, n), "next": open + strings.Repeat(next, n), "end": strings.Repeat(open+next, n/2) + strings.Repeat(end, n/2),
		"nested": deep, "pairs": strings.Repeat(T("a", "b"), n/4), "mixed": strings.Repeat(open+open+next+end+next, n/5)} {
		start := time.Now()
		for _, l := range All {
			Pick(l, s)
		}
		if d := time.Since(start); d > 2*time.Second {
			t.Errorf("%s: %s", name, d)
		}
	}
	if got := Pick(English, deep); got != strings.Repeat("x", 1<<19) {
		t.Errorf("%d bytes", len(got))
	}
}
