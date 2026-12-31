package project

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/skromesch/mcplogview-go/internal/config"
	"github.com/skromesch/mcplogview-go/internal/hub/lang"
	"github.com/skromesch/mcplogview-go/internal/plugin"
)

// The folder secrets has the tokens that plugins with the http capability send,
// and the certificates that they trust. Nothing here returns a token.

// secretFolder is how a plugin block names a file in it.
const secretFolder = "secrets/"

var (
	msgBaseURL = lang.T("http.baseURL can only be an address that starts with http:// or https://, with a host but without a user name, password, ? and #.", "A http.baseURL csak http:// vagy https:// kezdetű cím lehet, hoszttal, de felhasználónév, jelszó, ? és # nélkül.")
	msgToken   = lang.T("http.tokenFile can only have the form secrets/<name>: at most 64 characters, starting with a letter or digit, with only letters without accents, digits, dots, hyphens and underscores. It cannot be a link.", "A http.tokenFile csak secrets/<név> alakú lehet: legfeljebb 64 karakter, betűvel vagy számjeggyel kezdődik, és csak ékezet nélküli betű, számjegy, pont, kötőjel és aláhúzás lehet benne. Link nem lehet.")
	msgTokenCA = lang.T("http.tokenFile cannot be the same file as the certificate (http.caFile) of a plugin of the project; a difference in upper and lower case is not enough either. Give one of them another name.", "A http.tokenFile nem lehet ugyanaz a fájl, mint a projekt egyik pluginjének tanúsítványa (http.caFile), a kis- és nagybetűk eltérése sem elég. Adj más nevet az egyiknek.")
	msgCA      = lang.T("http.caFile can only be an existing PEM certificate in the project's secrets folder, in the form secrets/<name>.", "A http.caFile csak a projekt secrets mappájában lévő, létező PEM tanúsítvány lehet, secrets/<név> alakban.")
)

var (
	errTokenText   = errors.New(lang.T("the token is empty, longer than 8 KB, or has a space, an accented letter or another character that cannot be used", "a token üres, hosszabb 8 KB-nál, vagy szóköz, ékezetes betű vagy más nem használható karakter van benne"))
	errCAText      = errors.New(lang.T("this is not a PEM certificate, or it is too large", "ez nem PEM tanúsítvány, vagy túl nagy"))
	errSecretStore = &loadError{lang.T("the token cannot be saved", "a token nem menthető"), ErrStorage}
	errSecretGone  = &loadError{lang.T("the token cannot be deleted", "a token nem törölhető"), ErrStorage}
	errTokenIsCA   = errors.New(lang.T("this file is a certificate (caFile), so it cannot be overwritten or deleted as a token; give another name in the field http.tokenFile", "ez a fájl tanúsítvány (caFile), ezért tokenként nem írható felül és nem törölhető; adj meg más nevet a http.tokenFile mezőben"))
	errSecretUse   = errors.New(lang.T("mcplogview.json is invalid, so it cannot be told whether the file is a certificate", "a mcplogview.json hibás, ezért nem állapítható meg, hogy a fájl tanúsítvány-e"))
	errSecretDir   = &loadError{lang.T("the project's secrets folder cannot be used", "a projekt secrets mappája nem használható"), ErrStorage}
	// ErrNoToken means that there is no token to remove.
	ErrNoToken = errors.New(lang.T("no token is set", "nincs beállítva token"))
)

// secretName returns the name of the file that a plugin block names.
func secretName(file string) (string, bool) {
	name, ok := strings.CutPrefix(file, secretFolder)
	return name, ok && ValidKeyName(name)
}

// checkHTTP applies the rules to the http block of a plugin. The token may be
// missing, as it can only be set once the plugin is there.
func (p Paths) checkHTTP(h config.PluginHTTP) (*config.PluginHTTP, error) {
	if _, err := h.Base(); err != nil {
		return nil, errors.New(msgBaseURL)
	}
	root, err := p.realRoot()
	if err != nil {
		return nil, errors.New(msgToken)
	}
	real := Paths{Root: root}
	out := &config.PluginHTTP{BaseURL: h.BaseURL, Folder: real.Secrets(), HideAddress: true} // readers see the errors, as for ssh
	var ok bool
	if h.TokenFile != "" {
		if out.TokenFile, ok = secretName(h.TokenFile); !ok {
			return nil, errors.New(msgToken)
		}
		if _, err := real.token(out.TokenFile); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, errors.New(msgToken)
		}
	}
	if h.CAFile != "" {
		if out.CAFile, ok = secretName(h.CAFile); !ok {
			return nil, errors.New(msgCA)
		}
		dir, err := real.openSecrets(false)
		if err != nil {
			return nil, errors.New(msgCA)
		}
		defer dir.Close()
		if data, err := readPlain(dir, out.CAFile, maxConfigFile); err != nil || plugin.CheckHTTPCA(data) != nil {
			return nil, errors.New(msgCA)
		}
	}
	return out, nil
}

