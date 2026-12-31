package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"unicode"

	"github.com/skromesch/mcplogview-go/internal/hub/access"
)

// Group holds projects and can carry member rules for all of them.
type Group struct{ ID, Name string }

// Project belongs to exactly one group.
type Project struct{ ID, GroupID, Name string }

// Scope names what a member rule applies to: Kind is "group" or "project".
type Scope struct{ Kind, ID string }

// Member is a stored rule.
type Member struct {
	ID    int64
	Scope Scope
	Rule  access.Rule
}

// Grants are the paths and containers a project may read.
type Grants struct{ Roots, Containers []string }

var bg = context.Background()

func (s *Store) Groups() ([]Group, error) {
	rows, err := s.db.Query("SELECT id, name FROM groups ORDER BY name, id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Group
	for rows.Next() {
		var g Group
		if err := rows.Scan(&g.ID, &g.Name); err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

func (s *Store) Group(id string) (Group, error) {
	var g Group
	err := s.db.QueryRow("SELECT id, name FROM groups WHERE id = ?", id).Scan(&g.ID, &g.Name)
	if errors.Is(err, sql.ErrNoRows) {
		return Group{}, ErrNotFound
	}
	return g, err
}

func (s *Store) CreateGroup(g Group) error {
	if err := checkID("group", g.ID); err != nil {
		return err
	}
	name, err := checkName(g.Name)
	if err != nil {
		return err
	}
	_, err = s.db.Exec("INSERT INTO groups(id, name) VALUES(?,?)", g.ID, name)
	if isUnique(err) {
		return ErrExists
	}
	return err
}

func (s *Store) RenameGroup(id, name string) error {
	name, err := checkName(name)
	if err != nil {
		return err
	}
	return affected(s.db.Exec("UPDATE groups SET name = ? WHERE id = ?", name, id))
}

// DeleteGroup deletes an empty group and its member rules; a group with
// projects gives ErrExists.
func (s *Store) DeleteGroup(id string) error {
	return s.update(func(c *sql.Conn) error {
		if ok, err := exists(c, "SELECT 1 FROM groups WHERE id = ?", id); err != nil {
			return err
		} else if !ok {
			return ErrNotFound
		}
		if ok, err := exists(c, "SELECT 1 FROM projects WHERE group_id = ?", id); err != nil {
			return err
		} else if ok {
			return ErrExists
		}
		if _, err := c.ExecContext(bg, "DELETE FROM members WHERE scope_kind = 'group' AND scope_id = ?", id); err != nil {
			return err
		}
		_, err := c.ExecContext(bg, "DELETE FROM groups WHERE id = ?", id)
		return err
	})
}

func (s *Store) Projects() ([]Project, error) {
	rows, err := s.db.Query("SELECT id, group_id, name FROM projects ORDER BY name, id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Project
	for rows.Next() {
		var p Project
		if err := rows.Scan(&p.ID, &p.GroupID, &p.Name); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

func (s *Store) Project(id string) (Project, error) {
	var p Project
	err := s.db.QueryRow("SELECT id, group_id, name FROM projects WHERE id = ?", id).Scan(&p.ID, &p.GroupID, &p.Name)
	if errors.Is(err, sql.ErrNoRows) {
		return Project{}, ErrNotFound
	}
	return p, err
}

func (s *Store) CreateProject(p Project) error {
	if err := checkID("project", p.ID); err != nil {
		return err
	}
	name, err := checkName(p.Name)
	if err != nil {
		return err
	}
	return s.update(func(c *sql.Conn) error {
		if ok, err := exists(c, "SELECT 1 FROM groups WHERE id = ?", p.GroupID); err != nil {
			return err
		} else if !ok {
			return ErrNotFound
		}
		if ok, err := exists(c, "SELECT 1 FROM projects WHERE id = ?", p.ID); err != nil {
			return err
		} else if ok {
			return ErrExists
		}
		// Rules left over from an earlier project of this id must not return.
		if _, err := c.ExecContext(bg, "DELETE FROM members WHERE scope_kind = 'project' AND scope_id = ?", p.ID); err != nil {
			return err
		}
		// Here, and not by a row of the audit log, which is written later and may
		// fail, it is decided which rows of that log the new project has.
		_, err := c.ExecContext(bg, `INSERT INTO projects(id, group_id, name, audit_from)
			VALUES(?,?,?, 1 + coalesce((SELECT seq FROM sqlite_sequence WHERE name = 'audit'), 0))`, p.ID, p.GroupID, name)
		return err
	})
}

func (s *Store) RenameProject(id, name string) error {
	name, err := checkName(name)
	if err != nil {
		return err
	}
	return affected(s.db.Exec("UPDATE projects SET name = ? WHERE id = ?", name, id))
}

func (s *Store) MoveProject(id, groupID string) error {
	return s.update(func(c *sql.Conn) error {
		if ok, err := exists(c, "SELECT 1 FROM groups WHERE id = ?", groupID); err != nil {
			return err
		} else if !ok {
			return ErrNotFound
		}
		return affected(c.ExecContext(bg, "UPDATE projects SET group_id = ? WHERE id = ?", groupID, id))
	})
}

// DeleteProject removes the project with its members and grants. Audit rows
// stay.
func (s *Store) DeleteProject(id string) error {
	return s.update(func(c *sql.Conn) error {
		if _, err := c.ExecContext(bg, "DELETE FROM members WHERE scope_kind = 'project' AND scope_id = ?", id); err != nil {
			return err
		}
		return affected(c.ExecContext(bg, "DELETE FROM projects WHERE id = ?", id)) // grants cascade
	})
}

func affected(res sql.Result, err error) error {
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

func scopeTable(sc Scope) (string, error) {
	switch sc.Kind {
	case "group":
		return "groups", nil
	case "project":
		return "projects", nil
	}
	return "", fmt.Errorf("unknown scope kind %q", sc.Kind)
}

func scopeExists(c *sql.Conn, sc Scope) error {
	table, err := scopeTable(sc)
	if err != nil {
		return err
	}
	ok, err := exists(c, "SELECT 1 FROM "+table+" WHERE id = ?", sc.ID)
	if err != nil {
		return err
	}
	if !ok {
		return ErrNotFound
	}
	return nil
}

// loadRules reads a scope's rules. A row with an unreadable role is skipped
// (it grants nothing) unless strict, which returns an error instead.
func loadRules(c *sql.Conn, sc Scope, strict bool) ([]Member, error) {
	rows, err := c.QueryContext(bg, "SELECT id, kind, provider, value, role FROM members WHERE scope_kind = ? AND scope_id = ? ORDER BY id", sc.Kind, sc.ID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Member
	for rows.Next() {
		m := Member{Scope: sc}
		var kind, role string
		if err := rows.Scan(&m.ID, &kind, &m.Rule.Provider, &m.Rule.Value, &role); err != nil {
			return nil, err
		}
		r, err := access.ParseRole(role)
		if err != nil || r == access.None {
			if strict {
				return nil, fmt.Errorf("member rule %d of %s %s has an unreadable role %q", m.ID, sc.Kind, sc.ID, role)
			}
			continue
		}
		m.Rule.Kind, m.Rule.Role = access.RuleKind(kind), r
		out = append(out, m)
	}
	return out, rows.Err()
}

// Members lists the rules of a scope in the order they were added.
func (s *Store) Members(sc Scope) ([]Member, error) {
	var out []Member
	err := s.view(func(c *sql.Conn) error {
		if err := scopeExists(c, sc); err != nil {
			return err
		}
		var err error
		out, err = loadRules(c, sc, true)
		return err
	})
	return out, err
}

// AddMember stores the normalized rule. An identical rule gives ErrExists.
func (s *Store) AddMember(sc Scope, r access.Rule) error {
	if _, err := scopeTable(sc); err != nil {
		return err
	}
	r, err := r.Normalize()
	if err != nil {
		return err
	}
	return s.update(func(c *sql.Conn) error {
		if err := scopeExists(c, sc); err != nil {
			return err
		}
		if ok, err := exists(c, "SELECT 1 FROM members WHERE scope_kind = ? AND scope_id = ? AND kind = ? AND provider = ? AND value = ? AND role = ?",
			sc.Kind, sc.ID, string(r.Kind), r.Provider, r.Value, r.Role.String()); err != nil {
			return err
		} else if ok {
			return ErrExists
		}
		_, err := c.ExecContext(bg, "INSERT INTO members(scope_kind, scope_id, kind, provider, value, role) VALUES(?,?,?,?,?,?)",
			sc.Kind, sc.ID, string(r.Kind), r.Provider, r.Value, r.Role.String())
		return err
	})
}

// DeleteMember deletes a rule of exactly this scope.
func (s *Store) DeleteMember(sc Scope, id int64) error {
	return affected(s.db.Exec("DELETE FROM members WHERE id = ? AND scope_kind = ? AND scope_id = ?", id, sc.Kind, sc.ID))
}

func rulesOf(ms []Member) []access.Rule {
	out := make([]access.Rule, len(ms))
	for i, m := range ms {
		out[i] = m.Rule
	}
	return out
}

// principal reads the user's current row; a stale copy grants nothing. ok is
// false for an unknown or disabled user.
func principal(c *sql.Conn, id string) (p access.Principal, ok bool, err error) {
	u, err := getUser(c, id)
	if errors.Is(err, ErrNotFound) {
		return p, false, nil
	}
	if err != nil || u.Disabled {
		return p, false, err
	}
	return u.Principal(), true, nil
}

// Role is the user's role in a project, from the user's current row and the
// rules of the project's group and of the project.
func (s *Store) Role(u User, projectID string) (access.Role, error) {
	role := access.None
	err := s.view(func(c *sql.Conn) error {
		var groupID string
		err := c.QueryRowContext(bg, "SELECT group_id FROM projects WHERE id = ?", projectID).Scan(&groupID)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		p, ok, err := principal(c, u.ID)
		if err != nil || !ok {
			return err
		}
		gm, err := loadRules(c, Scope{"group", groupID}, false)
		if err != nil {
			return err
		}
		pm, err := loadRules(c, Scope{"project", projectID}, false)
		if err != nil {
			return err
		}
		role = access.Effective(p, rulesOf(gm), rulesOf(pm))
		return nil
	})
	return role, err
}

// GroupRole is the user's role from the group's own rules.
func (s *Store) GroupRole(u User, groupID string) (access.Role, error) {
	role := access.None
	err := s.view(func(c *sql.Conn) error {
		if err := scopeExists(c, Scope{"group", groupID}); err != nil {
			return err
		}
		p, ok, err := principal(c, u.ID)
		if err != nil || !ok {
			return err
		}
		gm, err := loadRules(c, Scope{"group", groupID}, false)
		if err != nil {
			return err
		}
		role = access.Effective(p, rulesOf(gm), nil)
		return nil
	})
	return role, err
}

// Grants returns the project's roots and containers in stored order.
func (s *Store) Grants(projectID string) (Grants, error) {
	g := Grants{Roots: []string{}, Containers: []string{}}
	err := s.view(func(c *sql.Conn) error {
		if err := scopeExists(c, Scope{"project", projectID}); err != nil {
			return err
		}
		rows, err := c.QueryContext(bg, "SELECT kind, value FROM grants WHERE project_id = ? ORDER BY kind, pos", projectID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var kind, v string
			if err := rows.Scan(&kind, &v); err != nil {
				return err
			}
			if kind == "root" {
				g.Roots = append(g.Roots, v)
			} else {
				g.Containers = append(g.Containers, v)
			}
		}
		return rows.Err()
	})
	return g, err
}

// SetGrants replaces the project's grants. Duplicates are dropped.
func (s *Store) SetGrants(projectID string, g Grants) error {
	for _, v := range append(append([]string{}, g.Roots...), g.Containers...) {
		if strings.TrimSpace(v) == "" || strings.ContainsFunc(v, func(r rune) bool { return unicode.IsControl(r) }) {
			return errors.New("grant must not be empty or contain control characters")
		}
	}
	return s.update(func(c *sql.Conn) error {
		if err := scopeExists(c, Scope{"project", projectID}); err != nil {
			return err
		}
		if _, err := c.ExecContext(bg, "DELETE FROM grants WHERE project_id = ?", projectID); err != nil {
			return err
		}
		for kind, vs := range map[string][]string{"root": g.Roots, "container": g.Containers} {
			for i, v := range vs {
				if _, err := c.ExecContext(bg, "INSERT OR IGNORE INTO grants(project_id, kind, pos, value) VALUES(?,?,?,?)", projectID, kind, i, v); err != nil {
					return err
				}
			}
		}
		return nil
	})
}
