// Package settings reads the hub's settings from the environment. Its errors
// name the variable at fault and never quote a value, which may be a secret.
package settings

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/skromesch/mcplogview-go/internal/hub/store"
)

// Kinds of identity providers. They differ in how groups are reported.
const (
	KindGeneric = "generic"
	KindGitLab  = "gitlab"
	KindEntra   = "entra"
)

const (
	minPassword  = 12
	maxAuditDays = 36500
	oidcPrefix   = "HUB_OIDC_"
	// localID is the provider id of the local admin in the store.
	localID = "local"
	// msConsumers is the tenant of all personal Microsoft accounts.
	msConsumers = "9188040d-6c67-4c5b-b112-36a304b66dad"
)

// Settings are the hub's settings. Printing them shows no secret.
type Settings struct {
	DataDir, Listen string
	// PublicURL is the origin users reach the hub at, without a final slash.
	PublicURL string
	// AdminUser and AdminPassword are both set or both empty.
	AdminUser, AdminPassword string
	Providers                []Provider // sorted by ID
	PluginGitHosts           []string   // lower case
	// PluginDir is a folder of the server that plugins can be installed from; ""
	// for none.
	PluginDir string
	AuditDays int
	// TrustedProxies are the peers whose X-Forwarded-For counts.
	TrustedProxies []netip.Prefix
}

// Provider is an OpenID Connect provider people sign in with.
type Provider struct {
	ID, Label, Kind, Issuer, ClientID, ClientSecret string
	// TrustEmail accepts emails the provider makes no statement about.
	TrustEmail bool
}

func (s Settings) String() string {
	return fmt.Sprintf("settings for %s, %d providers, local admin %t", s.PublicURL, len(s.Providers), s.LocalAdmin())
}

func (p Provider) String() string { return fmt.Sprintf("provider %s (%s)", p.ID, p.Kind) }

// GoString is for %#v, which would print the fields.
func (s Settings) GoString() string { return s.String() }
func (p Provider) GoString() string { return p.String() }

// LocalAdmin reports whether the local admin is configured.
func (s Settings) LocalAdmin() bool { return s.AdminUser != "" && s.AdminPassword != "" }

// Accepts reports whether u can sign in with these settings: the local admin
// while it is configured, anybody else while a provider has both the id and
// the issuer the user came from. A session or token of any other user must not
// be honoured: rules name the provider id only, so they would match people of
// an earlier issuer.
func (s Settings) Accepts(u store.User) bool {
	if u.ID == store.LocalAdminID {
		return s.LocalAdmin()
	}
	return slices.ContainsFunc(s.Providers, func(p Provider) bool { return p.ID == u.Provider && p.Issuer == u.Issuer })
}

// The commands beside the server need one or two settings, and the environment
// they run in may lack the others.

// DataDir reads HUB_DATA.
func DataDir(getenv func(string) string) string {
	if v := strings.TrimSpace(getenv("HUB_DATA")); v != "" {
		return v
	}
	return "/data"
}

// Listen reads HUB_LISTEN.
func Listen(getenv func(string) string) (string, error) {
	v := strings.TrimSpace(getenv("HUB_LISTEN"))
	if v == "" {
		return "0.0.0.0:8080", nil
	}
	if _, port, err := net.SplitHostPort(v); err != nil || !validPort(port) {
		return "", errors.New("HUB_LISTEN must be host:port")
	}
	return v, nil
}

// PluginGitHosts reads HUB_PLUGIN_GIT_HOSTS.
func PluginGitHosts(getenv func(string) string) (hosts []string, err error) {
	for _, v := range list(getenv("HUB_PLUGIN_GIT_HOSTS")) {
		if !gitHost.MatchString(v) {
			return nil, errors.New("HUB_PLUGIN_GIT_HOSTS must be a list of host names")
		}
		hosts = append(hosts, strings.ToLower(v))
	}
	return hosts, nil
}

// pluginDir refuses what has to do with the data folder: the files of the
// projects are there, and nobody would expect them to be installed elsewhere.
func pluginDir(v, data string) (string, error) {
	if v == "" {
		return "", nil
	}
	if !filepath.IsAbs(v) {
		return "", errors.New("HUB_PLUGIN_DIR must be an absolute path")
	}
	v = filepath.Clean(v)
	if data, err := filepath.Abs(data); err == nil {
		for _, pair := range [][2]string{{v, data}, {data, v}} {
			if rel, err := filepath.Rel(pair[0], pair[1]); err == nil && filepath.IsLocal(rel) {
				return "", errors.New("HUB_PLUGIN_DIR must be neither in the folder HUB_DATA nor above it")
			}
		}
	}
	return v, nil
}

