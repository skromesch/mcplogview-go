package config

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
)

const (
	// CapSSH, CapFS and CapHTTP are the capabilities a plugin can be granted.
	CapSSH  = "ssh"
	CapFS   = "fs"
	CapHTTP = "http"

	maxPluginTimeoutSeconds = 600
	maxPluginInstances      = 16
)

var pluginName = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`)

// PluginRef configures one Lua plugin and the capabilities it is granted.
type PluginRef struct {
	Name           string         `json:"name"`
	Enabled        *bool          `json:"enabled,omitempty"`
	Allow          []string       `json:"allow,omitempty"`
	SSH            *PluginSSH     `json:"ssh,omitempty"`
	FS             *PluginFS      `json:"fs,omitempty"`
	HTTP           *PluginHTTP    `json:"http,omitempty"`
	TimeoutSeconds int            `json:"timeoutSeconds,omitempty"`
	Instances      int            `json:"instances,omitempty"` // Lua states serving calls in parallel; 0: the host's default
	Opts           map[string]any `json:"opts,omitempty"`
	// Git is the repository `mcplogview plugin sync` installs the plugin from.
	Git string `json:"git,omitempty"`
	// Ref is the branch, tag or commit to check out (default: the remote HEAD).
	Ref string `json:"ref,omitempty"`
	// Subdir is the folder of the repository that has init.lua, as in
	// "tools/logs" (default: its root). Only this folder is installed.
	Subdir string `json:"subdir,omitempty"`
	// Path is the folder or .zip file that `mcplogview plugin sync` installs the
	// plugin from, instead of Git. It stays as written, for the lock file:
	// relative to the config file, or with ~.
	Path string `json:"path,omitempty"`
}

// PluginSSH is the ssh capability: where a plugin may connect and as whom.
type PluginSSH struct {
	AllowedCIDRs          []string `json:"allowedCIDRs"`
	User                  string   `json:"user"`
	IdentityFile          string   `json:"identityFile"`
	Port                  int      `json:"port,omitempty"`
	StrictHostKeyChecking bool     `json:"strictHostKeyChecking,omitempty"`
	// Isolated, KnownHostsFile and MuxDir mean the same as on Source; they
	// are internal switches, never read from JSON.
	Isolated       bool   `json:"-"`
	KnownHostsFile string `json:"-"`
	MuxDir         string `json:"-"`
	// HideRange, another such switch, keeps AllowedCIDRs out of the errors that
	// a plugin and its callers see.
	HideRange bool `json:"-"`
}

// PluginFS is the fs capability: the local directories a plugin may read.
type PluginFS struct {
	Roots []string `json:"roots"`
	// Within and Forbidden are internal switches for embedding programs, never
	// read from JSON. They are checked on the open root at each use, after
	// following links: Roots[i] must be or lie in Within[i], and no root may
	// be, contain or lie in the folder Forbidden.
	Within    []string `json:"-"`
	Forbidden string   `json:"-"`
}

// PluginHTTP is the http capability: the one web API a plugin may read, and the
// token that Go sends to it.
type PluginHTTP struct {
	BaseURL   string `json:"baseURL"`
	TokenFile string `json:"tokenFile,omitempty"` // read at each request
	CAFile    string `json:"caFile,omitempty"`    // PEM certificates to trust instead of the system's
	// Folder is an internal switch for embedding programs, never read from
	// JSON. When it is set, TokenFile and CAFile are names of files in this
	// folder, and no link is followed.
	Folder string `json:"-"`
	// HideAddress, another such switch, keeps BaseURL and what it leads to out
	// of the errors that a plugin and its callers see.
	HideAddress bool `json:"-"`
}

// Base checks BaseURL and returns it. The errors do not quote it, as it may
// have a password.
func (h PluginHTTP) Base() (*url.URL, error) {
	u, err := url.Parse(h.BaseURL)
	if err != nil {
		return nil, errors.New("http.baseURL is not a valid URL")
	}
	switch {
	case u.Scheme != "http" && u.Scheme != "https":
		return nil, errors.New("http.baseURL must start with http:// or https://")
	case u.User != nil:
		return nil, errors.New("http.baseURL must not contain a user or password")
	case u.Hostname() == "" || u.Opaque != "":
		return nil, errors.New("http.baseURL has no host")
	case strings.ContainsAny(h.BaseURL, "?#"):
		return nil, errors.New("http.baseURL must not contain a query or fragment")
	case strings.ContainsRune(u.Path, '\\') || strings.ContainsFunc(u.Path, unicode.IsControl):
		return nil, errors.New("http.baseURL has a character that is not allowed")
	case slices.ContainsFunc(strings.Split(u.Path, "/"), func(s string) bool { return s == "." || s == ".." }):
		return nil, errors.New("http.baseURL must not contain . or .. in its path")
	}
	if p := u.Port(); p != "" {
		if n, err := strconv.Atoi(p); err != nil || n < 1 || n > 65535 {
			return nil, errors.New("http.baseURL has an invalid port")
		}
	}
	return u, nil
}

// IsEnabled reports whether the plugin should be loaded (default true).
func (p PluginRef) IsEnabled() bool { return p.Enabled == nil || *p.Enabled }

// Allows reports whether the plugin was granted the capability.
func (p PluginRef) Allows(capability string) bool { return slices.Contains(p.Allow, capability) }

// Validate checks one plugin definition.
func (p PluginRef) Validate() error {
	if !pluginName.MatchString(p.Name) {
		return fmt.Errorf("invalid name %q (lowercase letters, digits, '_', '-')", p.Name)
	}
	if p.TimeoutSeconds < 0 || p.TimeoutSeconds > maxPluginTimeoutSeconds {
		return fmt.Errorf("timeoutSeconds must be 0..%d (got %d)", maxPluginTimeoutSeconds, p.TimeoutSeconds)
	}
	if p.Instances < 0 || p.Instances > maxPluginInstances {
		return fmt.Errorf("instances must be 0..%d (got %d)", maxPluginInstances, p.Instances)
	}
	if err := gitArg("git", p.Git); err != nil {
		return err
	}
	if err := gitArg("ref", p.Ref); err != nil {
		return err
	}
	if p.Ref != "" && p.Git == "" && p.Path == "" {
		return fmt.Errorf("ref requires git")
	}
	if p.Subdir != "" && p.Git == "" {
		return fmt.Errorf("subdir requires git")
	}
	if err := ValidSubdir(p.Subdir); err != nil {
		return err
	}
	if p.Path != "" && (p.Git != "" || p.Ref != "") {
		return fmt.Errorf("path cannot be used together with git or ref")
	}
	if strings.ContainsFunc(p.Path, unicode.IsControl) {
		return fmt.Errorf("path must not contain control characters")
	}
	for _, a := range p.Allow {
		if a != CapSSH && a != CapFS && a != CapHTTP {
			return fmt.Errorf("unknown allow value %q (ssh, fs, http)", a)
		}
	}
	if p.Allows(CapSSH) {
		s := p.SSH
		if s == nil {
			return fmt.Errorf("allow %q requires an ssh block", CapSSH)
		}
		if len(s.AllowedCIDRs) == 0 {
			return fmt.Errorf("ssh.allowedCIDRs must not be empty")
		}
		for _, c := range s.AllowedCIDRs {
			if _, _, err := net.ParseCIDR(c); err != nil {
				return fmt.Errorf("ssh.allowedCIDRs: invalid CIDR %q", c)
			}
		}
		if s.User == "" || s.IdentityFile == "" {
			return fmt.Errorf("ssh.user and ssh.identityFile are required")
		}
		if strings.HasPrefix(s.User, "-") {
			return fmt.Errorf("ssh.user must not start with '-'")
		}
		if s.Port < 0 || s.Port > 65535 {
			return fmt.Errorf("ssh.port out of range: %d", s.Port)
		}
	}
	if p.Allows(CapFS) {
		if p.FS == nil || len(p.FS.Roots) == 0 {
			return fmt.Errorf("allow %q requires fs.roots", CapFS)
		}
		for _, r := range p.FS.Roots {
			if r == "" {
				return fmt.Errorf("fs.roots must not contain empty paths")
			}
		}
	}
	if p.Allows(CapHTTP) {
		if p.HTTP == nil || p.HTTP.BaseURL == "" {
			return fmt.Errorf("allow %q requires http.baseURL", CapHTTP)
		}
		if _, err := p.HTTP.Base(); err != nil {
			return err
		}
	}
	return nil
}

// gitArg rejects values that git could misread as options or that would not
// survive as one argument.
func gitArg(field, v string) error {
	if v == "" {
		return nil
	}
	if strings.HasPrefix(v, "-") {
		return fmt.Errorf("%s must not start with '-' (got %q)", field, v)
	}
	if strings.ContainsFunc(v, func(r rune) bool { return r == 0 || unicode.IsSpace(r) }) {
		return fmt.Errorf("%s must not contain whitespace or NUL (got %q)", field, v)
	}
	return nil
}

// ValidSubdir checks a Subdir; "" is the root.
func ValidSubdir(dir string) error {
	if dir == "" {
		return nil
	}
	bad := path.IsAbs(dir) || path.Clean(dir) != dir || dir == "." || strings.ContainsAny(dir, `\:`) || strings.ContainsFunc(dir, unicode.IsControl)
	for _, part := range strings.Split(dir, "/") {
		bad = bad || part == ".." || strings.EqualFold(part, ".git")
	}
	if bad {
		return fmt.Errorf("subdir must be a folder inside the repository like tools/logs, without a slash at its ends, .., \\ and : (got %q)", dir)
	}
	return nil
}

func (c *Config) validatePlugins() error {
	seen := make(map[string]struct{}, len(c.Plugins))
	for i, p := range c.Plugins {
		if err := p.Validate(); err != nil {
			return fmt.Errorf("plugins[%d] (%s): %w", i, p.Name, err)
		}
		if _, dup := seen[p.Name]; dup {
			return fmt.Errorf("plugins[%d]: duplicate plugin name: %s", i, p.Name)
		}
		seen[p.Name] = struct{}{}
	}
	return nil
}

func (c *Config) finalizePlugins(baseDir string) {
	if len(c.PluginDirs) == 0 {
		c.PluginDirs = []string{"plugins"}
	}
	for i, d := range c.PluginDirs {
		c.PluginDirs[i] = resolvePath(baseDir, d)
	}
	for i := range c.Plugins {
		p := &c.Plugins[i]
		if p.SSH != nil {
			p.SSH.IdentityFile = resolvePath(baseDir, p.SSH.IdentityFile)
			if p.SSH.Port == 0 {
				p.SSH.Port = 22
			}
		}
		if p.HTTP != nil {
			p.HTTP.TokenFile = resolvePath(baseDir, p.HTTP.TokenFile)
			p.HTTP.CAFile = resolvePath(baseDir, p.HTTP.CAFile)
		}
		if p.FS != nil {
			for j, r := range p.FS.Roots {
				p.FS.Roots[j] = resolvePath(baseDir, r)
			}
		}
	}
}
