package project

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"

	"golang.org/x/crypto/ssh"

	"github.com/skromesch/mcplogview-go/internal/hub/lang"
)

// KeyInfo describes a file in ssh/keys. It never holds private data.
type KeyInfo struct {
	Name        string
	Type        string // such as "ssh-ed25519"; "" for a file ssh cannot use
	Fingerprint string // "SHA256:..."
	PublicKey   string // as in authorized_keys, without a comment
	// UsedBy has the ids of the sources, then the names of the plugins whose
	// identityFile is this file, also disabled and refused ones. It is empty
	// while mcplogview.json cannot be parsed.
	UsedBy []string
}

const (
	maxKeyFile = 64 << 10
	maxKeyName = 64
	minRSABits = 1024 // ssh refuses shorter keys
)

var keyName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

// ErrKeyInUse means that a source or plugin refers to the key.
var ErrKeyInUse = errors.New(lang.T("a source or plugin uses the key, so it cannot be deleted", "a kulcsot egy forrás vagy plugin használja, ezért nem törölhető"))

// ErrStorage is behind the errors that are the server's and not the caller's
// doing: a folder or file of the project cannot be used.
var ErrStorage = errors.New("the project's folder cannot be used")

var (
	errKeyName      = errors.New(lang.T("the name of a key has at most 64 characters, starts with a letter or digit, and can only have letters without accents, digits, dots, hyphens and underscores", "a kulcs neve legfeljebb 64 karakter, betűvel vagy számjeggyel kezdődik, és csak ékezet nélküli betű, számjegy, pont, kötőjel és aláhúzás lehet benne"))
	errKeyExists    = errors.New(lang.T("there is already a key with this name", "már van ilyen nevű kulcs"))
	errKeyMissing   = errors.New(lang.T("there is no key with this name", "nincs ilyen nevű kulcs"))
	errKeyEncrypted = errors.New(lang.T("a key with a passphrase cannot be used", "jelszavas kulcs nem használható"))
	errKeyInvalid   = errors.New(lang.T("this is not a usable private SSH key", "ez nem használható privát SSH kulcs"))
	errKeySize      = errors.New(lang.T("a key can have at most 64 KB", "a kulcs legfeljebb 64 KB lehet"))
	errKeyStore     = &loadError{lang.T("the key cannot be saved", "a kulcs nem menthető"), ErrStorage}
	errKeyDelete    = &loadError{lang.T("the key cannot be deleted", "a kulcs nem törölhető"), ErrStorage}
	errSSHDir       = &loadError{lang.T("the project's ssh folder cannot be used", "a projekt ssh mappája nem használható"), ErrStorage}
	errKeyUse       = errors.New(lang.T("mcplogview.json is invalid, so it cannot be told whether the key is in use", "a mcplogview.json hibás, ezért nem állapítható meg, hogy a kulcs használatban van-e"))
)

// Keys lists the files in ssh/keys by name. A file that is not a usable key,
// and a link, which is never followed, has an empty Type. Folders and names
// starting with a dot are left out.
func Keys(p Paths) ([]KeyInfo, error) {
	p, unlock, err := p.lock()
	if err != nil {
		return nil, err
	}
	defer unlock()
	dir, err := p.openSSH(false, "keys")
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	entries, err := fs.ReadDir(dir.FS(), ".") // sorted by name
	if err != nil {
		return nil, storageError(errSSHDir, err)
	}
	refs, _ := p.keyRefs()
	var out []KeyInfo
	for _, ent := range entries {
		name := ent.Name()
		if ent.IsDir() || strings.HasPrefix(name, ".") {
			continue
		}
		var k KeyInfo
		if text, err := readKey(dir, name); err == nil {
			if pub, err := publicKey(text); err == nil {
				k = keyInfo(pub)
			}
		}
		k.Name, k.UsedBy = name, p.usedBy(refs, name)
		out = append(out, k)
	}
	return out, nil
}

// AddKey stores a private key under a name that is not taken. Only line ends
// and surrounding white space are normalized.
func AddKey(p Paths, name string, pem []byte) (KeyInfo, error) {
	if !ValidKeyName(name) {
		return KeyInfo{}, errKeyName
	}
	if len(pem) > maxKeyFile {
		return KeyInfo{}, errKeySize
	}
	text := normalizeKey(pem)
	pub, err := publicKey(text)
	if err != nil {
		return KeyInfo{}, err
	}
	p, unlock, err := p.lock()
	if err != nil {
		return KeyInfo{}, err
	}
	defer unlock()
	dir, err := p.openSSH(true, "keys")
	if err != nil {
		return KeyInfo{}, err
	}
	defer dir.Close()
	if err := createFile(dir, name, text); errors.Is(err, fs.ErrExist) {
		return KeyInfo{}, errKeyExists
	} else if err != nil {
		return KeyInfo{}, storageError(errKeyStore, err)
	}
	k := keyInfo(pub)
	// The config may already name a file that did not exist until now.
	refs, _ := p.keyRefs()
	k.Name, k.UsedBy = name, p.usedBy(refs, name)
	return k, nil
}

