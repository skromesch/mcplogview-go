// Package lang holds the languages of the hub's web pages.
//
// A text is written once, where it is used, in both languages: T returns one
// string with both, and Pick takes the one that a reader wants. In between it is
// an ordinary string: it can be joined, formatted, put into an error or stored.
// What is not for a page (logs, the command line, MCP clients) is picked in
// English.
package lang

import (
	"slices"
	"strconv"
	"strings"
)

// Lang is a language of the pages.
type Lang string

const (
	English   Lang = "en" // the default
	Hungarian Lang = "hu"
)

// All has the languages in the order in which a page offers them.
var All = []Lang{English, Hungarian}

// Of returns the language with this code, or English.
func Of(code string) Lang {
	if Lang(code) == Hungarian {
		return Hungarian
	}
	return English
}

// Name is what the language is called in itself.
func (l Lang) Name() string {
	if l == Hungarian {
		return "Magyar"
	}
	return "English"
}

// The marks around the languages of a text are noncharacters of Unicode: they
// are valid UTF-8, and no text has a use for them.
const (
	open  = "\ufdd0"
	next  = "\ufdd1"
	end   = "\ufdd2"
	marks = open + next + end
)

// T returns a text in both languages. In a format for fmt both languages get
// the same arguments, so each verb needs its index: %[1]s. Without a Hungarian
// text the English one stands for both.
func T(english, hungarian string) string {
	if hungarian == "" {
		hungarian = english
	}
	return open + english + next + hungarian + end
}

// Pick returns s with every text of T in language l. T may hold the result of
// another T. Marks that do not come from T are left as they are.
//
// It reads s twice, whatever is in it: users can send texts that are full of marks.
func Pick(l Lang, s string) string {
	if !strings.Contains(s, open) {
		return s
	}
	var out strings.Builder
	from := 0
	for _, c := range match(s) {
		if c.at < from { // in a language that was left out
			continue
		}
		out.WriteString(s[from:c.at])
		from = c.to(l)
	}
	out.WriteString(s[from:])
	return out.String()
}

// cut is a mark of a text of T, and where to go on after it.
type cut struct{ at, english, hungarian int }

func (c cut) to(l Lang) int {
	if l == Hungarian {
		return c.hungarian
	}
	return c.english
}

// match finds the marks that belong together, in the order of the text.
func match(s string) []cut {
	const size = len(open)
	type text struct{ open, next int } // places in cuts; next is -1 before it
	var cuts []cut
	var stack []text
	for i := 0; ; i += size {
		j := strings.IndexAny(s[i:], marks)
		if j < 0 {
			break
		}
		i += j
		mark := s[i : i+size]
		if mark == open {
			stack = append(stack, text{len(cuts), -1})
			cuts = append(cuts, cut{at: -1})
			cuts[len(cuts)-1].english = i // its place, until it is complete
			continue
		}
		// What does not fit the innermost text is about one around it.
		for len(stack) > 0 && (stack[len(stack)-1].next < 0) != (mark == next) {
			stack = stack[:len(stack)-1]
		}
		if len(stack) == 0 {
			continue
		}
		top := &stack[len(stack)-1]
		if mark == next {
			top.next = len(cuts)
			cuts = append(cuts, cut{at: -1, english: i})
			continue
		}
		first, middle := cuts[top.open].english, cuts[top.next].english
		cuts[top.open] = cut{first, first + size, middle + size}
		cuts[top.next] = cut{middle, i + size, i + size}
		cuts = append(cuts, cut{i, i + size, i + size})
		stack = stack[:len(stack)-1]
	}
	return slices.DeleteFunc(cuts, func(c cut) bool { return c.at < 0 })
}

// Each returns a text with f applied to it in each language.
func Each(s string, f func(string) string) string {
	if !strings.Contains(s, open) {
		return f(s)
	}
	return T(f(Pick(English, s)), f(Pick(Hungarian, s)))
}

// Drop takes the marks out of a text that somebody else wrote.
func Drop(s string) string {
	if !strings.ContainsAny(s, marks) {
		return s
	}
	return strings.Map(func(r rune) rune {
		if strings.ContainsRune(marks, r) {
			return -1
		}
		return r
	}, s)
}

// Count returns a number with what is counted, such as "1 source" or "2 sources".
func Count(n int, one, many, hungarian string) string {
	if n == 1 {
		many = one
	}
	if hungarian == "" {
		hungarian = many
	}
	return T(strconv.Itoa(n)+" "+many, strconv.Itoa(n)+" "+hungarian)
}
