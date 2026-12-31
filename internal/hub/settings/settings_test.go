package settings

import (
	"fmt"
	"maps"
	"net/netip"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/skromesch/mcplogview-go/internal/hub/store"
)

const (
	testPassword = "correct horse battery"
	testSecret   = "s3cr3t-client-value"
)

func load(env map[string]string) (Settings, error) {
	var environ []string
	for k, v := range env {
		environ = append(environ, k+"="+v)
	}
	return FromEnv(func(k string) string { return env[k] }, environ)
}

func admin() map[string]string {
	return map[string]string{
		"HUB_PUBLIC_URL": "https://logs.example", "HUB_ADMIN_USER": "root", "HUB_ADMIN_PASSWORD": testPassword,
	}
}

func acme() map[string]string {
	return map[string]string{
		"HUB_PUBLIC_URL":              "https://logs.example",
		"HUB_OIDC_ACME_ISSUER":        "https://id.acme.test",
		"HUB_OIDC_ACME_CLIENT_ID":     "hub",
		"HUB_OIDC_ACME_CLIENT_SECRET": testSecret,
	}
}

func with(base map[string]string, kv ...string) map[string]string {
	m := maps.Clone(base)
	for i := 0; i < len(kv); i += 2 {
		m[kv[i]] = kv[i+1]
	}
	return m
}

func TestPluginDir(t *testing.T) {
	if s, err := load(with(admin(), "HUB_PLUGIN_DIR", "/srv/plugins/")); err != nil || s.PluginDir != filepath.FromSlash("/srv/plugins") {
		t.Errorf("%q %v", s.PluginDir, err)
	}
	for _, bad := range []string{"plugins", "./plugins", "/data", "/data/projects", "/"} {
		if _, err := load(with(admin(), "HUB_PLUGIN_DIR", bad)); err == nil || !strings.Contains(err.Error(), "HUB_PLUGIN_DIR") {
			t.Errorf("%s: %v", bad, err)
		}
	}
}

func TestDefaults(t *testing.T) {
	s, err := load(admin())
	if err != nil {
		t.Fatal(err)
	}
	want := Settings{DataDir: "/data", Listen: "0.0.0.0:8080", PublicURL: "https://logs.example",
		AdminUser: "root", AdminPassword: testPassword, AuditDays: 365}
	if !reflect.DeepEqual(s, want) {
		t.Fatalf("got %#v", s)
	}
}

func TestValues(t *testing.T) {
	s, err := load(with(acme(),
		"HUB_DATA", "/srv/hub", "HUB_LISTEN", "127.0.0.1:9000", "HUB_AUDIT_DAYS", "30",
		"HUB_PLUGIN_GIT_HOSTS", "Git.Acme.test, git.globex.test",
		"HUB_TRUSTED_PROXIES", "10.0.0.0/8, fd00::/8",
		"HUB_OIDC_ACME_LABEL", "Acme", "HUB_OIDC_ACME_TRUST_EMAIL", "true",
		"HUB_OIDC_GLOBEX_EU_ISSUER", "https://git.globex.test", "HUB_OIDC_GLOBEX_EU_CLIENT_ID", "x",
		"HUB_OIDC_GLOBEX_EU_CLIENT_SECRET", "y", "HUB_OIDC_GLOBEX_EU_KIND", "gitlab",
		"HUB_OIDC_EMPTY_ISSUER", ""))
	if err != nil {
		t.Fatal(err)
	}
	want := Settings{DataDir: "/srv/hub", Listen: "127.0.0.1:9000", PublicURL: "https://logs.example", AuditDays: 30,
		PluginGitHosts: []string{"git.acme.test", "git.globex.test"},
		TrustedProxies: []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8"), netip.MustParsePrefix("fd00::/8")},
		Providers: []Provider{
			{ID: "acme", Label: "Acme", Kind: "generic", Issuer: "https://id.acme.test", ClientID: "hub", ClientSecret: testSecret, TrustEmail: true},
			{ID: "globex-eu", Label: "globex-eu", Kind: "gitlab", Issuer: "https://git.globex.test", ClientID: "x", ClientSecret: "y"},
		}}
	if !reflect.DeepEqual(s, want) {
		t.Fatalf("got %#v", s)
	}
}

