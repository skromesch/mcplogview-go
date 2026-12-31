package project

import (
	"os"
	"path/filepath"
	"testing"
)

func TestCheckRoot(t *testing.T) {
	base := t.TempDir()
	data := filepath.Join(base, "srv", "data")
	logs := filepath.Join(base, "logs")
	for _, d := range []string{filepath.Join(data, "projects"), logs} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	file := filepath.Join(logs, "app.log")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	link := func(name, to string) string {
		p := filepath.Join(base, name)
		if err := os.Symlink(to, p); err != nil {
			t.Skip(err)
		}
		return p
	}
	for _, c := range []struct {
		root, clean string
		missing     bool
	}{
		{logs, logs, false},
		{logs + "/../logs/", logs, false},
		{link("to-logs", logs), filepath.Join(base, "to-logs"), false},
		{filepath.Join(logs, "later"), filepath.Join(logs, "later"), true},
		{data + "-other", data + "-other", true},
	} {
		if got, missing, err := CheckRoot(data, c.root); err != nil || got != c.clean || missing != c.missing {
			t.Errorf("%s: %q %t %v", c.root, got, missing, err)
		}
	}
	for _, root := range []string{"", "logs", "./logs", "/", "/..", logs + "\n", file, data, filepath.Dir(data), base,
		filepath.Join(data, "projects"), filepath.Join(data, "later"), filepath.Join(logs, "..", "srv", "data"),
		link("to-root", "/"), link("to-data", data), filepath.Join(base, "to-data", "x"), link("to-srv", filepath.Dir(data)), link("dangling", filepath.Join(base, "none"))} {
		if got, _, err := CheckRoot(data, root); err == nil {
			t.Errorf("%q was accepted as %q", root, got)
		}
	}
	// The data folder itself may be configured through a link.
	if _, _, err := CheckRoot(filepath.Join(base, "to-data"), data); err == nil {
		t.Error("the data folder was accepted when configured through a link")
	}
}