// openSecrets opens the folder and not what a link leads to. p.Root must be
// resolved. A missing one is fs.ErrNotExist.
func (p Paths) openSecrets(create bool) (*os.Root, error) {
	root, err := os.OpenRoot(p.Root)
	if err != nil {
		return nil, storageError(errProject, err)
	}
	defer root.Close()
	dir, err := openDir(root, filepath.Base(p.Secrets()), create)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, storageError(errSecretDir, err)
	}
	return dir, err
}

// token looks at the file of a token without reading it.
func (p Paths) token(name string) (fs.FileInfo, error) {
	dir, err := p.openSecrets(false)
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	st, err := dir.Lstat(name)
	if err == nil && !st.Mode().IsRegular() {
		err = storageError(errSecretDir, errFileUnusable)
	}
	return st, err
}

// TokenFile returns the name of the token in the block, also of a refused one.
// ok is false when it has none that could be set.
func (e PluginEntry) TokenFile() (name string, ok bool) {
	if !e.Ref.Allows(config.CapHTTP) || e.Ref.HTTP == nil {
		return "", false
	}
	return secretName(e.Ref.HTTP.TokenFile)
}

// namesCA reports whether the block has the file as its caFile, in effect or
// not. The case does not count, as it may not for the file system.
func namesCA(r config.PluginRef, name string) bool {
	return r.HTTP != nil && strings.EqualFold(r.HTTP.CAFile, secretFolder+name)
}

// CheckSecretUse refuses a block whose token would be the certificate of a
// plugin, or the other way round: a new token would replace the certificate,
// and a plugin send it. rest are the other blocks of the project.
func CheckSecretUse(r config.PluginRef, rest []PluginEntry) error {
	name, has := PluginEntry{Ref: r}.TokenFile()
	if has && namesCA(r, name) {
		return errors.New(msgTokenCA)
	}
	for _, e := range rest {
		other, ok := e.TokenFile()
		if has && namesCA(e.Ref, name) || ok && namesCA(r, other) {
			return errors.New(msgTokenCA)
		}
	}
	return nil
}

// checkNoCA keeps certificates from being handled as tokens. The caller holds
// the project's lock; p.Root and dir are resolved.
func (p Paths) checkNoCA(dir *os.Root, name string) error {
	raw, _, err := readConfig(p)
	var file struct {
		Plugins []json.RawMessage `json:"plugins"`
	}
	if err != nil || json.Unmarshal(raw, &file) != nil {
		return errSecretUse
	}
	for _, item := range file.Plugins {
		if r, err := decode[config.PluginRef](item); err == nil && namesCA(r, name) {
			return errTokenIsCA
		}
	}
	// Also one that only a damaged block names.
	if data, err := readPlain(dir, name, maxConfigFile); err == nil && plugin.CheckHTTPCA(data) == nil {
		return errTokenIsCA
	}
	return nil
}

// TokenSince tells when the token was set; a zero time means that there is none.
func TokenSince(p Paths, name string) (time.Time, error) {
	if !ValidKeyName(name) {
		return time.Time{}, errors.New(msgToken)
	}
	p, unlock, err := p.lock()
	if err != nil {
		return time.Time{}, err
	}
	defer unlock()
	st, err := p.token(name)
	if errors.Is(err, fs.ErrNotExist) {
		return time.Time{}, nil
	}
	if err != nil {
		return time.Time{}, storageError(errSecretDir, err)
	}
	return st.ModTime(), nil
}

// SetToken stores a token, in place of an earlier one of the name. The errors
// never quote it.
func SetToken(p Paths, name string, data []byte) error {
	token, err := plugin.HTTPToken(data)
	if err != nil {
		return errTokenText
	}
	return setSecret(p, name, []byte(token+"\n"), Paths.checkNoCA)
}

// SetCA stores a certificate for the caFile of a plugin.
func SetCA(p Paths, name string, data []byte) error {
	if plugin.CheckHTTPCA(data) != nil {
		return errCAText
	}
	return setSecret(p, name, data, nil)
}

func setSecret(p Paths, name string, data []byte, check func(p Paths, dir *os.Root, name string) error) error {
	if !ValidKeyName(name) {
		return errors.New(msgToken)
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
	if check != nil {
		if err := check(p, dir, name); err != nil {
			return err
		}
	}
	if err := replaceFile(dir, name, data); err != nil {
		return storageError(errSecretStore, err)
	}
	return nil
}

// DeleteToken removes a token; the plugin's requests fail from then on.
func DeleteToken(p Paths, name string) error {
	if !ValidKeyName(name) {
		return errors.New(msgToken)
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
	st, err := dir.Lstat(name)
	if errors.Is(err, fs.ErrNotExist) {
		return ErrNoToken
	}
	if err != nil || st.IsDir() {
		return storageError(errSecretGone, errors.Join(err, errFileUnusable))
	}
	if err := p.checkNoCA(dir, name); err != nil {
		return err
	}
	if err := dir.Remove(name); err != nil {
		return storageError(errSecretGone, err)
	}
	return nil
}
