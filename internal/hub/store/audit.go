package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	// AuditArgsMax is how many bytes of AuditRow.Args are kept, and AuditCut
	// the mark, included in them, where something is missing.
	AuditArgsMax = 4096
	AuditCut     = "…[cut]"

	auditPageMax = 500

	// Actions that begin and end the life of a project.
	ActionProjectCreate = "project create"
	ActionProjectDelete = "project delete"
)

// AuditRow is one entry of the audit log. Secrets must never be put in it.
type AuditRow struct {
	Time                                               time.Time
	User, Token, Project, Action, Source, Args, Result string
}

func cutArgs(s string) string {
	s = strings.ToValidUTF8(s, "\uFFFD")
	if len(s) <= AuditArgsMax {
		return s
	}
	n := AuditArgsMax - len(AuditCut)
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n] + AuditCut
}

// Audit appends the rows, all or none; a zero Time means now. Args is cut to
// 4096 bytes.
func (s *Store) Audit(rows ...AuditRow) error {
	return s.update(func(c *sql.Conn) error {
		for _, r := range rows {
			if err := s.addAudit(context.Background(), c, r); err != nil {
				return err
			}
		}
		return nil
	})
}

// AuditContext is Audit for one row that gives up when ctx is done.
func (s *Store) AuditContext(ctx context.Context, r AuditRow) error { return s.addAudit(ctx, s.db, r) }

func (s *Store) addAudit(ctx context.Context, db interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}, r AuditRow) error {
	t := s.unix()
	if !r.Time.IsZero() {
		t = r.Time.UTC().Unix()
	}
	_, err := db.ExecContext(ctx, "INSERT INTO audit(time, user, token, project, action, source, args, result) VALUES(?,?,?,?,?,?,?,?)",
		t, r.User, r.Token, r.Project, r.Action, r.Source, cutArgs(r.Args), r.Result)
	return err
}

// AuditLog returns rows newest first, for one project or, with "", for all.
// The second value is the `before` of the next page, 0 at the end. before 0
// starts at the newest row; limit is clamped to 1..500.
func (s *Store) AuditLog(project string, limit int, before int64) ([]AuditRow, int64, error) {
	return s.auditRows("(? = '' OR project = ?)", []any{project, project}, limit, before)
}

// ProjectAudit is AuditLog for a project that exists, without the rows of an
// earlier project of the same id, which may have belonged to other people. The
// deletion of that one may have been recorded late, so it is left out by its
// action. A tool call has a token, so a plugin's tool cannot pass for one.
func (s *Store) ProjectAudit(project string, limit int, before int64) ([]AuditRow, int64, error) {
	var from int64
	err := s.db.QueryRow("SELECT audit_from FROM projects WHERE id = ?", project).Scan(&from)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, 0, ErrNotFound
	}
	if err != nil {
		return nil, 0, err
	}
	return s.auditRows("project = ? AND id >= ? AND NOT (token = '' AND action = ?)", []any{project, from, ActionProjectDelete}, limit, before)
}

func (s *Store) auditRows(where string, args []any, limit int, before int64) ([]AuditRow, int64, error) {
	limit = min(max(limit, 1), auditPageMax)
	rows, err := s.db.Query("SELECT id, time, user, token, project, action, source, args, result FROM audit WHERE "+where+
		" AND (? <= 0 OR id < ?) ORDER BY id DESC LIMIT ?", append(args, before, before, limit+1)...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	var out []AuditRow
	var ids []int64
	for rows.Next() {
		var r AuditRow
		var id, t int64
		if err := rows.Scan(&id, &t, &r.User, &r.Token, &r.Project, &r.Action, &r.Source, &r.Args, &r.Result); err != nil {
			return nil, 0, err
		}
		r.Time = fromUnix(t)
		out, ids = append(out, r), append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	var next int64
	if len(out) > limit {
		out, next = out[:limit], ids[limit-1]
	}
	return out, next, nil
}

// PurgeAudit deletes rows older than the given time and returns how many.
func (s *Store) PurgeAudit(olderThan time.Time) (int64, error) {
	res, err := s.db.Exec("DELETE FROM audit WHERE time < ?", olderThan.UTC().Unix())
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}
