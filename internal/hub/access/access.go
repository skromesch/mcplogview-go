// Package access decides which role a signed-in user has in a project.
// It holds pure functions only; storage and HTTP live elsewhere.
package access

import (
	"errors"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Role is a user's level of access to a project.
type Role int

const (
	None Role = iota
	Reader
	Admin
)

func (r Role) String() string {
	switch r {
	case Reader:
		return "reader"
	case Admin:
		return "admin"
	}
	return ""
}

// ParseRole parses "reader" and "admin"; "" is None without an error.
func ParseRole(s string) (Role, error) {
	switch s {
	case "":
		return None, nil
	case "reader":
		return Reader, nil
	case "admin":
		return Admin, nil
	}
	return None, fmt.Errorf("unknown role %q", s)
}

func (r Role) grants() bool { return r == Reader || r == Admin }

// RuleKind says what a rule's Value is matched against.
type RuleKind string

const (
	KindEmail    RuleKind = "email"
	KindIDPGroup RuleKind = "idpgroup"
)

// Rule grants Role to users of Provider whose email or identity-provider
// group equals Value.
type Rule struct {
	Kind     RuleKind
	Provider string
	Value    string
	Role     Role
}

// Normalize returns the canonical form of the rule or an error when the rule
// is malformed. Fields are trimmed; provider ids and emails are lower-cased;
// an idpgroup value keeps its spelling.
func (r Rule) Normalize() (Rule, error) {
	r.Kind = RuleKind(strings.TrimSpace(string(r.Kind)))
	r.Provider = strings.ToLower(strings.TrimSpace(r.Provider))
	r.Value = strings.TrimSpace(r.Value)
	if r.Provider == "" {
		return Rule{}, errors.New("empty provider")
	}
	if r.Value == "" {
		return Rule{}, errors.New("empty value")
	}
	if !r.Role.grants() {
		return Rule{}, errors.New("role must be reader or admin")
	}
	switch r.Kind {
	case KindEmail:
		// Check before lower-casing: Unicode lower-casing maps look-alikes
		// such as U+0130 and U+212A to ASCII letters.
		if !validEmail(r.Value) {
			return Rule{}, errors.New("invalid email")
		}
		r.Value = strings.ToLower(r.Value)
	case KindIDPGroup:
	default:
		return Rule{}, fmt.Errorf("unknown rule kind %q", r.Kind)
	}
	return r, nil
}

// validEmail: ASCII only, exactly one "@" with text on both sides, no
// whitespace or control characters. Shared by rules and principals.
func validEmail(s string) bool {
	if strings.Count(s, "@") != 1 || strings.HasPrefix(s, "@") || strings.HasSuffix(s, "@") {
		return false
	}
	for _, c := range s {
		if c > unicode.MaxASCII || unicode.IsSpace(c) || unicode.IsControl(c) {
			return false
		}
	}
	return true
}

// Principal is a signed-in user as seen by the access check.
type Principal struct {
	UserID, Name, Provider, Email string
	// EmailUsable is true only when the provider vouches for Email.
	EmailUsable bool
	Groups      []string
	SysAdmin    bool
}

// Effective returns the highest role p gets from the group's and the
// project's rules. A system administrator is Admin everywhere. Rules that are
// malformed, name another provider, or are not in normalized form never match.
func Effective(p Principal, groupRules, projectRules []Rule) Role {
	if p.SysAdmin {
		return Admin
	}
	best := None
	for _, rules := range [][]Rule{groupRules, projectRules} {
		for _, r := range rules {
			if r.Role > best && r.Role.grants() && matches(p, r) {
				best = r.Role
			}
		}
	}
	return best
}

func matches(p Principal, r Rule) bool {
	if n, err := r.Normalize(); err != nil || n != r || p.Provider != r.Provider {
		return false
	}
	switch r.Kind {
	case KindEmail:
		return p.EmailUsable && validEmail(p.Email) && strings.ToLower(p.Email) == r.Value
	case KindIDPGroup:
		for _, g := range p.Groups {
			if strings.TrimSpace(g) != "" && foldEqual(g, r.Value) {
				return true
			}
		}
	}
	return false
}

// foldEqual compares group names case-insensitively. EqualFold also equates
// U+017F with "s" and U+212A with "k", and invalid UTF-8 strings with each
// other, so names containing those never match.
func foldEqual(a, b string) bool {
	for _, s := range [...]string{a, b} {
		if !utf8.ValidString(s) || strings.ContainsAny(s, "\u017F\u212A") {
			return false
		}
	}
	return strings.EqualFold(a, b)
}
