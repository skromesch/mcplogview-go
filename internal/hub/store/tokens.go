package store

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"time"
)

// Token describes an access token; the secret is shown once at creation.
type Token struct {
	ID                         int64
	UserID, Name               string
	Created, Expires, LastUsed time.Time
	Revoked                    bool
}

const (
	tokenPrefix   = "mlv_"
	touchInterval = time.Minute
)

var tokenFormat = regexp.MustCompile(tokenPrefix + `[A-Za-z0-9_-]{43}`)

// HasToken reports whether a text has something in it that looks like a token,
// valid or not.
func HasToken(text []byte) bool {
	return bytes.Contains(text, []byte(tokenPrefix)) && tokenFormat.Match(text)
}

// CreateToken makes a token valid for 30, 90, 180 or 365 days.
func (s *Store) CreateToken(userID, name string, days int) (secret string, t Token, err error) {
	switch days {
	case 30, 90, 180, 365:
	default:
		return "", Token{}, fmt.Errorf("token lifetime %d days: use 30, 90, 180 or 365", days)
	}
	if name, err = checkName(name); err != nil {
		return "", Token{}, err
	}
	raw, err := randomSecret()
	if err != nil {
		return "", Token{}, err
	}
	secret = tokenPrefix + raw
	now := s.now().UTC()
	t = Token{UserID: userID, Name: name, Created: now.Truncate(time.Second), Expires: now.Truncate(time.Second).Add(time.Duration(days) * 24 * time.Hour)}
	err = s.update(func(c *sql.Conn) error {
		u, err := getUser(c, userID)
		if err != nil {
			return err
		}
		if u.Disabled {
			return ErrNotFound
		}
		res, err := c.ExecContext(context.Background(), "INSERT INTO tokens(user_id, name, hash, created, expires) VALUES(?,?,?,?,?)",
			userID, name, hashSecret(secret), t.Created.Unix(), t.Expires.Unix())
		if err != nil {
			return err
		}
		t.ID, err = res.LastInsertId()
		return err
	})
	if err != nil {
		return "", Token{}, err
	}
	return secret, t, nil
}

// TokenUser returns the owner of a valid token. Every invalid token (unknown,
// revoked, expired, owner disabled or idle for over 30 days, local admin not
// configured) gives ErrNotFound; a database failure gives another error.
func (s *Store) TokenUser(secret string) (User, Token, error) {
	var (
		t       Token
		created int64
		expires int64
		used    int64
		revoked bool
		now     = s.unix()
	)
	u, err := scanUser(s.db.QueryRow("SELECT "+userCols+", k.id, k.name, k.created, k.expires, k.last_used, k.revoked "+
		"FROM tokens k JOIN users u ON u.id = k.user_id WHERE k.hash = ?", hashSecret(secret)),
		&t.ID, &t.Name, &created, &expires, &used, &revoked)
	if errors.Is(err, sql.ErrNoRows) {
		return User{}, Token{}, ErrNotFound
	}
	if err != nil {
		return User{}, Token{}, fmt.Errorf("token lookup: %w", err)
	}
	t.UserID, t.Created, t.Expires, t.LastUsed, t.Revoked = u.ID, fromUnix(created), fromUnix(expires), fromUnix(used), revoked
	idle := u.ID != LocalAdminID && now > u.LastLogin.Add(idleLimit).Unix()
	if revoked || u.Disabled || now > expires || idle {
		return User{}, Token{}, ErrNotFound
	}
	if used <= now-int64(touchInterval/time.Second) {
		// Best effort: a failed write must not turn a valid token away.
		if _, err := s.db.Exec("UPDATE tokens SET last_used = ? WHERE id = ? AND last_used <= ?", now, t.ID, now-int64(touchInterval/time.Second)); err == nil {
			t.LastUsed = fromUnix(now)
		}
	}
	return u, t, nil
}

// Tokens lists the tokens of a user, oldest first.
func (s *Store) Tokens(userID string) ([]Token, error) {
	rows, err := s.db.Query("SELECT id, user_id, name, created, expires, last_used, revoked FROM tokens WHERE user_id = ? ORDER BY id", userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Token
	for rows.Next() {
		var t Token
		var c, e, l int64
		if err := rows.Scan(&t.ID, &t.UserID, &t.Name, &c, &e, &l, &t.Revoked); err != nil {
			return nil, err
		}
		t.Created, t.Expires, t.LastUsed = fromUnix(c), fromUnix(e), fromUnix(l)
		out = append(out, t)
	}
	return out, rows.Err()
}

// RevokeToken revokes a token. Unless any is set only a token of byUser is
// found; otherwise the answer is ErrNotFound.
func (s *Store) RevokeToken(id int64, byUser string, any bool) error {
	res, err := s.db.Exec("UPDATE tokens SET revoked = 1 WHERE id = ? AND (? OR user_id = ?)", id, any, byUser)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		return ErrNotFound
	}
	return nil
}