func TestPublicURL(t *testing.T) {
	for in, want := range map[string]string{
		"https://logs.example/":      "https://logs.example",
		"https://logs.example:443":   "https://logs.example",
		"http://localhost:80":        "http://localhost",
		"https://Logs.example:8443/": "https://logs.example:8443",
		"http://localhost:8080":      "http://localhost:8080",
		"http://127.0.0.1:8080/":     "http://127.0.0.1:8080",
		"http://[::1]:8080":          "http://[::1]:8080",
	} {
		if s, err := load(with(admin(), "HUB_PUBLIC_URL", in)); err != nil || s.PublicURL != want {
			t.Errorf("%s: %q, %v", in, s.PublicURL, err)
		}
	}
	for _, in := range []string{"", "logs.example", "ftp://logs.example", "https://", "https://:8080", "https://logs.example/sub",
		"https://logs.example//", "https://logs.example?x=1", "https://logs.example/#x", "https://u:" + testSecret + "@logs.example",
		"http://logs.example", "http://10.0.0.5", "http://localhost.evil.test", "https://lögs.example", "https://%zz" + testSecret,
		"https://a$(id).test", "https://a;id.test", "https://a&id", "https://a'b", `https://a"b`, "https://a*b", "https://a_b", "https://a<b>", "https://[fe80::1%25en0]"} {
		_, err := load(with(admin(), "HUB_PUBLIC_URL", in))
		refused(t, in, err, "HUB_PUBLIC_URL")
	}
	if s, err := load(with(admin(), "HUB_PUBLIC_URL", "http://10.0.0.5:8080", "HUB_ALLOW_HTTP", "true")); err != nil || s.PublicURL != "http://10.0.0.5:8080" {
		t.Errorf("allowed http: %v", err)
	}
	_, err := load(with(admin(), "HUB_PUBLIC_URL", "http://10.0.0.5:8080", "HUB_ALLOW_HTTP", "false"))
	refused(t, "allow false", err, "HUB_PUBLIC_URL")
}

func refused(t *testing.T, name string, err error, mentions string) {
	t.Helper()
	if err == nil {
		t.Errorf("%s: accepted", name)
		return
	}
	if !strings.Contains(err.Error(), mentions) {
		t.Errorf("%s: error %q does not mention %s", name, err, mentions)
	}
	for _, secret := range []string{testPassword, testSecret, "short-pw"} {
		if strings.Contains(err.Error(), secret) {
			t.Errorf("%s: error has a secret: %v", name, err)
		}
	}
}

func TestRefused(t *testing.T) {
	for _, c := range []struct {
		name, mentions string
		env            map[string]string
	}{
		{"nobody can sign in", "HUB_ADMIN_USER", map[string]string{"HUB_PUBLIC_URL": "https://logs.example"}},
		{"admin user only", "HUB_ADMIN_PASSWORD", with(admin(), "HUB_ADMIN_PASSWORD", "")},
		{"admin password only", "HUB_ADMIN_USER", with(admin(), "HUB_ADMIN_USER", "")},
		{"password only beside a provider", "HUB_ADMIN_USER", with(acme(), "HUB_ADMIN_PASSWORD", testPassword)},
		{"short password", "HUB_ADMIN_PASSWORD", with(admin(), "HUB_ADMIN_PASSWORD", "short-pw")},
		{"no issuer", "HUB_OIDC_ACME_ISSUER", with(acme(), "HUB_OIDC_ACME_ISSUER", "")},
		{"no client id", "HUB_OIDC_ACME_CLIENT_ID", with(acme(), "HUB_OIDC_ACME_CLIENT_ID", "")},
		{"no client secret", "HUB_OIDC_ACME_CLIENT_SECRET", with(acme(), "HUB_OIDC_ACME_CLIENT_SECRET", "")},
		{"unknown kind", "HUB_OIDC_ACME_KIND", with(acme(), "HUB_OIDC_ACME_KIND", "okta")},
		{"unknown variable", "HUB_OIDC_ACME_SECRET", with(acme(), "HUB_OIDC_ACME_SECRET", testSecret)},
		{"no id", "HUB_OIDC_ISSUER", with(acme(), "HUB_OIDC_ISSUER", "https://x.test")},
		{"bad id", "HUB_OIDC_Ö", with(acme(), "HUB_OIDC_Ö_ISSUER", "https://x.test")},
		{"id starts with _", "HUB_OIDC__A", with(acme(), "HUB_OIDC__A_ISSUER", "https://x.test")},
		{"reserved id", "local", with(acme(), "HUB_OIDC_LOCAL_ISSUER", "https://x.test")},
		{"equal ids by case", "acme", with(acme(), "HUB_OIDC_Acme_ISSUER", "https://x.test")},
		{"http issuer", "HUB_OIDC_ACME_ISSUER", with(acme(), "HUB_OIDC_ACME_ISSUER", "http://id.acme.test")},
		{"issuer with credentials", "HUB_OIDC_ACME_ISSUER", with(acme(), "HUB_OIDC_ACME_ISSUER", "https://u:"+testSecret+"@id.acme.test")},
		{"issuer with a query", "HUB_OIDC_ACME_ISSUER", with(acme(), "HUB_OIDC_ACME_ISSUER", "https://id.acme.test?a=b")},
		{"trust with gitlab", "HUB_OIDC_ACME_TRUST_EMAIL", with(acme(), "HUB_OIDC_ACME_KIND", "gitlab", "HUB_OIDC_ACME_TRUST_EMAIL", "true")},
		{"trust not a bool", "HUB_OIDC_ACME_TRUST_EMAIL", with(acme(), "HUB_OIDC_ACME_TRUST_EMAIL", "maybe")},
		{"allow http not a bool", "HUB_ALLOW_HTTP", with(admin(), "HUB_ALLOW_HTTP", "maybe")},
		{"audit days", "HUB_AUDIT_DAYS", with(admin(), "HUB_AUDIT_DAYS", "0")},
		{"audit days text", "HUB_AUDIT_DAYS", with(admin(), "HUB_AUDIT_DAYS", "x")},
		{"proxy", "HUB_TRUSTED_PROXIES", with(admin(), "HUB_TRUSTED_PROXIES", "10.0.0.5")},
		{"git host url", "HUB_PLUGIN_GIT_HOSTS", with(admin(), "HUB_PLUGIN_GIT_HOSTS", "https://git.acme.test")},
		{"listen", "HUB_LISTEN", with(admin(), "HUB_LISTEN", "8080")},
	} {
		_, err := load(c.env)
		refused(t, c.name, err, c.mentions)
	}
}

