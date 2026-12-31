package project

import (
	"io/fs"
	"regexp"
	"strings"
	"unicode"
)

// reservedNames are the devices of Windows, which no file there can be called,
// with any extension.
var reservedNames = regexp.MustCompile(`^(?i:con|prn|aux|nul|com[0-9¹²³]|lpt[0-9¹²³]|conin\$|conout\$) *(\.|$)`)

// otherSpelling has the characters that can be a second spelling of others. A
// system may take both for the same name, and the standard library cannot
// compare them. Without these, two names that differ stay different: "ő" is
// fine as one character, but not as an o with a mark.
var otherSpelling = &unicode.RangeTable{
	R16: []unicode.Range16{
		{Lo: 0x0374, Hi: 0x0374, Stride: 1}, {Lo: 0x037e, Hi: 0x037e, Stride: 1}, {Lo: 0x0387, Hi: 0x0387, Stride: 1}, // Greek signs
		{Lo: 0x1100, Hi: 0x11ff, Stride: 1},                                      // parts of Korean syllables
		{Lo: 0x1f00, Hi: 0x1fff, Stride: 1},                                      // Greek with accents
		{Lo: 0x2329, Hi: 0x232a, Stride: 1},                                      // brackets
		{Lo: 0xa960, Hi: 0xa97f, Stride: 1}, {Lo: 0xd7b0, Hi: 0xd7ff, Stride: 1}, // Korean again
		{Lo: 0xf900, Hi: 0xfb4f, Stride: 1}, // Chinese for compatibility, ligatures
	},
	R32: []unicode.Range32{{Lo: 0x2f800, Hi: 0x2fa1f, Stride: 1}},
}

// safeEntry reports whether an entry of that name stays in its folder and can
// be made on every system.
func safeEntry(name string) bool {
	if !fs.ValidPath(name) || name == "." || len(name) > maxEntryName || strings.ContainsAny(name, `\:*?"<>|`) ||
		strings.ContainsFunc(name, func(r rune) bool { return !unicode.IsPrint(r) || unicode.In(r, unicode.M, otherSpelling) }) {
		return false
	}
	for part := range strings.SplitSeq(name, "/") {
		if strings.HasSuffix(part, ".") || strings.HasSuffix(part, " ") || reservedNames.MatchString(part) {
			return false
		}
	}
	return true
}

var sharpS = strings.NewReplacer("ß", "ss", "ẞ", "ss")

// foldName is the same for names that a system may take for one, as macOS and
// Windows do not tell upper from lower case.
func foldName(name string) string {
	return strings.Map(func(r rune) rune {
		least := r
		for f := unicode.SimpleFold(r); f != r; f = unicode.SimpleFold(f) {
			least = min(least, f)
		}
		return least
	}, sharpS.Replace(name))
}

// entryNames has the files of an export and their folders, these with a slash
// at the end, by foldName without that slash.
type entryNames map[string]string

// steps returns the folders that lead to a file, and the file.
func steps(name string) (out []string) {
	for i := range len(name) {
		if name[i] == '/' {
			out = append(out, name[:i+1])
		}
	}
	return append(out, name)
}

// free reports whether a file can be made beside the others: its name is not
// taken, and its folders are neither files nor there in another spelling.
func (n entryNames) free(name string) bool {
	for _, s := range steps(name) {
		there, taken := n[foldName(strings.TrimSuffix(s, "/"))]
		if taken && (there != s || s == name) {
			return false
		}
	}
	return true
}

func (n entryNames) add(name string) {
	for _, s := range steps(name) {
		n[foldName(strings.TrimSuffix(s, "/"))] = s
	}
}
