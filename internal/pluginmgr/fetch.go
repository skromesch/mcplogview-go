package pluginmgr

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/skromesch/mcplogview-go/internal/config"
	"github.com/skromesch/mcplogview-go/internal/logs"
)

// Kinds of errors of Fetch and Latest (errors.Is). Any other error may quote what git or
// the remote side wrote, but never a token.
var (
	ErrRef         = errors.New("the ref is not in the repository")
	ErrSubdir      = errors.New("the repository has no such folder")
	ErrTree        = errors.New("the repository has a symlink or a submodule")
	ErrNoPlugin    = errors.New("the repository has no init.lua")
	ErrTooLarge    = errors.New("the repository is too large")
	ErrSignIn      = errors.New("the host refused the sign-in or has no such repository") // it does not tell which
	ErrUnreachable = errors.New("the host cannot be reached")
	ErrCertificate = errors.New("the certificate of the host is not trusted")
	ErrRedirect    = errors.New("the host answered with another address")
	ErrNotGit      = errors.New("there is no git repository at the address")
)

// saidBy tells the kind of an error from what git writes in its last words.
var saidBy = []struct {
	text string
	kind error
}{
	{"could not read Username", ErrSignIn}, {"could not read Password", ErrSignIn}, {"Authentication failed", ErrSignIn},
	{"returned error: 401", ErrSignIn}, {"returned error: 403", ErrSignIn}, {"returned error: 404", ErrSignIn}, {" not found", ErrSignIn},
	{"returned error: 30", ErrRedirect}, {"unable to update url base from redirection", ErrRedirect},
	{"certificate", ErrCertificate}, {"SSL", ErrUnreachable}, {"TLS", ErrUnreachable},
	{"Could not resolve host", ErrUnreachable}, {"Couldn't connect", ErrUnreachable}, {"Could not connect", ErrUnreachable}, {"Failed to connect", ErrUnreachable},
	{"Connection refused", ErrUnreachable}, {"Connection timed out", ErrUnreachable}, {"No route to host", ErrUnreachable}, {"Network is unreachable", ErrUnreachable}, {"Could not resolve proxy", ErrUnreachable},
	{"not our ref", ErrRef}, {"unadvertised object", ErrRef}, {"couldn't find remote ref", ErrRef},
	{"is this a git repository", ErrNotGit}, {"invalid server response", ErrNotGit}, {"protocol error", ErrNotGit},
}

// tooMuch is what git writes when it needs more memory than allocLimit. The host
// can make it write other lines before, but none of its own without "remote:".
var tooMuch = regexp.MustCompile(`(?m)^(fatal|error): attempting to allocate \d+ over limit \d+`)

// Repo is what Fetch gets. Ref is a branch, a tag or a full commit id; "" means
// the default branch. Subdir is as in the config. With a Token git signs in at
// the host of the URL, and only there, as User.
type Repo struct {
	URL, Ref, Subdir string
	User, Token      string
}

const (
	maxTreeSize  = 32 << 20 // bytes of all files of the commit
	maxTreeFiles = 2000
	maxGitOutput = 1 << 20
	maxGitError  = 300 // characters
)

// Changed in tests.
var (
	fetchProtocol       = "https"
	maxDownload   int64 = 64 << 20
	// Of each piece of memory that git asks for. A small answer of the host can
	// need a lot of it when it is unpacked.
	allocLimit = "64m"
)

// fetchConfig is all the configuration git gets.
var fetchConfig = [][2]string{
	{"http.followRedirects", "false"}, // also turns http-alternates off
	{"credential.helper", ""},
	{"core.askPass", ""},
	{"core.hooksPath", os.DevNull},
	{"core.symlinks", "false"},
	{"core.fsmonitor", "false"},
	{"core.protectHFS", "true"},
	{"core.protectNTFS", "true"},
	{"core.autocrlf", "false"},
	{"core.bigFileThreshold", "1m"}, // larger ones are not held in memory
	{"core.deltaBaseCacheLimit", "16m"},
	{"pack.threads", "1"},
	{"fetch.unpackLimit", "1"}, // keep the pack, so that its size on disk is what was sent
	{"fetch.recurseSubmodules", "false"},
	{"submodule.recurse", "false"},
	{"gc.auto", "0"},
	{"maintenance.auto", "false"},
}

