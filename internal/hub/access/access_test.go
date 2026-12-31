package access

import "testing"

func TestEffective(t *testing.T) {
	anna := Principal{UserID: "u1", Provider: "corp", Email: "anna@example.com", EmailUsable: true, Groups: []string{"Devs"}}
	email := func(p, v string, r Role) Rule { return Rule{Kind: "email", Provider: p, Value: v, Role: r} }
	grp := func(p, v string, r Role) Rule { return Rule{Kind: "idpgroup", Provider: p, Value: v, Role: r} }

	tests := []struct {
		name    string
		p       Principal
		group   []Rule
		project []Rule
		want    Role
	}{
		{"no rules", anna, nil, nil, None},
		{"group reader, project admin", anna, []Rule{email("corp", "anna@example.com", Reader)}, []Rule{email("corp", "anna@example.com", Admin)}, Admin},
		{"group admin, project reader", anna, []Rule{email("corp", "anna@example.com", Admin)}, []Rule{email("corp", "anna@example.com", Reader)}, Admin},
		{"group rule only", anna, []Rule{email("corp", "anna@example.com", Reader)}, nil, Reader},
		{"sysadmin without rules", Principal{UserID: "u9", SysAdmin: true}, nil, nil, Admin},
		{"same email other provider", anna, []Rule{email("other", "anna@example.com", Admin)}, nil, None},
		{"email unusable", Principal{Provider: "corp", Email: "anna@example.com"}, []Rule{email("corp", "anna@example.com", Admin)}, nil, None},
		{"email unusable, idpgroup matches", Principal{Provider: "corp", Email: "anna@example.com", Groups: []string{"devs"}}, []Rule{grp("corp", "devs", Reader)}, nil, Reader},
		{"idpgroup case-insensitive", anna, []Rule{grp("corp", "dEVS", Reader)}, nil, Reader},
		{"idpgroup other provider", anna, []Rule{grp("other", "devs", Admin)}, nil, None},
		{"unnormalized rule email case", anna, []Rule{email("corp", " Anna@Example.com ", Reader)}, nil, None},
		{"empty provider rule", Principal{Email: "anna@example.com", EmailUsable: true}, []Rule{email("", "anna@example.com", Admin)}, nil, None},
		{"empty value rule", Principal{Provider: "corp", Groups: []string{""}}, []Rule{grp("corp", "", Admin)}, nil, None},
		{"empty email principal", Principal{Provider: "corp", EmailUsable: true}, []Rule{email("corp", "", Admin)}, nil, None},
		{"unknown kind", anna, []Rule{{Kind: "domain", Provider: "corp", Value: "example.com", Role: Admin}}, nil, None},
		{"role none grants nothing", anna, []Rule{email("corp", "anna@example.com", None)}, nil, None},
		{"role out of range grants nothing", anna, []Rule{email("corp", "anna@example.com", Role(7))}, nil, None},
		{"negative role grants nothing", anna, []Rule{email("corp", "anna@example.com", Role(-1))}, nil, None},
		{"mixed-case principal email", Principal{Provider: "corp", Email: "Anna@Example.com", EmailUsable: true}, []Rule{email("corp", "anna@example.com", Reader)}, nil, Reader},
		{"dotted capital I email rule", Principal{Provider: "corp", Email: "adm\u0130n@example.com", EmailUsable: true}, []Rule{email("corp", "admin@example.com", Admin)}, nil, None},
		{"kelvin sign email", Principal{Provider: "corp", Email: "\u212Aim@example.com", EmailUsable: true}, []Rule{email("corp", "kim@example.com", Admin)}, nil, None},
		{"non-ascii email, idpgroup still works", Principal{Provider: "corp", Email: "adm\u0130n@example.com", EmailUsable: true, Groups: []string{"devs"}}, []Rule{grp("corp", "devs", Reader)}, nil, Reader},
		{"blank idpgroup rule and group", Principal{Provider: "corp", Groups: []string{" "}}, []Rule{grp("corp", " ", Admin)}, nil, None},
		{"padded idpgroup rule", Principal{Provider: "corp", Groups: []string{" devs "}}, []Rule{grp("corp", " devs ", Admin)}, nil, None},
		{"blank provider both sides", Principal{Provider: " ", Groups: []string{"devs"}}, []Rule{grp(" ", "devs", Admin)}, nil, None},
		{"uppercase provider both sides", Principal{Provider: "Corp", Groups: []string{"devs"}}, []Rule{grp("Corp", "devs", Admin)}, nil, None},
		{"long s look-alike group", Principal{Provider: "corp", Groups: []string{"\u017Fales"}}, []Rule{grp("corp", "sales", Admin)}, nil, None},
		{"kelvin group", Principal{Provider: "corp", Groups: []string{"\u212Aids"}}, []Rule{grp("corp", "kids", Admin)}, nil, None},
		{"kelvin on both sides", Principal{Provider: "corp", Groups: []string{"\u212Aids"}}, []Rule{grp("corp", "\u212Aids", Admin)}, nil, None},
		{"invalid utf-8 groups", Principal{Provider: "corp", Groups: []string{"a\xff"}}, []Rule{grp("corp", "a\xfe", Admin)}, nil, None},
		{"accented group case-insensitive", Principal{Provider: "corp", Groups: []string{"\u00E1ru"}}, []Rule{grp("corp", "\u00C1ru", Reader)}, nil, Reader},
		{"email rule value equals a group", Principal{Provider: "corp", Email: "x@example.com", EmailUsable: true, Groups: []string{"anna@example.com"}}, []Rule{email("corp", "anna@example.com", Admin)}, nil, None},
		{"idpgroup rule value equals the email", Principal{Provider: "corp", Email: "anna@example.com", EmailUsable: true}, []Rule{grp("corp", "anna@example.com", Admin)}, nil, None},
		{"bad rule does not hide good one", anna, []Rule{email("corp", "anna@example.com", Role(7)), grp("corp", "devs", Reader)}, nil, Reader},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := Effective(tt.p, tt.group, tt.project); got != tt.want {
				t.Fatalf("Effective = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestNormalize(t *testing.T) {
	ok := []struct{ in, want Rule }{
		{Rule{Kind: " email ", Provider: " Corp ", Value: " Anna@Example.COM ", Role: Reader}, Rule{Kind: "email", Provider: "corp", Value: "anna@example.com", Role: Reader}},
		{Rule{Kind: "idpgroup", Provider: "corp", Value: " Dev Team ", Role: Admin}, Rule{Kind: "idpgroup", Provider: "corp", Value: "Dev Team", Role: Admin}},
	}
	for _, c := range ok {
		got, err := c.in.Normalize()
		if err != nil || got.Kind != c.want.Kind || got.Provider != c.want.Provider || got.Value != c.want.Value || got.Role != c.want.Role {
			t.Errorf("Normalize(%+v) = %+v, %v; want %+v", c.in, got, err, c.want)
		}
	}
	bad := map[string]Rule{
		"no at":          {Kind: "email", Provider: "corp", Value: "anna", Role: Reader},
		"two ats":        {Kind: "email", Provider: "corp", Value: "a@b@c", Role: Reader},
		"empty local":    {Kind: "email", Provider: "corp", Value: "@example.com", Role: Reader},
		"empty domain":   {Kind: "email", Provider: "corp", Value: "anna@", Role: Reader},
		"non-ascii":      {Kind: "email", Provider: "corp", Value: "adm\u0130n@example.com", Role: Reader},
		"kelvin sign":    {Kind: "email", Provider: "corp", Value: "\u212Aim@example.com", Role: Reader},
		"inner space":    {Kind: "email", Provider: "corp", Value: "an na@example.com", Role: Reader},
		"control char":   {Kind: "email", Provider: "corp", Value: "anna@exa\x00mple.com", Role: Reader},
		"empty provider": {Kind: "email", Provider: " ", Value: "anna@example.com", Role: Reader},
		"empty value":    {Kind: "idpgroup", Provider: "corp", Value: "  ", Role: Reader},
		"unknown kind":   {Kind: "domain", Provider: "corp", Value: "x", Role: Reader},
		"role none":      {Kind: "idpgroup", Provider: "corp", Value: "devs", Role: None},
		"role invalid":   {Kind: "idpgroup", Provider: "corp", Value: "devs", Role: Role(3)},
	}
	for name, r := range bad {
		if got, err := r.Normalize(); err == nil {
			t.Errorf("%s: Normalize(%+v) = %+v, want error", name, r, got)
		}
	}
}

func TestRole(t *testing.T) {
	for in, want := range map[string]Role{"": None, "reader": Reader, "admin": Admin} {
		got, err := ParseRole(in)
		if err != nil || got != want {
			t.Errorf("ParseRole(%q) = %v, %v", in, got, err)
		}
		if got.String() != in {
			t.Errorf("%v.String() = %q, want %q", got, got.String(), in)
		}
	}
	for _, in := range []string{"Admin", "owner", " reader", "none"} {
		if _, err := ParseRole(in); err == nil {
			t.Errorf("ParseRole(%q) want error", in)
		}
	}
}
