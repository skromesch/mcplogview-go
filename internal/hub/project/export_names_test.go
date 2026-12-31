package project

import (
	"archive/zip"
	"bytes"
	"path/filepath"
	"testing"
	"time"
)

func TestExportNamesForEverySystem(t *testing.T) {
	for _, bad := range []string{"con", "log-skills/CON.md", "plugins/kit/aux.lua", "nul.tar.gz", "com1", "lpt9.txt", "COM\u00b9.x", "aux .lua", "conin$", "prn/x.lua",
		"o\u030b.lua", "\u1112\u1161", "\uf900.lua"} {
		if safeEntry(bad) {
			t.Errorf("%q is accepted", bad)
		}
	}
	for _, good := range []string{"console.lua", "com.lua", "com10.lua", "xaux.lua", "lua.con", "\u0151.lua", "\ud55c.lua"} {
		if !safeEntry(good) {
			t.Errorf("%q is refused", good)
		}
	}
	for _, c := range [][2]string{{"a/lib", "a/LIB/x"}, {"a/LIB/x", "a/lib"}, {"a/lib/x", "a/Lib/y"}, {"\u0150.lua", "\u0151.lua"}, {"stra\u00dfe", "STRASSE"}, {"\u017f", "S"}, {"\u212b", "\u00e5"}, {"a/b", "a/b/c"}} {
		var ex Export
		if !ex.add(c[0], nil) || ex.add(c[1], nil) || len(ex.files) != 1 {
			t.Errorf("%q and %q would meet", c[0], c[1])
		}
	}

	e := newEnv(t)
	e.config(obj{"sources": []any{with(sshSrc, "id", "aux"), with(sshSrc, "id", "web", "identityFile", "ssh/keys/nul")}, "plugins": []any{obj{"name": "kit"}, obj{"name": "Kit"}}})
	e.write(filepath.Join(e.p.Skills(), "aux.md"), "x")
	e.write(filepath.Join(e.p.Plugins(), "kit.lua"), "x")
	e.write(filepath.Join(e.p.Plugins(), "kit", "com1.lua"), "x")
	_, files := e.export(true)
	holds(t, files["OLVASSEL.md"], "- log-skills/aux.md: ", "- plugins/kit/com1.lua: ", "~/.ssh/hub-nul")

	ex := Export{ID: "aux"}
	ex.add("a", nil)
	data, err := ex.Zip(time.Now())
	e.must(err)
	z, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	e.must(err)
	eq(t, z.File[0].Name, "hub-aux/a")
}
