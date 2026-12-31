package project

import (
	"crypto/sha256"
	"encoding/hex"
	"path/filepath"
	"testing"
)

func sha12(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])[:12]
}

func TestPaths(t *testing.T) {
	root := filepath.Join("data", "projects", "acme")
	p := Paths{Root: root}
	for got, want := range map[string]string{
		p.Config():     "mcplogview.json",
		p.Keys():       "ssh/keys",
		p.KnownHosts(): "ssh/known_hosts",
		p.Plugins():    "plugins",
		p.Skills():     "log-skills",
	} {
		eq(t, got, filepath.Join(root, filepath.FromSlash(want)))
	}
}