// A wide network would let clients in it write their own address.
func TestProxyExampleIsNarrow(t *testing.T) {
	_, err := load(with(admin(), "HUB_TRUSTED_PROXIES", "x"))
	if err == nil || !strings.Contains(err.Error(), "10.0.0.5/32") || strings.Contains(err.Error(), "/8") {
		t.Errorf("err = %v", err)
	}
}

func TestEqualIDsBySeparator(t *testing.T) {
	_, err := load(with(acme(), "HUB_OIDC_A_B_ISSUER", "https://a.test", "HUB_OIDC_A-B_ISSUER", "https://b.test"))
	refused(t, "a_b and a-b", err, "a-b")
}

func TestSharedIssuer(t *testing.T) {
	s, err := load(with(acme(), "HUB_OIDC_GLOBEX_ISSUER", "https://id.acme.test",
		"HUB_OIDC_GLOBEX_CLIENT_ID", "x", "HUB_OIDC_GLOBEX_CLIENT_SECRET", "y"))
	if err != nil || len(s.Providers) != 2 {
		t.Fatalf("%v %v", s, err)
	}
}

func TestAccepts(t *testing.T) {
	s, err := load(acme())
	if err != nil {
		t.Fatal(err)
	}
	local := store.User{ID: store.LocalAdminID, Provider: "local"}
	for _, c := range []struct {
		name string
		u    store.User
		want bool
	}{
		{"configured", store.User{ID: "x", Provider: "acme", Issuer: "https://id.acme.test"}, true},
		{"removed provider", store.User{ID: "x", Provider: "globex", Issuer: "https://id.acme.test"}, false},
		{"other issuer", store.User{ID: "x", Provider: "acme", Issuer: "https://id.globex.test"}, false},
		{"nobody", store.User{}, false},
		{"local admin, not configured", local, false},
	} {
		if s.Accepts(c.u) != c.want {
			t.Errorf("%s: %v", c.name, !c.want)
		}
	}
	if s, _ = load(admin()); !s.Accepts(local) || s.Accepts(store.User{ID: "x", Provider: "local"}) {
		t.Error("only the local admin's own row is the local admin")
	}
}

func TestTrustEmailNeedsOneTenant(t *testing.T) {
	const ms = "https://login.microsoftonline.com/"
	for _, kind := range []string{"entra", "generic"} {
		for _, tenant := range []string{"common", "Organizations", "consumers", "9188040d-6c67-4c5b-b112-36a304b66dad"} {
			_, err := load(with(acme(), "HUB_OIDC_ACME_KIND", kind, "HUB_OIDC_ACME_TRUST_EMAIL", "true", "HUB_OIDC_ACME_ISSUER", ms+tenant+"/v2.0"))
			refused(t, kind+" "+tenant, err, "HUB_OIDC_ACME_TRUST_EMAIL")
		}
	}
	s, err := load(with(acme(), "HUB_OIDC_ACME_KIND", "entra", "HUB_OIDC_ACME_TRUST_EMAIL", "true",
		"HUB_OIDC_ACME_ISSUER", ms+"11111111-2222-3333-4444-555555555555/v2.0"))
	if err != nil || !s.Providers[0].TrustEmail {
		t.Fatalf("one tenant: %v", err)
	}
}

func TestPrintingHidesSecrets(t *testing.T) {
	s, err := load(with(acme(), "HUB_ADMIN_USER", "root", "HUB_ADMIN_PASSWORD", testPassword))
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"%v", "%+v", "%s", "%#v"} {
		for _, v := range []any{s, &s, s.Providers, s.Providers[0]} {
			if out := fmt.Sprintf(f, v); strings.Contains(out, testPassword) || strings.Contains(out, testSecret) {
				t.Errorf("%s of %T shows a secret", f, v)
			}
		}
	}
}
