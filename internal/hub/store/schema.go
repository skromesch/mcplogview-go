package store

import (
	"context"
	"database/sql"
	"fmt"
)

// migrations are the steps from each version of the schema to the next one: the
// first makes version 1 of an empty database. Never change a released one.
var migrations = []string{schemaV1, schemaV2}

var schemaVersion = len(migrations)

// Rows of the audit log from projects.audit_from on belong to the project, the
// earlier ones to another project that had its id. AUTOINCREMENT keeps the ids
// growing also after all rows were purged.
const schemaV2 = `
ALTER TABLE projects ADD COLUMN audit_from INTEGER NOT NULL DEFAULT 0;
UPDATE projects SET audit_from = coalesce((SELECT max(a.id) FROM audit a
	WHERE a.project = projects.id AND a.token = '' AND a.action IN ('project create', 'project delete')), 0);
ALTER TABLE audit RENAME TO audit_v1;
DROP INDEX audit_project;
DROP INDEX audit_time;
CREATE TABLE audit (  -- no foreign keys: rows outlive users and projects
	id      INTEGER PRIMARY KEY AUTOINCREMENT,
	time    INTEGER NOT NULL,
	user    TEXT NOT NULL DEFAULT '',
	token   TEXT NOT NULL DEFAULT '',
	project TEXT NOT NULL DEFAULT '',
	action  TEXT NOT NULL DEFAULT '',
	source  TEXT NOT NULL DEFAULT '',
	args    TEXT NOT NULL DEFAULT '',
	result  TEXT NOT NULL DEFAULT ''
);
INSERT INTO audit SELECT id, time, user, token, project, action, source, args, result FROM audit_v1;
DROP TABLE audit_v1;
CREATE INDEX audit_project ON audit(project, id);
CREATE INDEX audit_time ON audit(time);
`

const schemaV1 = `
CREATE TABLE users (
	id           TEXT PRIMARY KEY,
	provider     TEXT NOT NULL,
	issuer       TEXT NOT NULL,
	subject      TEXT NOT NULL,
	email        TEXT NOT NULL,
	name         TEXT NOT NULL,
	email_usable INTEGER NOT NULL,
	groups       TEXT NOT NULL,  -- JSON array
	last_login   INTEGER NOT NULL,
	disabled     INTEGER NOT NULL DEFAULT 0,
	sysadmin     INTEGER NOT NULL DEFAULT 0,
	verifier     TEXT NOT NULL DEFAULT '',  -- bcrypt of the local admin's password, else empty
	UNIQUE (provider, issuer, subject)
);
CREATE TABLE sessions (
	id_hash TEXT PRIMARY KEY,   -- SHA-256 of the session id
	user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	csrf    TEXT NOT NULL,
	expires INTEGER NOT NULL
);
CREATE INDEX sessions_user ON sessions(user_id);
CREATE TABLE tokens (
	id        INTEGER PRIMARY KEY AUTOINCREMENT,
	user_id   TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	name      TEXT NOT NULL,
	hash      TEXT NOT NULL UNIQUE,  -- SHA-256 of the secret
	created   INTEGER NOT NULL,
	expires   INTEGER NOT NULL,
	last_used INTEGER NOT NULL DEFAULT 0,
	revoked   INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX tokens_user ON tokens(user_id);
CREATE TABLE groups (
	id   TEXT PRIMARY KEY,
	name TEXT NOT NULL
);
CREATE TABLE projects (
	id       TEXT PRIMARY KEY,
	group_id TEXT NOT NULL REFERENCES groups(id),
	name     TEXT NOT NULL
);
CREATE INDEX projects_group ON projects(group_id);
CREATE TABLE members (  -- scope_id points at groups or projects, so no foreign key
	id         INTEGER PRIMARY KEY AUTOINCREMENT,
	scope_kind TEXT NOT NULL,
	scope_id   TEXT NOT NULL,
	kind       TEXT NOT NULL,
	provider   TEXT NOT NULL,
	value      TEXT NOT NULL,
	role       TEXT NOT NULL,
	UNIQUE (scope_kind, scope_id, kind, provider, value, role)
);
CREATE TABLE grants (
	project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
	kind       TEXT NOT NULL,  -- root | container
	pos        INTEGER NOT NULL,
	value      TEXT NOT NULL,
	PRIMARY KEY (project_id, kind, value)
);
CREATE TABLE audit (  -- no foreign keys: rows outlive users and projects
	id      INTEGER PRIMARY KEY,
	time    INTEGER NOT NULL,
	user    TEXT NOT NULL DEFAULT '',
	token   TEXT NOT NULL DEFAULT '',
	project TEXT NOT NULL DEFAULT '',
	action  TEXT NOT NULL DEFAULT '',
	source  TEXT NOT NULL DEFAULT '',
	args    TEXT NOT NULL DEFAULT '',
	result  TEXT NOT NULL DEFAULT ''
);
CREATE INDEX audit_project ON audit(project, id);
CREATE INDEX audit_time ON audit(time);
`

func (s *Store) migrate() error {
	return s.update(func(c *sql.Conn) error {
		var v int
		if err := c.QueryRowContext(context.Background(), "PRAGMA user_version").Scan(&v); err != nil {
			return err
		}
		if v > schemaVersion {
			return fmt.Errorf("database schema version %d is newer than this program supports (version %d)", v, schemaVersion)
		}
		if v == schemaVersion {
			return nil
		}
		for _, step := range migrations[v:] {
			if _, err := c.ExecContext(context.Background(), step); err != nil {
				return err
			}
		}
		_, err := c.ExecContext(context.Background(), fmt.Sprintf("PRAGMA user_version = %d", schemaVersion))
		return err
	})
}