// passedOn are the server's variables that git may need to reach a host.
// Nothing else is passed on: the hub's own have passwords.
var passedOn = []string{
	"PATH", "TMPDIR", "SYSTEMROOT", "TEMP", "TMP",
	"HTTPS_PROXY", "https_proxy", "ALL_PROXY", "all_proxy", "NO_PROXY", "no_proxy",
	"SSL_CERT_FILE", "SSL_CERT_DIR", "GIT_SSL_CAINFO", "GIT_SSL_CAPATH",
}

func (r Repo) env(dir string) []string {
	cfg := fetchConfig
	if r.Token != "" {
		// The environment is the one place that nobody else reads and that leaves
		// nothing behind.
		cfg = append(slices.Clip(cfg), [2]string{"http." + r.origin() + "/.extraHeader", "Authorization: Basic " + r.basic()})
	}
	env := []string{
		// Not the configuration of a repository that dir happens to be in.
		"GIT_CEILING_DIRECTORIES=" + filepath.Dir(dir),
		"HOME=" + os.DevNull, // no .netrc
		"XDG_CONFIG_HOME=" + os.DevNull,
		"LC_ALL=C",
		"GIT_CONFIG_GLOBAL=" + os.DevNull,
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_ATTR_NOSYSTEM=1",
		"GIT_TERMINAL_PROMPT=0",
		"GIT_PROTOCOL_FROM_USER=0",
		"GIT_ALLOW_PROTOCOL=" + fetchProtocol,
		"GIT_ALLOC_LIMIT=" + allocLimit,
		"GIT_CONFIG_COUNT=" + strconv.Itoa(len(cfg)),
	}
	for i, c := range cfg {
		env = append(env, fmt.Sprintf("GIT_CONFIG_KEY_%d=%s", i, c[0]), fmt.Sprintf("GIT_CONFIG_VALUE_%d=%s", i, c[1]))
	}
	for _, k := range passedOn {
		if v := os.Getenv(k); v != "" { // an empty one is not the same as none to git
			env = append(env, k+"="+v)
		}
	}
	// libcurl does not read what the rest of the hub trusts. The system's own
	// authorities stay trusted, as they do there.
	if file := os.Getenv("SSL_CERT_FILE"); file != "" && os.Getenv("GIT_SSL_CAINFO") == "" {
		env = append(env, "GIT_SSL_CAINFO="+file)
		if st, err := os.Stat(systemCerts); err == nil && st.IsDir() && os.Getenv("GIT_SSL_CAPATH") == "" {
			env = append(env, "GIT_SSL_CAPATH="+systemCerts)
		}
	}
	return env
}

const systemCerts = "/etc/ssl/certs"

// origin is the scheme and host of the URL.
func (r Repo) origin() string {
	u, err := url.Parse(r.URL)
	if err != nil {
		return ""
	}
	return u.Scheme + "://" + u.Host
}

func (r Repo) basic() string {
	return base64.StdEncoding.EncodeToString([]byte(r.User + ":" + r.Token))
}

var percent = regexp.MustCompile(`%[0-9A-F]{2}`)

