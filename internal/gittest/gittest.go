// Package gittest is a git server over https for tests and deploy/hub/smoke.sh.
// It runs git's own http-backend and can ask for a user and password.
package gittest

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/http/cgi"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// Handler serves the bare repositories in the folder root. With a token it
// answers 401 to everybody who does not send it with the user. The error tells
// that git or its http-backend is not installed.
func Handler(root, user, token string) (http.Handler, error) {
	out, err := exec.Command("git", "--exec-path").Output()
	if err != nil {
		return nil, err
	}
	backend := filepath.Join(strings.TrimSpace(string(out)), "git-http-backend")
	if _, err := exec.LookPath(backend); err != nil {
		return nil, err
	}
	serve := &cgi.Handler{Path: backend, Env: []string{"GIT_PROJECT_ROOT=" + root, "GIT_HTTP_EXPORT_ALL=1", "GIT_CONFIG_GLOBAL=" + os.DevNull, "GIT_CONFIG_NOSYSTEM=1"}}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if u, p, _ := r.BasicAuth(); token != "" && (u != user || p != token) {
			w.Header().Set("WWW-Authenticate", `Basic realm="test"`)
			http.Error(w, "HTTP Basic: Access denied", http.StatusUnauthorized)
			return
		}
		serve.ServeHTTP(w, r)
	}), nil
}

// Git runs git in dir without the configuration of the user.
func Git(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0",
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("git %s: %w: %s", args[0], err, out)
	}
	return strings.TrimSpace(string(out)), nil
}

// Commit adds a commit with the files to the branch main of the bare repository
// root/name, which it makes if needed, and returns its id. A file whose text
// begins with "-> " is a link to the rest.
func Commit(root, name string, files map[string]string) (id string, err error) {
	bare := filepath.Join(root, name)
	work, err := os.MkdirTemp("", "gittest")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(work)
	run := func(dir string, args ...string) {
		if err == nil {
			_, err = Git(dir, args...)
		}
	}
	_, missing := os.Stat(bare)
	if missing != nil {
		run(root, "init", "-q", "--bare", "-b", "main", bare)
	}
	run(work, "init", "-q", "-b", "main")
	run(work, "remote", "add", "origin", bare)
	if missing == nil {
		run(work, "pull", "-q", "origin", "main")
	}
	for file, text := range files {
		path := filepath.Join(work, filepath.FromSlash(file))
		err = errors.Join(err, os.MkdirAll(filepath.Dir(path), 0o755))
		if to, link := strings.CutPrefix(text, "-> "); link {
			err = errors.Join(err, os.Symlink(to, path))
		} else {
			err = errors.Join(err, os.WriteFile(path, []byte(text), 0o644))
		}
	}
	run(work, "add", "-A")
	run(work, "commit", "-q", "--allow-empty", "-m", "c")
	run(work, "push", "-q", "origin", "main")
	if err != nil {
		return "", err
	}
	return Git(work, "rev-parse", "HEAD")
}

// Certificate makes a certificate for the host that is its own authority, and
// returns it as PEM, too.
func Certificate(host string) (cert tls.Certificate, ca []byte, err error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return cert, nil, err
	}
	t := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "gittest"}, DNSNames: []string{host},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour), IsCA: true, BasicConstraintsValid: true,
		KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	der, err := x509.CreateCertificate(rand.Reader, t, t, key.Public(), key)
	if err != nil {
		return cert, nil, err
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), nil
}