// FromEnv reads the settings. getenv gives the values and environ, in the form
// of os.Environ, the names of the provider variables. An empty variable counts
// as not set.
func FromEnv(getenv func(string) string, environ []string) (Settings, error) {
	get := func(name, def string) string {
		if v := strings.TrimSpace(getenv(name)); v != "" {
			return v
		}
		return def
	}
	s := Settings{
		DataDir:   DataDir(getenv),
		AdminUser: get("HUB_ADMIN_USER", ""), AdminPassword: getenv("HUB_ADMIN_PASSWORD"), AuditDays: 365,
	}
	var err error
	if s.Listen, err = Listen(getenv); err != nil {
		return Settings{}, err
	}
	allowHTTP, err := boolean("HUB_ALLOW_HTTP", get("HUB_ALLOW_HTTP", ""))
	if err != nil {
		return Settings{}, err
	}
	if s.PublicURL, err = publicURL(get("HUB_PUBLIC_URL", ""), allowHTTP); err != nil {
		return Settings{}, err
	}
	switch {
	case s.AdminUser != "" && s.AdminPassword == "":
		return Settings{}, errors.New("HUB_ADMIN_USER is set but HUB_ADMIN_PASSWORD is not")
	case s.AdminUser == "" && s.AdminPassword != "":
		return Settings{}, errors.New("HUB_ADMIN_PASSWORD is set but HUB_ADMIN_USER is not")
	case s.AdminPassword != "" && utf8.RuneCountInString(s.AdminPassword) < minPassword:
		return Settings{}, fmt.Errorf("HUB_ADMIN_PASSWORD must have at least %d characters", minPassword)
	}
	if v := get("HUB_AUDIT_DAYS", ""); v != "" {
		if s.AuditDays, err = strconv.Atoi(v); err != nil || s.AuditDays < 1 || s.AuditDays > maxAuditDays {
			return Settings{}, fmt.Errorf("HUB_AUDIT_DAYS must be a number from 1 to %d", maxAuditDays)
		}
	}
	// Only the proxies themselves belong here, not the network they are in: any
	// other client in it could write the address the login lock counts.
	for _, v := range list(getenv("HUB_TRUSTED_PROXIES")) {
		p, err := netip.ParsePrefix(v)
		if err != nil {
			return Settings{}, errors.New("HUB_TRUSTED_PROXIES must list the reverse proxies only, each as in 10.0.0.5/32")
		}
		s.TrustedProxies = append(s.TrustedProxies, p.Masked())
	}
	if s.PluginGitHosts, err = PluginGitHosts(getenv); err != nil {
		return Settings{}, err
	}
	if s.PluginDir, err = pluginDir(get("HUB_PLUGIN_DIR", ""), s.DataDir); err != nil {
		return Settings{}, err
	}
	if s.Providers, err = providers(getenv, environ, allowHTTP); err != nil {
		return Settings{}, err
	}
	if !s.LocalAdmin() && len(s.Providers) == 0 {
		return Settings{}, errors.New("nobody could sign in: set HUB_ADMIN_USER and HUB_ADMIN_PASSWORD, or a provider with " + oidcPrefix + "<ID>_ISSUER, _CLIENT_ID and _CLIENT_SECRET")
	}
	return s, nil
}