// GenerateKey stores a new ed25519 key.
func GenerateKey(p Paths, name string) (KeyInfo, error) {
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return KeyInfo{}, storageError(errKeyStore, err)
	}
	block, err := ssh.MarshalPrivateKey(priv, "")
	if err != nil {
		return KeyInfo{}, storageError(errKeyStore, err)
	}
	return AddKey(p, name, pem.EncodeToMemory(block))
}

// DeleteKey removes a key that no source or plugin refers to. It refuses when
// the config file cannot be parsed, because then use cannot be ruled out.
func DeleteKey(p Paths, name string) error {
	if !ValidKeyName(name) {
		return errKeyName
	}
	p, unlock, err := p.lock()
	if err != nil {
		return err
	}
	defer unlock()
	dir, err := p.openSSH(false, "keys")
	if errors.Is(err, fs.ErrNotExist) {
		return errKeyMissing
	}
	if err != nil {
		return err
	}
	defer dir.Close()
	if st, err := dir.Lstat(name); err != nil || st.IsDir() {
		return errKeyMissing
	}
	refs, err := p.keyRefs()
	if err != nil {
		return errKeyUse
	}
	if len(p.usedBy(refs, name)) > 0 {
		return ErrKeyInUse
	}
	if err := dir.Remove(name); err != nil {
		return storageError(errKeyDelete, err)
	}
	return nil
}

// ValidKeyName reports whether AddKey takes the name.
func ValidKeyName(name string) bool { return len(name) <= maxKeyName && keyName.MatchString(name) }

// normalizeKey removes white space around the text and at line ends, where
// ssh is stricter than the Go parser, and ends the text with a newline.
func normalizeKey(text []byte) []byte {
	lines := bytes.Split(bytes.TrimSpace(text), []byte("\n"))
	for i, l := range lines {
		lines[i] = bytes.TrimRight(l, " \t\r")
	}
	return append(bytes.Join(lines, []byte("\n")), '\n')
}

// publicKey returns the public half of a private key that ssh can use without
// a passphrase. The errors do not pass on the parser's, which may quote input.
func publicKey(text []byte) (ssh.PublicKey, error) {
	block, rest := pem.Decode(text)
	if block == nil || len(bytes.TrimSpace(rest)) > 0 {
		return nil, errKeyInvalid
	}
	// pem.Decode skips other text and malformed blocks; ssh does not, and they
	// must not be stored unseen.
	first, _, _ := bytes.Cut(text, []byte("\n"))
	if string(bytes.TrimSuffix(first, []byte("\r"))) != "-----BEGIN "+block.Type+"-----" ||
		bytes.Count(text, []byte("-----BEGIN")) != 1 {
		return nil, errKeyInvalid
	}
	if block.Type == "ENCRYPTED PRIVATE KEY" {
		return nil, errKeyEncrypted
	}
	raw, err := ssh.ParseRawPrivateKey(text)
	if missing := (*ssh.PassphraseMissingError)(nil); errors.As(err, &missing) {
		return nil, errKeyEncrypted
	}
	if err != nil {
		return nil, errKeyInvalid
	}
	if k, ok := raw.(*rsa.PrivateKey); ok && k.N.BitLen() < minRSABits {
		return nil, errKeyInvalid
	}
	signer, err := ssh.NewSignerFromKey(raw)
	if err != nil || !plainKeyType(signer.PublicKey().Type()) {
		return nil, errKeyInvalid
	}
	// Not every ssh can load ed25519 from PKCS#8.
	if signer.PublicKey().Type() == ssh.KeyAlgoED25519 && block.Type != "OPENSSH PRIVATE KEY" {
		return nil, errKeyInvalid
	}
	return signer.PublicKey(), nil
}

// plainKeyType accepts the key types a current ssh uses without extra options.
func plainKeyType(t string) bool {
	switch t {
	case ssh.KeyAlgoED25519, ssh.KeyAlgoECDSA256, ssh.KeyAlgoECDSA384, ssh.KeyAlgoECDSA521, ssh.KeyAlgoRSA:
		return true
	}
	return false
}

func keyInfo(pub ssh.PublicKey) KeyInfo {
	return KeyInfo{
		Type:        pub.Type(),
		Fingerprint: ssh.FingerprintSHA256(pub),
		PublicKey:   strings.TrimSpace(string(ssh.MarshalAuthorizedKey(pub))),
	}
}

