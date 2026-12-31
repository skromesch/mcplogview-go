package store

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"golang.org/x/crypto/bcrypt"

	"github.com/skromesch/mcplogview-go/internal/hub/access"
)

const (
	sessionLife = 12 * time.Hour
	idleLimit   = 30 * 24 * time.Hour
)

// User is a person who signed in, or the local admin.
type User struct {
	ID, Provider, Issuer, Subject, Email, Name string
	// EmailUsable is true only when the provider vouches for Email.
	EmailUsable bool
	Groups      []string
	LastLogin   time.Time
	Disabled    bool
	SysAdmin    bool
}

// Principal is the user as the access rules see them.
func (u User) Principal() access.Principal {
	return access.Principal{UserID: u.ID, Name: u.Name, Provider: u.Provider, Email: u.Email,
		EmailUsable: u.EmailUsable, Groups: u.Groups, SysAdmin: u.SysAdmin}
}

const userCols = "u.id, u.provider, u.issuer, u.subject, u.email, u.name, u.email_usable, u.groups, u.last_login, u.disabled, u.sysadmin"

type scanner interface{ Scan(dest ...any) error }

func scanUser(r scanner, extra ...any) (User, error) {
	var (
		u              User
		groups         string
		usable, dis, a bool
		last           int64
	)
	dest := append([]any{&u.ID, &u.Provider, &u.Issuer, &u.Subject, &u.Email, &u.Name, &usable, &groups, &last, &dis, &a}, extra...)
	if err := r.Scan(dest...); err != nil {
		return User{}, err
	}
	u.EmailUsable, u.Disabled, u.SysAdmin, u.LastLogin = usable, dis, a, fromUnix(last)
	if err := json.Unmarshal([]byte(groups), &u.Groups); err != nil {
		return User{}, fmt.Errorf("stored groups of user %s: %w", u.ID, err)
	}
	return u, nil
}

// userID derives the id of an OIDC user from provider, issuer and subject
// without ambiguity (length-prefixed) and without the email.
func userID(provider, issuer, subject string) string {
	h := sha256.Sum256([]byte(fmt.Sprintf("%d:%s%d:%s%d:%s", len(provider), provider, len(issuer), issuer, len(subject), subject)))
	return "oidc:" + hex.EncodeToString(h[:16])
}

func randomSecret() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