// hide masks the token in a text, however git or the host wrote it.
func (r Repo) hide(s string) string {
	if r.Token == "" {
		return s
	}
	forms := []string{url.QueryEscape(r.Token), url.PathEscape(r.Token), r.Token}
	for _, enc := range []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding} {
		forms = append(forms, enc.EncodeToString([]byte(r.User+":"+r.Token)), enc.EncodeToString([]byte(r.Token)))
	}
	slices.SortStableFunc(forms, func(a, b string) int { return len(b) - len(a) })
	for i, f := range forms {
		forms[i] = percent.ReplaceAllString(regexp.QuoteMeta(f), "(?i:$0)")
	}
	return regexp.MustCompile(strings.Join(forms, "|")).ReplaceAllString(s, "***")
}

// Fetch writes the files of one commit of a plugin's repository into the empty
// folder dir, an absolute path, without git's own data, and returns the commit.
// Of a repository with a Subdir these are the files in it. It is for a
// server that does not trust the repository: only https without redirects,
// none of the user's configuration, credentials or hooks, no symlinks or
// submodules, and limits on size, output and, through ctx, time. After an
// error dir may hold data of git.
func Fetch(ctx context.Context, r Repo, dir string) (commit string, err error) {
	if err := config.ValidSubdir(r.Subdir); err != nil {
		return "", ErrSubdir
	}
	r, name, _, err := r.find(ctx, dir)
	if err != nil {
		return "", err
	}
	// The other commands do not talk to the host, so they do not get the token.
	local := Repo{URL: r.URL}
	if _, err := local.git(ctx, dir, "init", "--quiet", "--template="); err != nil {
		return "", err
	}
	err = r.download(ctx, dir, name)
	if other, ok := r.repository(); ok && errors.Is(err, ErrRedirect) { // findRef did not ask for a commit
		r = other
		err = r.download(ctx, dir, name)
	}
	if err != nil {
		return "", err
	}
	out, err := local.git(ctx, dir, "rev-parse", "--verify", "--quiet", "FETCH_HEAD^{commit}")
	if err != nil {
		return "", err
	}
	if commit = strings.TrimSpace(out); !commitRe.MatchString(commit) {
		return "", errors.New("git named no commit")
	}
	if commitRe.MatchString(name) && name != commit {
		return "", ErrRef // the id of a tag, or not what was asked for
	}
	top := commit
	if r.Subdir != "" {
		// git follows no link here, so the folder is a real one.
		top += ":" + r.Subdir
		kind, err := local.git(ctx, dir, "cat-file", "-t", top)
		if ctx.Err() != nil {
			return "", err
		}
		if err != nil || strings.TrimSpace(kind) != "tree" {
			return "", ErrSubdir
		}
	}
	tree, err := local.git(ctx, dir, "ls-tree", "-r", "-l", "-z", "--full-tree", top)
	if err != nil {
		return "", err
	}
	if err := checkTree(tree); err != nil {
		return "", err
	}
	// Only the files that were checked are written.
	if _, err := local.git(ctx, dir, "read-tree", "--reset", "-u", top); err != nil {
		return "", err
	}
	return commit, os.RemoveAll(filepath.Join(dir, ".git"))
}

// Latest returns the commit that Fetch would install now. It only asks the host
// for the names of its branches and tags, under the same rules, and downloads no
// file. A Ref that is a commit id has no later one; the error is ErrRef then.
func Latest(ctx context.Context, r Repo) (commit string, err error) {
	if IsCommit(r.Ref) {
		return "", ErrRef
	}
	dir, err := os.MkdirTemp("", "git-refs-") // git needs one that is no repository
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(dir)
	_, _, commit, err = r.find(ctx, dir)
	return commit, err
}

// IsCommit reports whether a ref is a full commit id, which always stands for
// the same files.
func IsCommit(ref string) bool { return commitRe.MatchString(strings.ToLower(ref)) }

// find is findRef at the address of r or, after a redirect, at the other one.
// It returns r with the address that answered.
func (r Repo) find(ctx context.Context, dir string) (at Repo, name, commit string, err error) {
	name, commit, err = r.findRef(ctx, dir)
	if other, ok := r.repository(); ok && errors.Is(err, ErrRedirect) {
		r = other
		name, commit, err = r.findRef(ctx, dir)
	}
	return r, name, commit, err
}