func readKey(dir *os.Root, name string) ([]byte, error) {
	if st, err := dir.Lstat(name); err != nil || !st.Mode().IsRegular() || st.Size() > maxKeyFile {
		return nil, errKeyInvalid
	}
	f, err := dir.Open(name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(io.LimitReader(f, maxKeyFile))
}

// openSSH opens the project's ssh folder, or the named one in it, refusing
// links: what is read or written through the result stays in that folder.
// With create, missing folders are made and existing ones are restricted to
// the owner. p.Root must be resolved.
func (p Paths) openSSH(create bool, sub ...string) (*os.Root, error) {
	dir, err := os.OpenRoot(p.Root)
	if err != nil {
		return nil, storageError(errProject, err)
	}
	for _, name := range append([]string{"ssh"}, sub...) {
		next, err := openDir(dir, name, create)
		dir.Close()
		if errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
		if err != nil {
			return nil, storageError(errSSHDir, err)
		}
		dir = next
	}
	return dir, nil
}

// openDir opens the folder name of parent, and not what a link leads to. Its
// errors are for the log only, except for fs.ErrNotExist.
func openDir(parent *os.Root, name string, create bool) (*os.Root, error) {
	if create {
		if err := parent.Mkdir(name, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
			return nil, err
		}
	}
	st, err := parent.Lstat(name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, fs.ErrNotExist
	}
	if err != nil {
		return nil, err
	}
	if !st.IsDir() {
		return nil, fmt.Errorf("%s is not a directory", name)
	}
	dir, err := parent.OpenRoot(name)
	if err != nil {
		return nil, err
	}
	// The folder may have been swapped for a link in between.
	if now, err := dir.Stat("."); err != nil || !os.SameFile(st, now) {
		dir.Close()
		return nil, errors.Join(err, fmt.Errorf("%s was replaced", name))
	}
	if create && st.Mode().Perm() != 0o700 && runtime.GOOS != "windows" {
		if err := dir.Chmod(".", 0o700); err != nil {
			dir.Close()
			return nil, err
		}
	}
	return dir, nil
}

// createFile writes a new file for the owner only. It fails with fs.ErrExist
// when the name is taken, also by a link, and leaves nothing half-written.
func createFile(dir *os.Root, name string, data []byte) error {
	f, err := dir.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	err = errors.Join(err, f.Sync(), f.Close())
	if err != nil {
		_ = dir.Remove(name)
	}
	return err
}

// keyRef is one identityFile in the config file.
type keyRef struct{ owner, file string }

// keyRefs collects every identityFile of the sources and plugins, whether or
// not the entry is enabled, valid or allowed.
func (p Paths) keyRefs() ([]keyRef, error) {
	raw, err := os.ReadFile(p.Config())
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var file struct {
		Sources []json.RawMessage `json:"sources"`
		Plugins []json.RawMessage `json:"plugins"`
	}
	if err := json.Unmarshal(raw, &file); err != nil {
		return nil, err
	}
	if !isObject(raw) {
		return nil, errKeyUse
	}
	var refs []keyRef
	add := func(items []json.RawMessage, idKey string, path ...string) {
		for _, item := range items {
			owner := showID(entryKey(item, idKey))
			if owner == "" {
				owner = lang.T("(unnamed)", "(névtelen)")
			}
			for _, v := range valuesAt(item, path...) {
				var name string
				if json.Unmarshal(v, &name) == nil && name != "" {
					refs = append(refs, keyRef{owner, name})
				}
			}
		}
	}
	add(file.Sources, "id", "identityFile")
	add(file.Plugins, "name", "ssh", "identityFile")
	return refs, nil
}

// valuesAt returns all values at a path of object keys. Unlike decoding into a
// struct it also sees each value of a repeated key.
func valuesAt(raw json.RawMessage, path ...string) []json.RawMessage {
	if len(path) == 0 {
		return []json.RawMessage{raw}
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return nil
	}
	var out []json.RawMessage
	for dec.More() {
		t, err := dec.Token()
		if err != nil {
			break
		}
		var v json.RawMessage
		if dec.Decode(&v) != nil {
			break
		}
		if key, _ := t.(string); strings.EqualFold(key, path[0]) {
			out = append(out, valuesAt(v, path[1:]...)...)
		}
	}
	return out
}

// usedBy returns the owners of the refs that lead to the key. Files are
// compared, not names: the config may spell the path in any way, use a link or
// rely on a file system that ignores case.
func (p Paths) usedBy(refs []keyRef, name string) []string {
	file := filepath.Join(p.Keys(), name)
	same := func(stat func(string) (fs.FileInfo, error), path string) bool {
		a, errA := stat(file)
		b, errB := stat(path)
		return errA == nil && errB == nil && os.SameFile(a, b)
	}
	var out []string
	for _, r := range refs {
		path, err := p.abs(r.file)
		if err != nil || slices.Contains(out, r.owner) {
			continue
		}
		if same(os.Stat, path) || same(os.Lstat, path) {
			out = append(out, r.owner)
		}
	}
	return out
}
