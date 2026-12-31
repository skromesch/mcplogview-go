package project

import (
	"encoding/json"
	"errors"
	"io/fs"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/skromesch/mcplogview-go/internal/config"
	"github.com/skromesch/mcplogview-go/internal/hub/lang"
	"github.com/skromesch/mcplogview-go/internal/plugin"
)

// The access token with which the hub fetches a plugin from a private
// repository is in the folder secrets, too, in a file of its own for each
// plugin. No block can name this file, as its name begins with a dot. Only
// GitLogin returns the token, for git.

// GitUser is the user name that goes with a token when nobody gives another
// one. GitLab and GitHub take any.
const GitUser = "oauth2"

const (
	gitTokenPrefix = ".git-"
	maxGitUser     = 200
	maxGitToken    = 64 << 10 // bytes of the file
)

var (
	errGitUser  = errors.New(lang.T("the user name of the access token can have at most 200 characters, without spaces, colons and accented letters", "a hozzáférési token felhasználóneve legfeljebb 200 karakter lehet, szóköz, kettőspont és ékezetes betű nélkül"))
	errGitOwner = errors.New(lang.T("an access token can only be saved for a plugin with an https git address", "hozzáférési token csak olyan pluginhez menthető, amelynek https git címe van"))
)

type gitToken struct {
	Origin string `json:"origin"` // the only place where it is sent
	User   string `json:"user"`
	Token  string `json:"token"`
}

// GitTokenInfo is what may be shown of a token.
type GitTokenInfo struct {
	Since time.Time // zero: there is none
	Host  string    // for which it was entered
	User  string
	Fits  bool // the address is at that host
}

// gitOrigin is the scheme, host and port of an address in one spelling.
func gitOrigin(address string) string {
	u, err := url.Parse(address)
	if err != nil || u.Scheme != "https" || u.Host == "" {
		return ""
	}
	return "https://" + strings.TrimSuffix(strings.ToLower(u.Host), ":443")
}

func gitTokenFile(plugin string) (string, error) {
	if (config.PluginRef{Name: plugin}).Validate() != nil {
		return "", errGitOwner
	}
	return gitTokenPrefix + plugin, nil
}

// CheckGitToken tells whether SetGitToken would take the user and token.
func CheckGitToken(user, token string) error {
	if _, err := plugin.HTTPToken([]byte(token)); err != nil {
		return errTokenText
	}
	if len(user) > maxGitUser || strings.ContainsFunc(user, func(r rune) bool { return r <= ' ' || r > '~' || r == ':' }) {
		return errGitUser
	}
	return nil
}

// SetGitToken stores the token of a plugin for the host of its address, in
// place of an earlier one. The errors never quote it.
func SetGitToken(p Paths, name, address, user, token string) error {
	if user == "" {
		user = GitUser
	}
	if err := CheckGitToken(user, token); err != nil {
		return err
	}
	file, err := gitTokenFile(name)
	t := gitToken{Origin: gitOrigin(address), User: user, Token: strings.TrimSpace(token)}
	if err != nil || t.Origin == "" {
		return errGitOwner
	}
	data, err := json.Marshal(t)
	if err != nil {
		return storageError(errSecretStore, err)
	}
	p, unlock, err := p.lock()
	if err != nil {
		return err
	}
	defer unlock()
	dir, err := p.openSecrets(true)
	if err != nil {
		return err
	}
	defer dir.Close()
	if err := replaceFile(dir, file, append(data, '\n')); err != nil {
		return storageError(errSecretStore, err)
	}
	return nil
}

// readGitToken returns the zero token when there is none.
func (p Paths) readGitToken(name string) (t gitToken, since time.Time, err error) {
	file, err := gitTokenFile(name)
	if err != nil {
		return t, since, err
	}
	p, unlock, err := p.lock()
	if err != nil {
		return t, since, err
	}
	defer unlock()
	dir, err := p.openSecrets(false)
	if errors.Is(err, fs.ErrNotExist) {
		return t, since, nil
	}
	if err != nil {
		return t, since, err
	}
	defer dir.Close()
	st, err := dir.Lstat(file)
	if errors.Is(err, fs.ErrNotExist) {
		return t, since, nil
	}
	if err == nil {
		t, err = readGitTokenFile(dir, file)
	}
	if err != nil {
		return gitToken{}, since, storageError(errSecretDir, err)
	}
	return t, st.ModTime(), nil
}

func readGitTokenFile(dir *os.Root, file string) (t gitToken, err error) {
	data, err := readPlain(dir, file, maxGitToken)
	if err != nil {
		return t, err
	}
	if json.Unmarshal(data, &t) != nil || t.Origin == "" || CheckGitToken(t.User, t.Token) != nil {
		return gitToken{}, errFileUnusable // the error of json could quote it
	}
	return t, nil
}

// GitTokenOf tells about the token of a plugin with this address.
func GitTokenOf(p Paths, name, address string) (GitTokenInfo, error) {
	t, since, err := p.readGitToken(name)
	if err != nil || since.IsZero() {
		return GitTokenInfo{}, err
	}
	return GitTokenInfo{Since: since, Host: strings.TrimPrefix(t.Origin, "https://"), User: t.User, Fits: t.Origin == gitOrigin(address)}, nil
}

// GitLogin returns what git signs in with at the address, or nothing: a token
// that was entered for another host is not for this one.
func GitLogin(p Paths, name, address string) (user, token string, err error) {
	t, _, err := p.readGitToken(name)
	if err != nil || t.Origin == "" || t.Origin != gitOrigin(address) {
		return "", "", err
	}
	return t.User, t.Token, nil
}

// DeleteGitToken removes the token of a plugin. Without one the error is
// ErrNoToken.
func DeleteGitToken(p Paths, name string) error {
	file, err := gitTokenFile(name)
	if err != nil {
		return err
	}
	p, unlock, err := p.lock()
	if err != nil {
		return err
	}
	defer unlock()
	dir, err := p.openSecrets(false)
	if errors.Is(err, fs.ErrNotExist) {
		return ErrNoToken
	}
	if err != nil {
		return err
	}
	defer dir.Close()
	if err := dir.Remove(file); errors.Is(err, fs.ErrNotExist) {
		return ErrNoToken
	} else if err != nil {
		return storageError(errSecretGone, err)
	}
	return nil
}