// repository returns r with the usual address of the repository whose page has
// the URL. For the page itself many hosts answer with a redirect to it. That is
// not read: only the path changes, so the host, for which the token is, stays.
// ok is false when there is no other address to try.
func (r Repo) repository() (other Repo, ok bool) {
	u, err := url.Parse(r.URL)
	if err != nil || u.RawQuery != "" || u.ForceQuery || strings.Contains(r.URL, "#") {
		return r, false
	}
	path := strings.TrimRight(u.EscapedPath(), "/")
	if path == "" {
		return r, false
	}
	other = r
	other.URL = r.origin() + strings.TrimSuffix(path, ".git") + ".git"
	return other, other.URL != r.URL && other.origin() == r.origin()
}

// findRef returns what to ask the remote side for: the full name of a branch
// or tag, or a commit; and the commit that it stands for.
func (r Repo) findRef(ctx context.Context, dir string) (name, commit string, err error) {
	ref := r.Ref
	// The characters git allows in no name; some would make a pattern or a
	// refspec with two sides.
	if strings.HasPrefix(ref, "-") || strings.HasPrefix(ref, "+") || strings.ContainsAny(ref, ` ~^:?*[\`) || strings.Contains(ref, "..") ||
		strings.Contains(ref, "@{") || strings.ContainsFunc(ref, unicode.IsControl) {
		return "", "", ErrRef
	}
	// Not looked up as a name: a branch called like the commit could stand for
	// another one.
	if IsCommit(ref) {
		id := strings.ToLower(ref)
		return id, id, nil
	}
	names := []string{"refs/heads/" + ref, "refs/tags/" + ref}
	switch {
	case ref == "":
		names = []string{"HEAD"}
	case strings.HasPrefix(ref, "refs/"):
		names = []string{ref}
	}
	ask := names
	for _, name := range names {
		if strings.HasPrefix(name, "refs/tags/") {
			ask = append(slices.Clip(ask), name+peeled)
		}
	}
	out, err := r.git(ctx, dir, append([]string{"ls-remote", "--quiet", "--", r.URL}, ask...)...)
	if err != nil {
		return "", "", err
	}
	ids := map[string]string{}
	for l := range strings.Lines(out) {
		id, name, _ := strings.Cut(strings.TrimSpace(l), "\t")
		ids[name] = id
	}
	for _, name := range names {
		id, ok := ids[name]
		if !ok {
			continue
		}
		if of := ids[name+peeled]; of != "" {
			id = of
		}
		if !commitRe.MatchString(id) {
			return "", "", errors.New("git named no commit")
		}
		return name, id, nil
	}
	if ref == "" {
		return "", "", ErrNotGit // or an empty one
	}
	return "", "", ErrRef
}

// peeled is at the end of the name under which a host lists the commit of an
// annotated tag; the tag itself has an id of its own.
const peeled = "^{}"

// download fetches one commit. git has no limit for the size of what it is
// sent, so the folder is watched.
func (r Repo) download(ctx context.Context, dir, name string) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	watched := make(chan struct{})
	go func() {
		defer close(watched)
		t := time.NewTicker(100 * time.Millisecond)
		defer t.Stop()
		for {
			if folderSize(dir) > maxDownload {
				cancel(ErrTooLarge)
				return
			}
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
		}
	}()
	_, err := r.git(ctx, dir, "fetch", "--quiet", "--depth=1", "--no-tags", "--no-recurse-submodules", "--", r.URL, name)
	if err == nil && folderSize(dir) > maxDownload {
		err = ErrTooLarge
	}
	cancel(nil)
	<-watched
	return err
}

func folderSize(dir string) (n int64) {
	_ = filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() {
			if st, err := d.Info(); err == nil {
				n += st.Size()
			}
		}
		return nil // files come and go
	})
	return n
}

// checkTree looks at the output of ls-tree before anything is written.
func checkTree(tree string) error {
	var size int64
	files, plugin := 0, false
	for item := range strings.SplitSeq(strings.TrimSuffix(tree, "\x00"), "\x00") {
		if item == "" {
			continue
		}
		meta, name, _ := strings.Cut(item, "\t")
		f := strings.Fields(meta) // mode, type, id, size
		if len(f) != 4 || f[0] != "100644" && f[0] != "100755" && f[0] != "100664" || f[1] != "blob" {
			return ErrTree
		}
		n, err := strconv.ParseInt(f[3], 10, 64)
		if err != nil || n < 0 {
			return ErrTree
		}
		files++
		if size += n; n > maxTreeSize || size > maxTreeSize || files > maxTreeFiles {
			return ErrTooLarge
		}
		plugin = plugin || name == "init.lua"
	}
	if !plugin {
		return ErrNoPlugin
	}
	return nil
}

// git runs git in dir and returns its output. Its processes end with ctx
// or when they write too much.
func (r Repo) git(ctx context.Context, dir string, args ...string) (string, error) {
	ctx, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	cmd.Env = append(r.env(dir), "PWD="+dir)
	logs.OwnGroup(cmd)
	cmd.WaitDelay = 2 * time.Second
	stdout := &limited{max: maxGitOutput, over: func() { stop(ErrTooLarge) }}
	stderr := &limited{max: 8 << 10}
	cmd.Stdout, cmd.Stderr = stdout, stderr
	err := cmd.Run()
	if cause := context.Cause(ctx); cause != nil {
		return "", fmt.Errorf("git %s: %w", args[0], cause)
	}
	if err != nil {
		said := stderr.buf.String()
		text := r.hide(plainLine(r.hide(said)))
		if len(text) > 0 && stderr.buf.Len() == stderr.max && r.Token != "" {
			text = "" // a part of the token may be at its end
		}
		if tooMuch.MatchString(said) {
			return "", fmt.Errorf("git %s: %w", args[0], ErrTooLarge)
		}
		for l := range strings.Lines(said) {
			// "remote:" is before what the host wrote.
			l = strings.ReplaceAll(l, r.URL, "")
			for _, s := range saidBy {
				if strings.HasPrefix(l, "fatal: ") && strings.Contains(l, s.text) {
					return "", &saidError{s.kind, fmt.Sprintf("git %s: %s: %s", args[0], s.kind, shorten(text))}
				}
			}
		}
		if text != "" {
			return "", fmt.Errorf("git %s: %w: %s", args[0], err, shorten(text))
		}
		return "", fmt.Errorf("git %s: %w", args[0], err)
	}
	return stdout.buf.String(), nil
}

// saidError is an error of a known kind with git's own words.
type saidError struct {
	kind error
	msg  string
}

func (e *saidError) Error() string { return e.msg }
func (e *saidError) Unwrap() error { return e.kind }

// limited keeps the first max bytes and reports once that there are more.
type limited struct {
	buf  bytes.Buffer
	max  int
	over func()
}

func (l *limited) Write(p []byte) (int, error) {
	if room := l.max - l.buf.Len(); len(p) <= room {
		l.buf.Write(p)
	} else {
		l.buf.Write(p[:room])
		if l.over != nil {
			l.over()
			l.over = nil
		}
	}
	return len(p), nil
}

// plainLine makes one line of a text that the remote side may have written.
func plainLine(s string) string {
	return strings.Join(strings.Fields(strings.Map(func(r rune) rune {
		switch {
		case unicode.IsSpace(r):
			return ' '
		case !unicode.IsPrint(r):
			return -1
		}
		return r
	}, strings.ToValidUTF8(s, "?"))), " ")
}

func shorten(s string) string {
	if r := []rune(s); len(r) > maxGitError {
		s = string(r[:maxGitError]) + "…"
	}
	return s
}
