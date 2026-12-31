package project

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/skromesch/mcplogview-go/internal/config"
	"github.com/skromesch/mcplogview-go/internal/logs"
	"github.com/skromesch/mcplogview-go/internal/plugin"
)

// FindSSH returns the place of the plugin that may use ssh under this name, or
// -1. A plugin whose block is refused reaches nothing, so it is not found.
func (f PluginFile) FindSSH(name string) int {
	return slices.IndexFunc(f.Entries, func(e PluginEntry) bool { return e.checked.SSH != nil && e.Ref.Name == name })
}

// UsesSSH reports whether FindSSH finds the plugin by its Ref.Name.
func (e PluginEntry) UsesSSH() bool { return e.checked.SSH != nil }

// SSHTarget returns the port at which the plugin reaches host. ok is false when
// its ssh capability would refuse the host.
func (e PluginEntry) SSHTarget(host string) (port int, ok bool) {
	if e.checked.SSH == nil || !plugin.SSHHostAllowed(*e.checked.SSH, host) {
		return 0, false
	}
	return e.checked.SSH.Port, true
}

// hubSSH runs the ssh calls of plugins like the default backend, but its errors
// tell an agent what to do when ssh refuses the key of a host, and name no file of
// the hub.
type hubSSH struct{}

func (hubSSH) Exec(ctx context.Context, src config.Source, script string) ([]byte, error) {
	out, err := logs.RunScriptLimit(ctx, src, script, logs.MaxSSHBytes)
	return out, pluginError(src, err)
}

func (hubSSH) Tail(ctx context.Context, src config.Source, path string, offset int64, maxLines int) (logs.RangeResult, error) {
	r, err := logs.ReadSSHRange(ctx, src, path, offset, maxLines)
	return r, pluginError(src, err)
}

// sshError has a text of its own in place of what ssh wrote.
type sshError struct {
	msg  string
	exit *exec.ExitError
}

func (e *sshError) Error() string { return e.msg }
func (e *sshError) Unwrap() error { return e.exit }

// pluginError makes an error of package logs fit for an agent. src is the source
// that the ssh capability made of a checked block.
func pluginError(src config.Source, err error) error {
	var exit *exec.ExitError
	if !errors.As(err, &exit) {
		return err // ssh wrote nothing
	}
	if e := hostKeyError(src, err); e != err {
		return e
	}
	status := exit.Error()
	said := strings.TrimPrefix(strings.TrimPrefix(err.Error(), status), ": ")
	project := Paths{Root: filepath.Dir(filepath.Dir(src.KnownHostsFile))}
	kept := strings.TrimSpace(strings.Join(LinesWithoutHubPaths(said, exit.ExitCode() == 255, src, project.dataDir()), ""))
	if kept != "" {
		status += ": " + kept
	}
	return &sshError{status, exit}
}

var absPath = regexp.MustCompile(`(^|[^A-Za-z0-9.~_-])/[^\s/]`)

// LinesWithoutHubPaths returns the lines of what ssh and the remote side said
// that name no path of the hub: ssh quotes the files it uses. own means that the
// text is from ssh itself, which it is with exit status 255; then no line with
// an absolute path stays. Otherwise the remote command wrote most of it, and only
// the hub's own files count: a server may have folders of the same name.
func LinesWithoutHubPaths(text string, own bool, src config.Source, dataDir string) (out []string) {
	dirs := []string{dataDir}
	if abs, err := filepath.Abs(dataDir); err == nil {
		dirs = append(dirs, abs)
	}
	if real, err := filepath.EvalSymlinks(dataDir); err == nil {
		dirs = append(dirs, real)
	}
	files := []string{src.IdentityFile, src.KnownHostsFile, src.MuxDir}
	var hidden func(line string) bool
	if own {
		hide := slices.Concat([]string{"known_hosts", "/ssh/keys", "/.ssh", "mlvhub-"}, dirs, files)
		if home, err := os.UserHomeDir(); err == nil && home != "/" {
			hide = append(hide, home)
		}
		hidden = func(l string) bool {
			return absPath.MatchString(l) || slices.ContainsFunc(hide, func(s string) bool { return s != "" && strings.Contains(l, s) })
		}
	} else {
		hidden = hubFiles(dirs, files).MatchString
	}
	for l := range strings.Lines(text) {
		if !hidden(l) {
			out = append(out, l)
		}
	}
	return out
}

// hubFiles matches the paths of files, and of what the hub keeps in its data
// folder dirs, as whole path elements.
func hubFiles(dirs, files []string) *regexp.Regexp {
	var alt []string
	for _, d := range dirs {
		if !filepath.IsAbs(d) {
			continue
		}
		at := func(name string) string { return regexp.QuoteMeta(filepath.Join(d, name)) }
		alt = append(alt, at("projects"), at("hub.db")+`(-[a-z]+)?`, at("hub.log")+`(\.[0-9]+)?`)
	}
	for _, f := range files {
		if f != "" {
			alt = append(alt, regexp.QuoteMeta(f))
		}
	}
	// A dot may also end a sentence.
	return regexp.MustCompile(`(^|[^A-Za-z0-9.~_-])(` + strings.Join(alt, "|") + `)\.?($|[^A-Za-z0-9._-])`)
}

// hostKeyError replaces the error of an ssh that did not accept the key of the
// source's host. Its messages name the host, unlike those of another ssh that
// the remote command may have run.
func hostKeyError(src config.Source, err error) error {
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 255 {
		return err
	}
	host := src.Host
	if src.Port != 0 && src.Port != 22 {
		host = "[" + src.Host + "]:" + strconv.Itoa(src.Port)
	}
	const approve = `an admin of the project has to approve it in the hub, on the project's plugins page ("Plugins")`
	switch text := err.Error(); {
	case strings.Contains(text, " host key for "+host+" is marked as revoked"):
		return &sshError{"the host key of this server is marked as revoked in the hub, so the hub did not connect; ask a system administrator of the hub", exit}
	case strings.Contains(text, "Host key for "+host+" has changed "):
		return &sshError{"the host key of this server has changed, so the hub did not connect; if the change is genuine, " + approve, exit}
	case strings.Contains(text, " host key is known for "+host+" and "):
		return &sshError{"the host key of this server is not approved yet, so the hub did not connect; " + approve, exit}
	}
	return err
}
