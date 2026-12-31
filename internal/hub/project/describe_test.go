package project

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/skromesch/mcplogview-go/internal/hub/store"
)

// A description is a text for people. It never decides whether a plugin runs.
func TestPluginDescription(t *testing.T) {
	e := newEnv(t)
	long := strings.Repeat("é", MaxDescription+1)
	e.config(obj{"plugins": []any{
		obj{"name": "a", "description": " Orders\tof the\n shop\u202e\u0007. "}, obj{"name": "b", "description": long},
		obj{"name": "c", "description": 5}, obj{"name": "d", "description": nil}, obj{"name": "e"}, obj{"name": "f", "Description": "other key"},
	}})
	f, err := ReadPlugins(e.p, store.Grants{})
	e.must(err)
	var got []string
	for _, p := range f.Entries {
		if p.Refused != "" {
			t.Errorf("%s is refused: %s", p.Name, p.Refused)
		}
		got = append(got, p.Description)
	}
	eq(t, got, []string{"Orders of the shop.", long[:MaxDescription*len("é")] + "…", "", "", "", ""})

	for raw, want := range map[string]string{
		`{"name":"a"}`: "", `{"description":null}`: "", `{"description":""}`: "",
		`{"description":"` + long[2:] + `"}`: "", `{"description":"` + long + `"}`: "legfeljebb 500 karakter",
		`{"description":5}`: "megfelelő típusú", `{"description":["x"]}`: "megfelelő típusú",
	} {
		err := CheckDescription(json.RawMessage(raw))
		if want == "" && err != nil || want != "" && (err == nil || !strings.Contains(err.Error(), want)) {
			t.Errorf("%.40s: %v", raw, err)
		}
	}
	if _, _, err := ParsePluginBlock(`{"name":"a","Description":"x"}`); err == nil || !strings.Contains(err.Error(), "„description”") {
		t.Errorf("a misspelled key: %v", err)
	}
}

func TestShowText(t *testing.T) {
	for _, c := range [][2]string{
		{"", ""}, {" a \r\n\n\n\n b\u00a0c\x00\u202ed\xff ", "a \n\n b cd"}, {strings.Repeat("ab ", 5), "ab ab ab a…"}, {"1234567890", "1234567890"},
	} {
		eq(t, ShowText(c[0], 10), c[1])
	}
}