var (
	gitHost    = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9.-]*[A-Za-z0-9])?(:[0-9]{1,5})?$`)
	plainHost  = regexp.MustCompile(`^([a-z0-9.-]+|\[[0-9a-f:.]+\])(:[0-9]+)?$`)
	providerID = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)
)

// list splits at commas and white space.
func list(s string) []string {
	return strings.FieldsFunc(s, func(r rune) bool { return r == ',' || r == ' ' || r == '\t' || r == '\n' || r == '\r' })
}

func boolean(name, v string) (bool, error) {
	if v == "" {
		return false, nil
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		return false, errors.New(name + " must be true or false")
	}
	return b, nil
}

func validPort(s string) bool {
	_, err := strconv.ParseUint(s, 10, 16)
	return err == nil
}

// webURL parses an http(s) URL without credentials, query and fragment. Plain
// http is for this machine only, unless allowed. The errors do not quote v.
func webURL(name, v string, allowHTTP bool) (*url.URL, error) {
	if v == "" {
		return nil, errors.New(name + " is required")
	}
	u, err := url.Parse(v)
	if err != nil || u.Hostname() == "" || u.Port() != "" && !validPort(u.Port()) || u.Scheme != "https" && u.Scheme != "http" {
		return nil, errors.New(name + " must be an address such as https://logs.example")
	}
	if u.User != nil || strings.ContainsAny(v, "?#") {
		return nil, errors.New(name + " must not have credentials, a query or a fragment")
	}
	if u.Scheme == "http" && !allowHTTP && !loopback(u.Hostname()) {
		return nil, errors.New(name + " must use https; HUB_ALLOW_HTTP=true allows http without encryption")
	}
	return u, nil
}

func loopback(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	a, err := netip.ParseAddr(host)
	return err == nil && a.Unmap().IsLoopback()
}

func publicURL(v string, allowHTTP bool) (string, error) {
	const name = "HUB_PUBLIC_URL"
	u, err := webURL(name, v, allowHTTP)
	if err != nil {
		return "", err
	}
	if u.Path != "" && u.Path != "/" {
		return "", errors.New(name + " must not have a path: the hub needs a host name of its own")
	}
	// Written as browsers write it in the Origin header.
	host := strings.ToLower(u.Host)
	// The address goes into commands people paste into a shell.
	if !plainHost.MatchString(host) {
		return "", errors.New(name + " must have a host name of ASCII letters, digits, dots and hyphens (xn--… for others)")
	}
	if def := map[string]string{"https": ":443", "http": ":80"}[u.Scheme]; u.Port() == def[1:] {
		host = strings.TrimSuffix(host, def)
	}
	return u.Scheme + "://" + host, nil
}

var providerFields = []string{"ISSUER", "CLIENT_ID", "CLIENT_SECRET", "LABEL", "KIND", "TRUST_EMAIL"}

// providers reads HUB_OIDC_<ID>_<FIELD>. The provider's id is <ID> in lower
// case with "_" replaced by "-", because rules, addresses and most shells do
// not agree on one character: HUB_OIDC_ACME_EU_ISSUER belongs to "acme-eu".
func providers(getenv func(string) string, environ []string, allowHTTP bool) ([]Provider, error) {
	spelling := map[string]string{} // id → <ID> as written
	for _, kv := range environ {
		name, _, _ := strings.Cut(kv, "=")
		rest, ok := strings.CutPrefix(name, oidcPrefix)
		if !ok || strings.TrimSpace(getenv(name)) == "" {
			continue
		}
		raw, found := "", false
		for _, f := range providerFields {
			if raw, found = strings.CutSuffix(rest, "_"+f); found {
				break
			}
		}
		if !found {
			return nil, fmt.Errorf("%s is not a known setting: use %s<ID>_ and one of %s", name, oidcPrefix, strings.Join(providerFields, ", "))
		}
		id := strings.ReplaceAll(strings.ToLower(raw), "_", "-")
		if !providerID.MatchString(id) {
			return nil, fmt.Errorf("%s: the provider id must be letters, digits and _, starting with a letter or digit", name)
		}
		if id == localID {
			return nil, fmt.Errorf("%s: the provider id %q is reserved for the local admin", name, localID)
		}
		if other, ok := spelling[id]; ok && other != raw {
			return nil, fmt.Errorf("two providers have the id %q in %s…", id, oidcPrefix)
		}
		spelling[id] = raw
	}
	var out []Provider
	for id, raw := range spelling {
		p, err := provider(getenv, id, oidcPrefix+raw+"_", allowHTTP)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	slices.SortFunc(out, func(a, b Provider) int { return strings.Compare(a.ID, b.ID) })
	return out, nil
}

func provider(getenv func(string) string, id, prefix string, allowHTTP bool) (Provider, error) {
	get := func(f string) string { return strings.TrimSpace(getenv(prefix + f)) }
	p := Provider{ID: id, Label: get("LABEL"), Kind: get("KIND"), Issuer: get("ISSUER"), ClientID: get("CLIENT_ID"), ClientSecret: get("CLIENT_SECRET")}
	for _, f := range []struct{ name, value string }{{"ISSUER", p.Issuer}, {"CLIENT_ID", p.ClientID}, {"CLIENT_SECRET", p.ClientSecret}} {
		if f.value == "" {
			return Provider{}, fmt.Errorf("%s%s is required for the provider %q", prefix, f.name, id)
		}
	}
	if p.Label == "" {
		p.Label = id
	}
	switch p.Kind {
	case "":
		p.Kind = KindGeneric
	case KindGeneric, KindGitLab, KindEntra:
	default:
		return Provider{}, fmt.Errorf("%sKIND must be %s, %s or %s", prefix, KindGitLab, KindEntra, KindGeneric)
	}
	u, err := webURL(prefix+"ISSUER", p.Issuer, allowHTTP)
	if err != nil {
		return Provider{}, err
	}
	if p.TrustEmail, err = boolean(prefix+"TRUST_EMAIL", get("TRUST_EMAIL")); err != nil {
		return Provider{}, err
	}
	if p.TrustEmail && p.Kind == KindGitLab {
		return Provider{}, fmt.Errorf("%sTRUST_EMAIL is not for GitLab, which says itself whether an email is verified", prefix)
	}
	if p.TrustEmail && manyTenants(p.Kind, u) {
		return Provider{}, fmt.Errorf("%sTRUST_EMAIL needs an issuer of one tenant: in any other one, everybody can claim any email", prefix)
	}
	return p, nil
}

// manyTenants reports whether a Microsoft issuer is open to foreign tenants.
func manyTenants(kind string, u *url.URL) bool {
	host := strings.ToLower(u.Hostname())
	if kind != KindEntra && !strings.Contains(host, "microsoftonline") && host != "sts.windows.net" {
		return false
	}
	for _, s := range strings.Split(strings.ToLower(u.Path), "/") {
		switch s {
		case "common", "organizations", "consumers", msConsumers:
			return true
		}
	}
	return false
}