func hashSecret(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

func getUser(c *sql.Conn, id string) (User, error) {
	u, err := scanUser(c.QueryRowContext(context.Background(), "SELECT "+userCols+" FROM users u WHERE u.id = ?", id))
	if errors.Is(err, sql.ErrNoRows) {
		return User{}, ErrNotFound
	}
	return u, err
}

// UpsertLogin records a sign-in. The key is provider+issuer+subject;
// Disabled and SysAdmin of an existing user are kept.
func (s *Store) UpsertLogin(u User) (User, error) {
	u.Provider = strings.ToLower(strings.TrimSpace(u.Provider))
	if u.Provider == "" || u.Issuer == "" || u.Subject == "" {
		return User{}, errors.New("provider, issuer and subject are required")
	}
	groups, err := json.Marshal(append([]string{}, u.Groups...))
	if err != nil {
		return User{}, err
	}
	var out User
	err = s.update(func(c *sql.Conn) error {
		ctx := context.Background()
		_, err := c.ExecContext(ctx, `INSERT INTO users(id, provider, issuer, subject, email, name, email_usable, groups, last_login)
			VALUES(?,?,?,?,?,?,?,?,?)
			ON CONFLICT(provider, issuer, subject) DO UPDATE SET email=excluded.email,
				name=excluded.name, email_usable=excluded.email_usable, groups=excluded.groups, last_login=excluded.last_login`,
			userID(u.Provider, u.Issuer, u.Subject), u.Provider, u.Issuer, u.Subject, u.Email, u.Name, u.EmailUsable, string(groups), s.unix())
		if err != nil {
			return err
		}
		out, err = getUser(c, userID(u.Provider, u.Issuer, u.Subject))
		return err
	})
	return out, err
}

// User returns one user.
func (s *Store) User(id string) (User, error) {
	var u User
	err := s.view(func(c *sql.Conn) (err error) { u, err = getUser(c, id); return })
	return u, err
}

// Users returns all users ordered by name.
func (s *Store) Users() ([]User, error) {
	rows, err := s.db.Query("SELECT " + userCols + " FROM users u ORDER BY u.name, u.email, u.id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []User
	for rows.Next() {
		u, err := scanUser(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

// isLastAdmin reports whether no enabled system administrator other than id
// who can sign in (the configured local admin counts) would be left.
func (s *Store) isLastAdmin(c *sql.Conn, id string) (bool, error) {
	rows, err := c.QueryContext(context.Background(),
		"SELECT "+userCols+" FROM users u WHERE u.sysadmin = 1 AND u.disabled = 0 AND u.id <> ?", id)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		u, err := scanUser(rows)
		if err != nil {
			return false, err
		}
		if s.canSignIn == nil || s.canSignIn(u) {
			return false, nil
		}
	}
	return true, rows.Err()
}

// SetDisabled disables or enables a user. Disabling ends the user's sessions
// and makes their tokens invalid; enabling does not bring sessions back.
func (s *Store) SetDisabled(id string, v bool) error {
	return s.update(func(c *sql.Conn) error {
		u, err := getUser(c, id)
		if err != nil {
			return err
		}
		if v && id == LocalAdminID {
			return ErrLocalAdmin
		}
		if v && u.SysAdmin && !u.Disabled {
			if last, err := s.isLastAdmin(c, id); err != nil {
				return err
			} else if last {
				return ErrLastAdmin
			}
		}
		ctx := context.Background()
		if _, err := c.ExecContext(ctx, "UPDATE users SET disabled = ? WHERE id = ?", v, id); err != nil {
			return err
		}
		if v {
			_, err = c.ExecContext(ctx, "DELETE FROM sessions WHERE user_id = ?", id)
		}
		return err
	})
}

// SetSysAdmin grants or removes the system administrator flag.
func (s *Store) SetSysAdmin(id string, v bool) error {
	return s.update(func(c *sql.Conn) error {
		u, err := getUser(c, id)
		if err != nil {
			return err
		}
		if id == LocalAdminID {
			if !v {
				return ErrLocalAdmin
			}
			return nil
		}
		if !v && u.SysAdmin && !u.Disabled {
			if last, err := s.isLastAdmin(c, id); err != nil {
				return err
			} else if last {
				return ErrLastAdmin
			}
		}
		_, err = c.ExecContext(context.Background(), "UPDATE users SET sysadmin = ? WHERE id = ?", v, id)
		return err
	})
}

// SetLocalAdmin adds the local admin, or removes it when password is empty.
// Removing it deletes its sessions and tokens for good, and so does another
// password than at the last call. Only a bcrypt verifier of it is stored.
func (s *Store) SetLocalAdmin(password string) error {
	return s.update(func(c *sql.Conn) error {
		ctx := context.Background()
		if password == "" {
			_, err := c.ExecContext(ctx, "DELETE FROM users WHERE id = ?", LocalAdminID)
			return err
		}
		// issuer and subject stay empty: no sign-in can reach this row.
		if _, err := c.ExecContext(ctx, `INSERT OR IGNORE INTO users(id, provider, issuer, subject, email, name, email_usable, groups, last_login, sysadmin)
			VALUES(?, 'local', '', '', '', 'Local admin', 0, '[]', ?, 1)`, LocalAdminID, s.unix()); err != nil {
			return err
		}
		var verifier string
		if err := c.QueryRowContext(ctx, "SELECT verifier FROM users WHERE id = ?", LocalAdminID).Scan(&verifier); err != nil {
			return err
		}
		// bcrypt reads 72 bytes at most, so it gets a digest of fixed length.
		sum := sha256.Sum256([]byte(password))
		key := []byte(base64.StdEncoding.EncodeToString(sum[:]))
		if bcrypt.CompareHashAndPassword([]byte(verifier), key) == nil {
			return nil
		}
		hash, err := bcrypt.GenerateFromPassword(key, bcrypt.DefaultCost)
		if err != nil {
			return err
		}
		for _, q := range []string{"DELETE FROM sessions WHERE user_id = ?", "DELETE FROM tokens WHERE user_id = ?"} {
			if _, err := c.ExecContext(ctx, q, LocalAdminID); err != nil {
				return err
			}
		}
		_, err = c.ExecContext(ctx, "UPDATE users SET verifier = ? WHERE id = ?", string(hash), LocalAdminID)
		return err
	})
}

// CreateSession starts a session of 12 hours and returns its id and a
// separate CSRF value. Only the hash of the id is stored.
func (s *Store) CreateSession(userID string) (id, csrf string, err error) {
	if id, err = randomSecret(); err != nil {
		return "", "", err
	}
	if csrf, err = randomSecret(); err != nil {
		return "", "", err
	}
	err = s.update(func(c *sql.Conn) error {
		u, err := getUser(c, userID)
		if err != nil {
			return err
		}
		if u.Disabled {
			return ErrNotFound
		}
		ctx := context.Background()
		if _, err := c.ExecContext(ctx, "DELETE FROM sessions WHERE expires < ?", s.unix()); err != nil {
			return err
		}
		_, err = c.ExecContext(ctx, "INSERT INTO sessions(id_hash, user_id, csrf, expires) VALUES(?,?,?,?)",
			hashSecret(id), userID, csrf, s.now().Add(sessionLife).UTC().Unix())
		return err
	})
	if err != nil {
		return "", "", err
	}
	return id, csrf, nil
}

// Session returns the user and CSRF value of a live session. Every invalid
// session gives ErrNotFound; a database failure gives another error.
func (s *Store) Session(id string) (User, string, error) {
	var csrf string
	u, err := scanUser(s.db.QueryRow("SELECT "+userCols+", s.csrf FROM sessions s JOIN users u ON u.id = s.user_id "+
		"WHERE s.id_hash = ? AND s.expires >= ? AND u.disabled = 0", hashSecret(id), s.unix()), &csrf)
	if errors.Is(err, sql.ErrNoRows) {
		return User{}, "", ErrNotFound
	}
	if err != nil {
		return User{}, "", fmt.Errorf("session lookup: %w", err)
	}
	return u, csrf, nil
}

// DeleteSession ends a session. An unknown id is not an error.
func (s *Store) DeleteSession(id string) error {
	_, err := s.db.Exec("DELETE FROM sessions WHERE id_hash = ?", hashSecret(id))
	return err
}
