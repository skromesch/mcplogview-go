package mcpapi

import (
	"bytes"
	"encoding/json"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/skromesch/mcplogview-go/internal/hub/store"
)

// minValue is how many bytes of a string value are always kept: whoever reads
// the log must be able to tell what somebody searched for.
const minValue = 96

// auditArgs returns the arguments of a plugin tool as the audit log keeps
// them. If they are too long, the longest string values are shortened, each
// with a mark, and the rest stays as it is. fits is false when that is not
// enough; such a call must not run, or it could hide its real arguments.
func auditArgs(args json.RawMessage) (text string, fits bool) {
	var b bytes.Buffer
	if json.Compact(&b, args) != nil { // without blanks, which could be many
		return "", true // no arguments; the SDK has parsed the others
	}
	// The store does this too, but it can make the text longer.
	s := strings.ToValidUTF8(b.String(), "\uFFFD")
	if len(s) <= store.AuditArgsMax {
		return s, true
	}
	values := stringValues(s)
	size := func(limit int) int {
		n := len(s)
		for _, v := range values {
			n -= max(0, v.end-v.start-limit)
		}
		return n
	}
	// The highest limit that is low enough.
	limit := minValue + sort.Search(store.AuditArgsMax-minValue, func(i int) bool { return size(minValue+i+1) > store.AuditArgsMax })
	var out strings.Builder
	at := 0
	for _, v := range values {
		if v.end-v.start > limit {
			out.WriteString(s[at:v.start])
			out.WriteString(cutString(s[v.start:v.end], limit-len(store.AuditCut)))
			out.WriteString(store.AuditCut)
			at = v.end
		}
	}
	out.WriteString(s[at:])
	return out.String(), size(limit) <= store.AuditArgsMax
}

type span struct{ start, end int }

// stringValues finds the strings in compact JSON that are not keys, without
// their quotes.
func stringValues(s string) []span {
	var out []span
	for i := 0; i < len(s); i++ {
		if s[i] != '"' {
			continue
		}
		start := i + 1
		for i++; i < len(s) && s[i] != '"'; i++ {
			if s[i] == '\\' {
				i++
			}
		}
		if i+1 >= len(s) || s[i+1] != ':' {
			out = append(out, span{start, min(i, len(s))})
		}
	}
	return out
}

// cutString returns at most n bytes of the inside of a JSON string, without
// splitting a character or an escape sequence.
func cutString(s string, n int) string {
	i := 0
	for i < len(s) {
		_, size := utf8.DecodeRuneInString(s[i:])
		if s[i] == '\\' {
			size = 2
			if strings.HasPrefix(s[i:], `\u`) {
				size = 6
			}
		}
		if i+size > n {
			break
		}
		i += size
	}
	return s[:i]
}
