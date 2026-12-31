package store

import (
	"bytes"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/skromesch/mcplogview-go/internal/hub/access"
)

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) add(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

func newStore(t *testing.T) (*Store, *clock, string) {
	t.Helper()
	clk := &clock{t: time.Date(2026, 1, 10, 12, 0, 0, 0, time.UTC)}
	path := filepath.Join(t.TempDir(), "sub", "hub.db")
	s, err := Open(path, clk.now)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s, clk, path
}

func login(t *testing.T, s *Store, provider, issuer, sub, email string) User {
	t.Helper()
	u, err := s.UpsertLogin(User{Provider: provider, Issuer: issuer, Subject: sub, Email: email, Name: sub, EmailUsable: true})
	if err != nil {
		t.Fatal(err)
	}
	return u
}

func is(t *testing.T, err, want error) {
	t.Helper()
	if !errors.Is(err, want) {
		t.Fatalf("err = %v, want %v", err, want)
	}
}

func ok(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestOpenPermissions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix modes")
	}
	s, _, path := newStore(t)
	login(t, s, "google", "https://iss", "1", "a@acme.test") // forces a WAL write
	for _, p := range []string{path, path + "-wal", path + "-shm"} {
		fi, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode().Perm()&0o077 != 0 {
			t.Errorf("%s mode %v readable by others", p, fi.Mode().Perm())
		}
	}
	fi, _ := os.Stat(filepath.Dir(path))
	if fi.Mode().Perm() != 0o700 {
		t.Errorf("dir mode %v", fi.Mode().Perm())
	}
}

func TestOpenTightensExistingFile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix modes")
	}
	// Copy a live database (main, -wal and -shm) with loose modes.
	src, _, srcPath := newStore(t)
	login(t, src, "g", "i", "1", "a@acme.test")
	path := filepath.Join(t.TempDir(), "hub.db")
	for _, suffix := range []string{"", "-wal", "-shm"} {
		b, err := os.ReadFile(srcPath + suffix)
		ok(t, err)
		ok(t, os.WriteFile(path+suffix, b, 0o644))
		ok(t, os.Chmod(path+suffix, 0o644))
	}
	s, err := Open(path, time.Now)
	ok(t, err)
	defer s.Close()
	for _, p := range []string{path, path + "-wal", path + "-shm"} {
		fi, err := os.Stat(p)
		ok(t, err)
		if fi.Mode().Perm()&0o077 != 0 {
			t.Errorf("%s mode %v", p, fi.Mode().Perm())
		}
	}
}

// TestOpenHelperProcess is the body of the child processes started by
// TestOpenSimultaneousProcesses.
func TestOpenHelperProcess(t *testing.T) {
	path := os.Getenv("STORE_TEST_OPEN")
	if path == "" {
		t.Skip("helper for TestOpenSimultaneousProcesses")
	}
	s, err := Open(path, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	s.Close()
}

func TestOpenSimultaneousProcesses(t *testing.T) {
	if testing.Short() {
		t.Skip("starts processes")
	}
	const rounds, procs = 12, 4
	for r := 0; r < rounds; r++ {
		path := filepath.Join(t.TempDir(), "hub.db") // a new database every round
		var cmds []*exec.Cmd
		var outs []*bytes.Buffer
		for i := 0; i < procs; i++ {
			cmd := exec.Command(os.Args[0], "-test.run=^TestOpenHelperProcess$")
			cmd.Env = append(os.Environ(), "STORE_TEST_OPEN="+path)
			var out bytes.Buffer
			cmd.Stdout, cmd.Stderr = &out, &out
			ok(t, cmd.Start())
			cmds, outs = append(cmds, cmd), append(outs, &out)
		}
		for i, cmd := range cmds {
			if err := cmd.Wait(); err != nil {
				t.Fatalf("round %d process %d: %v\n%s", r, i, err, outs[i])
			}
		}
	}
}

func TestPragmasOnEveryConnection(t *testing.T) {
	s, _, _ := newStore(t)
	var conns []*sql.Conn
	for i := 0; i < 4; i++ {
		c, err := s.db.Conn(t.Context())
		ok(t, err)
		conns = append(conns, c)
		for pragma, want := range map[string]int{"foreign_keys": 1, "synchronous": 2} { // 2 = FULL
			var got int
			ok(t, c.QueryRowContext(t.Context(), "PRAGMA "+pragma).Scan(&got))
			if got != want {
				t.Fatalf("conn %d: %s = %d, want %d", i, pragma, got, want)
			}
		}
	}
	for _, c := range conns {
		c.Close()
	}
}

func TestIDsAreNotReused(t *testing.T) {
	s, _, _ := newStore(t)
	u := login(t, s, "g", "i", "1", "a@acme.test")
	_, t1, _ := s.CreateToken(u.ID, "x", 30)
	ok(t, s.db.QueryRow("DELETE FROM tokens WHERE id = ? RETURNING 0", t1.ID).Scan(new(int)))
	_, t2, _ := s.CreateToken(u.ID, "x", 30)
	if t2.ID == t1.ID {
		t.Fatalf("token id %d reused", t2.ID)
	}
	ok(t, s.CreateGroup(Group{ID: "shop", Name: "Shop"}))
	sc := Scope{"group", "shop"}
	ok(t, s.AddMember(sc, rule(access.KindEmail, "a@acme.test", access.Reader)))
	ms, _ := s.Members(sc)
	ok(t, s.DeleteMember(sc, ms[0].ID))
	ok(t, s.AddMember(sc, rule(access.KindEmail, "a@acme.test", access.Reader)))
	ms2, _ := s.Members(sc)
	if ms2[0].ID == ms[0].ID {
		t.Fatalf("member id %d reused", ms[0].ID)
	}
}

func TestPanicInTransactionRollsBack(t *testing.T) {
	s, _, _ := newStore(t)
	func() {
		defer func() {
			if recover() == nil {
				t.Error("panic was swallowed")
			}
		}()
		s.update(func(c *sql.Conn) error {
			c.ExecContext(bg, "INSERT INTO groups(id, name) VALUES('ghost','x')")
			panic("boom")
		})
	}()
	ok(t, s.CreateGroup(Group{ID: "shop", Name: "Shop"})) // would block on a leaked write lock
	gs, _ := s.Groups()
	if len(gs) != 1 {
		t.Fatalf("panicked transaction was kept: %+v", gs)
	}
}

func TestUnreadableRoleRow(t *testing.T) {
	s, _, _ := newStore(t)
	ok(t, s.CreateGroup(Group{ID: "shop", Name: "Shop"}))
	ok(t, s.CreateProject(Project{ID: "web", GroupID: "shop", Name: "Web"}))
	_, err := s.db.Exec("INSERT INTO members(scope_kind, scope_id, kind, provider, value, role) VALUES('project','web','email','google','a@acme.test','bogus')")
	ok(t, err)
	if _, err := s.Members(Scope{"project", "web"}); err == nil {
		t.Fatal("unreadable row hidden")
	}
	ann := login(t, s, "google", "i", "ann", "a@acme.test")
	r, err := s.Role(ann, "web")
	ok(t, err)
	if r != access.None {
		t.Fatalf("role %v", r)
	}
}

func TestControlCharactersRefused(t *testing.T) {
	s, _, _ := newStore(t)
	for _, name := range []string{"a\tb", "a\u0085b", "a\x00b", "a\nb", "a\x7fb"} {
		if err := s.CreateGroup(Group{ID: "shop", Name: name}); err == nil {
			t.Errorf("name %q accepted", name)
		}
	}
	ok(t, s.CreateGroup(Group{ID: "shop", Name: "Shop"}))
	ok(t, s.CreateProject(Project{ID: "web", GroupID: "shop", Name: "Web"}))
	if err := s.SetGrants("web", Grants{Roots: []string{"/a\tb"}}); err == nil {
		t.Error("tab in grant accepted")
	}
}

func TestOpenNewerSchema(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hub.db")
	s, err := Open(path, time.Now)
	ok(t, err)
	_, err = s.db.Exec("PRAGMA user_version = 99")
	ok(t, err)
	ok(t, s.Close())
	_, err = Open(path, time.Now)
	if err == nil || !strings.Contains(err.Error(), "99") || !strings.Contains(err.Error(), fmt.Sprint(schemaVersion)) {
		t.Fatalf("err = %v, want both versions named", err)
	}
}

func TestUsersAreDistinct(t *testing.T) {
	s, _, _ := newStore(t)
	a := login(t, s, "google", "https://g", "1", "same@acme.test")
	b := login(t, s, "entra", "https://e", "1", "same@acme.test")
	c := login(t, s, "google", "https://other", "1", "same@acme.test")
	if a.ID == b.ID || a.ID == c.ID || b.ID == c.ID {
		t.Fatalf("ids not distinct: %q %q %q", a.ID, b.ID, c.ID)
	}
	for _, u := range []User{a, b, c} {
		if strings.Contains(u.ID, "acme") || strings.Contains(u.ID, "@") {
			t.Errorf("id %q derives from the email", u.ID)
		}
	}
	us, err := s.Users()
	ok(t, err)
	if len(us) != 3 {
		t.Fatalf("users = %d", len(us))
	}
	// issuer "a"+subject "bc" must not equal issuer "ab"+subject "c".
	x := login(t, s, "google", "a", "bc", "x@acme.test")
	y := login(t, s, "google", "ab", "c", "x@acme.test")
	if x.ID == y.ID {
		t.Fatal("ambiguous id derivation")
	}
}

func TestUpsertLoginKeepsFlags(t *testing.T) {
	s, clk, _ := newStore(t)
	root := login(t, s, "google", "https://g", "root", "root@acme.test")
	u := login(t, s, "google", "https://g", "1", "a@acme.test")
	ok(t, s.SetSysAdmin(root.ID, true))
	ok(t, s.SetSysAdmin(u.ID, true))
	ok(t, s.SetDisabled(u.ID, true))
	clk.add(time.Hour)
	again, err := s.UpsertLogin(User{Provider: "Google", Issuer: "https://g", Subject: "1", Email: "new@acme.test",
		Name: "New", EmailUsable: false, Groups: []string{"dev", "ops"}})
	ok(t, err)
	if again.ID != u.ID || !again.Disabled || !again.SysAdmin {
		t.Fatalf("flags lost: %+v", again)
	}
	if again.Email != "new@acme.test" || again.Provider != "google" || again.EmailUsable || len(again.Groups) != 2 {
		t.Fatalf("profile not updated: %+v", again)
	}
	if !again.LastLogin.Equal(clk.now()) {
		t.Fatalf("last login %v", again.LastLogin)
	}
	got, err := s.User(u.ID)
	ok(t, err)
	if got.Email != "new@acme.test" || got.Groups[1] != "ops" {
		t.Fatalf("%+v", got)
	}
	if _, err := s.UpsertLogin(User{Provider: "google", Issuer: "", Subject: "1"}); err == nil {
		t.Fatal("empty issuer accepted")
	}
	_, err = s.User("nope")
	is(t, err, ErrNotFound)
}

func TestTokenUser(t *testing.T) {
	s, clk, path := newStore(t)
	u := login(t, s, "google", "https://g", "1", "a@acme.test")
	secret, tok, err := s.CreateToken(u.ID, "ci", 30)
	ok(t, err)
	if !strings.HasPrefix(secret, "mlv_") || len(secret) != 4+43 {
		t.Fatalf("secret shape %q", secret)
	}
	if !tok.Expires.Equal(clk.now().Add(30 * 24 * time.Hour)) {
		t.Fatalf("expires %v", tok.Expires)
	}
	gu, gt, err := s.TokenUser(secret)
	ok(t, err)
	if gu.ID != u.ID || gt.ID != tok.ID || gt.Name != "ci" {
		t.Fatalf("%+v %+v", gu, gt)
	}
	_, _, err = s.TokenUser("mlv_unknown")
	is(t, err, ErrNotFound)
	_, _, err = s.TokenUser("")
	is(t, err, ErrNotFound)

	// The database holds neither the secret nor a session id.
	sid, _, err := s.CreateSession(u.ID)
	ok(t, err)
	for _, p := range []string{path, path + "-wal"} {
		b, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		if bytes.Contains(b, []byte(secret)) || bytes.Contains(b, []byte(sid)) {
			t.Fatalf("%s contains a secret", p)
		}
	}
}

func TestTokenUserInvalidCases(t *testing.T) {
	t.Run("revoked", func(t *testing.T) {
		s, _, _ := newStore(t)
		u := login(t, s, "g", "i", "1", "a@acme.test")
		sec, tok, _ := s.CreateToken(u.ID, "x", 90)
		ok(t, s.RevokeToken(tok.ID, u.ID, false))
		_, _, err := s.TokenUser(sec)
		is(t, err, ErrNotFound)
		ts, _ := s.Tokens(u.ID)
		if len(ts) != 1 || !ts[0].Revoked {
			t.Fatalf("%+v", ts)
		}
	})
	t.Run("expiry is inclusive", func(t *testing.T) {
		s, clk, _ := newStore(t)
		u := login(t, s, "g", "i", "1", "a@acme.test")
		sec, _, _ := s.CreateToken(u.ID, "x", 30)
		clk.add(30 * 24 * time.Hour)
		// The owner signed in at the same moment as the token was made, so
		// the idle limit is also exactly at its edge.
		_, _, err := s.TokenUser(sec)
		ok(t, err)
		clk.add(time.Second)
		_, _, err = s.TokenUser(sec)
		is(t, err, ErrNotFound)
	})
	t.Run("owner disabled", func(t *testing.T) {
		s, _, _ := newStore(t)
		u := login(t, s, "g", "i", "1", "a@acme.test")
		sec, _, _ := s.CreateToken(u.ID, "x", 90)
		ok(t, s.SetDisabled(u.ID, true))
		_, _, err := s.TokenUser(sec)
		is(t, err, ErrNotFound)
		ok(t, s.SetDisabled(u.ID, false))
		_, _, err = s.TokenUser(sec)
		ok(t, err)
	})
	t.Run("idle limit", func(t *testing.T) {
		s, clk, _ := newStore(t)
		u := login(t, s, "g", "i", "1", "a@acme.test")
		sec, _, _ := s.CreateToken(u.ID, "x", 365)
		clk.add(30 * 24 * time.Hour)
		_, _, err := s.TokenUser(sec)
		ok(t, err)
		clk.add(time.Second)
		_, _, err = s.TokenUser(sec)
		is(t, err, ErrNotFound)
		login(t, s, "g", "i", "1", "a@acme.test") // signing in again revives it
		_, _, err = s.TokenUser(sec)
		ok(t, err)
	})
	t.Run("local admin", func(t *testing.T) {
		s, clk, _ := newStore(t)
		ok(t, s.SetLocalAdmin(localPass))
		sec, _, err := s.CreateToken(LocalAdminID, "x", 365)
		ok(t, err)
		clk.add(100 * 24 * time.Hour) // no idle limit
		u, _, err := s.TokenUser(sec)
		ok(t, err)
		if u.ID != LocalAdminID || !u.SysAdmin {
			t.Fatalf("%+v", u)
		}
		ok(t, s.SetLocalAdmin(""))
		_, _, err = s.TokenUser(sec)
		is(t, err, ErrNotFound)
		ok(t, s.SetLocalAdmin(localPass))
		_, _, err = s.TokenUser(sec)
		is(t, err, ErrNotFound) // re-enabling does not revive old tokens
	})
}

func TestTokenUserDatabaseFailureIsNotNotFound(t *testing.T) {
	s, _, _ := newStore(t)
	ok(t, s.Close())
	_, _, err := s.TokenUser("mlv_abc")
	if err == nil || errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v", err)
	}
	_, _, err = s.Session("abc")
	if err == nil || errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v", err)
	}
}

func TestTokenLastUsedAtMostOncePerMinute(t *testing.T) {
	s, clk, _ := newStore(t)
	u := login(t, s, "g", "i", "1", "a@acme.test")
	sec, _, _ := s.CreateToken(u.ID, "x", 90)
	lastUsed := func() time.Time {
		ts, err := s.Tokens(u.ID)
		ok(t, err)
		return ts[0].LastUsed
	}
	if !lastUsed().IsZero() {
		t.Fatal("last used set before use")
	}
	t0 := clk.now()
	_, _, err := s.TokenUser(sec)
	ok(t, err)
	if !lastUsed().Equal(t0) {
		t.Fatalf("last used %v", lastUsed())
	}
	clk.add(59 * time.Second)
	_, _, err = s.TokenUser(sec)
	ok(t, err)
	if !lastUsed().Equal(t0) {
		t.Fatalf("written again within a minute: %v", lastUsed())
	}
	clk.add(time.Second)
	_, _, err = s.TokenUser(sec)
	ok(t, err)
	if !lastUsed().Equal(clk.now()) {
		t.Fatalf("not refreshed after a minute: %v", lastUsed())
	}
}

func TestTokenLastUsedFailureKeepsTokenValid(t *testing.T) {
	s, _, _ := newStore(t)
	u := login(t, s, "g", "i", "1", "a@acme.test")
	sec, _, _ := s.CreateToken(u.ID, "x", 90)
	_, err := s.db.Exec(`CREATE TRIGGER no_touch BEFORE UPDATE OF last_used ON tokens
		BEGIN SELECT RAISE(ABORT, 'read only'); END`)
	ok(t, err)
	_, _, err = s.TokenUser(sec)
	ok(t, err)
}

func TestCreateToken(t *testing.T) {
	s, _, _ := newStore(t)
	u := login(t, s, "g", "i", "1", "a@acme.test")
	for _, d := range []int{0, 1, 29, 31, 91, 366, -30} {
		if _, _, err := s.CreateToken(u.ID, "x", d); err == nil {
			t.Errorf("%d days accepted", d)
		}
	}
	for _, d := range []int{30, 90, 180, 365} {
		_, tok, err := s.CreateToken(u.ID, "x", d)
		ok(t, err)
		if !tok.Expires.Equal(tok.Created.Add(time.Duration(d) * 24 * time.Hour)) {
			t.Errorf("%d: %v..%v", d, tok.Created, tok.Expires)
		}
	}
	if _, _, err := s.CreateToken(u.ID, "  ", 30); err == nil {
		t.Error("empty name accepted")
	}
	_, _, err := s.CreateToken("nobody", "x", 30)
	is(t, err, ErrNotFound)
	ok(t, s.SetDisabled(u.ID, true))
	_, _, err = s.CreateToken(u.ID, "x", 30)
	is(t, err, ErrNotFound)
}

func TestRevokeToken(t *testing.T) {
	s, _, _ := newStore(t)
	a := login(t, s, "g", "i", "a", "a@acme.test")
	b := login(t, s, "g", "i", "b", "b@acme.test")
	secA, ta, _ := s.CreateToken(a.ID, "x", 90)
	is(t, s.RevokeToken(ta.ID, b.ID, false), ErrNotFound)
	_, _, err := s.TokenUser(secA)
	ok(t, err)
	ok(t, s.RevokeToken(ta.ID, b.ID, true))
	_, _, err = s.TokenUser(secA)
	is(t, err, ErrNotFound)
	is(t, s.RevokeToken(9999, a.ID, true), ErrNotFound)
}

func TestSessions(t *testing.T) {
	s, clk, _ := newStore(t)
	u := login(t, s, "g", "i", "1", "a@acme.test")
	id, csrf, err := s.CreateSession(u.ID)
	ok(t, err)
	if len(id) < 43 || len(csrf) < 43 || id == csrf {
		t.Fatalf("id %q csrf %q", id, csrf)
	}
	id2, csrf2, _ := s.CreateSession(u.ID)
	if id2 == id || csrf2 == csrf {
		t.Fatal("not random")
	}
	gu, gc, err := s.Session(id)
	ok(t, err)
	if gu.ID != u.ID || gc != csrf {
		t.Fatalf("%+v %q", gu, gc)
	}
	_, _, err = s.Session("unknown")
	is(t, err, ErrNotFound)

	ok(t, s.DeleteSession(id2))
	_, _, err = s.Session(id2)
	is(t, err, ErrNotFound)

	clk.add(12 * time.Hour)
	_, _, err = s.Session(id)
	ok(t, err)
	clk.add(time.Second)
	_, _, err = s.Session(id)
	is(t, err, ErrNotFound)
}

func TestSessionEndsWhenDisabledAndStaysEnded(t *testing.T) {
	s, _, _ := newStore(t)
	u := login(t, s, "g", "i", "1", "a@acme.test")
	id, _, _ := s.CreateSession(u.ID)
	ok(t, s.SetDisabled(u.ID, true))
	_, _, err := s.Session(id)
	is(t, err, ErrNotFound)
	ok(t, s.SetDisabled(u.ID, false))
	_, _, err = s.Session(id)
	is(t, err, ErrNotFound)
	_, _, err = s.CreateSession("nobody")
	is(t, err, ErrNotFound)
	ok(t, s.SetDisabled(u.ID, true))
	_, _, err = s.CreateSession(u.ID)
	is(t, err, ErrNotFound)
}

func TestLocalAdminSessions(t *testing.T) {
	s, _, _ := newStore(t)
	_, _, err := s.CreateSession(LocalAdminID)
	is(t, err, ErrNotFound) // not configured
	ok(t, s.SetLocalAdmin(localPass))
	ok(t, s.SetLocalAdmin(localPass)) // idempotent
	id, _, err := s.CreateSession(LocalAdminID)
	ok(t, err)
	ok(t, s.SetLocalAdmin(""))
	_, _, err = s.Session(id)
	is(t, err, ErrNotFound)
	ok(t, s.SetLocalAdmin("")) // idempotent
	ok(t, s.SetLocalAdmin(localPass))
	_, _, err = s.Session(id)
	is(t, err, ErrNotFound)

	is(t, s.SetDisabled(LocalAdminID, true), ErrLocalAdmin)
	is(t, s.SetSysAdmin(LocalAdminID, false), ErrLocalAdmin)
	ok(t, s.SetSysAdmin(LocalAdminID, true))
	ok(t, s.SetDisabled(LocalAdminID, false))
	u, err := s.User(LocalAdminID)
	ok(t, err)
	if u.Disabled || !u.SysAdmin {
		t.Fatalf("%+v", u)
	}
}

const localPass = "correct horse battery"

func TestLocalAdminPassword(t *testing.T) {
	long := strings.Repeat("a", 100) // bcrypt alone would ignore the end
	for _, c := range []struct {
		name, first, second string
		kept                bool
	}{
		{"same", localPass, localPass, true},
		{"changed", localPass, localPass + "!", false},
		{"same long", long, long, true},
		{"changed at the end of a long one", long + "x", long + "y", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, _, _ := newStore(t)
			ok(t, s.SetLocalAdmin(c.first))
			other := login(t, s, "g", "i", "1", "a@acme.test")
			otherID, _, err := s.CreateSession(other.ID)
			ok(t, err)
			id, _, err := s.CreateSession(LocalAdminID)
			ok(t, err)
			secret, _, err := s.CreateToken(LocalAdminID, "n", 30)
			ok(t, err)
			for range 2 { // the second start finds the new verifier
				ok(t, s.SetLocalAdmin(c.second))
				_, _, serr := s.Session(id)
				_, _, terr := s.TokenUser(secret)
				if c.kept {
					ok(t, serr)
					ok(t, terr)
				} else {
					is(t, serr, ErrNotFound)
					is(t, terr, ErrNotFound)
					id, _, err = s.CreateSession(LocalAdminID)
					ok(t, err)
					secret, _, err = s.CreateToken(LocalAdminID, "n", 30)
					ok(t, err)
					c.kept = true
				}
			}
			_, _, err = s.Session(otherID)
			ok(t, err)
			var v string
			ok(t, s.db.QueryRow("SELECT verifier FROM users WHERE id = ?", LocalAdminID).Scan(&v))
			if !strings.HasPrefix(v, "$2") {
				t.Errorf("not a bcrypt verifier: %q", v)
			}
		})
	}
}

// The same person at the same issuer is another user under another provider,
// so nothing moves along when a provider's id changes.
func TestProviderIsPartOfIdentity(t *testing.T) {
	s, _, _ := newStore(t)
	ok(t, s.SetLocalAdmin(localPass))
	a := login(t, s, "acme", "https://i", "1", "a@acme.test")
	ok(t, s.SetSysAdmin(a.ID, true))
	b := login(t, s, "globex", "https://i", "1", "a@acme.test")
	if a.ID == b.ID || b.SysAdmin {
		t.Fatalf("%+v and %+v", a, b)
	}
	if u, err := s.User(a.ID); err != nil || u.Provider != "acme" || !u.SysAdmin {
		t.Fatalf("%+v %v", u, err)
	}
	// Provider "a"+issuer "bc" must not equal provider "ab"+issuer "c".
	if login(t, s, "a", "bc", "1", "").ID == login(t, s, "ab", "c", "1", "").ID {
		t.Error("ambiguous user id")
	}
}

// Only those who can sign in with the settings in effect can administer the hub.
func TestLastAdminWhoCanSignIn(t *testing.T) {
	s, _, _ := newStore(t)
	a := login(t, s, "g", "i", "a", "a@acme.test")
	ghost := login(t, s, "old", "i", "b", "b@acme.test")
	ok(t, s.SetSysAdmin(a.ID, true))
	ok(t, s.SetSysAdmin(ghost.ID, true))
	providers := []string{"g"}
	s.SetSignIn(func(u User) bool { return slices.Contains(providers, u.Provider) })
	is(t, s.SetSysAdmin(a.ID, false), ErrLastAdmin)
	is(t, s.SetDisabled(a.ID, true), ErrLastAdmin)
	ok(t, s.SetDisabled(ghost.ID, true)) // a remains
	ok(t, s.SetDisabled(ghost.ID, false))
	// The row of the local admin counts only while the settings have one.
	ok(t, s.SetLocalAdmin(localPass))
	is(t, s.SetDisabled(a.ID, true), ErrLastAdmin)
	providers = []string{"local"}
	ok(t, s.SetDisabled(a.ID, true))
}

func TestLastAdmin(t *testing.T) {
	s, _, _ := newStore(t)
	a := login(t, s, "g", "i", "a", "a@acme.test")
	b := login(t, s, "g", "i", "b", "b@acme.test")
	is(t, s.SetSysAdmin("nobody", true), ErrNotFound)
	is(t, s.SetDisabled("nobody", true), ErrNotFound)
	ok(t, s.SetSysAdmin(a.ID, true))
	is(t, s.SetSysAdmin(a.ID, false), ErrLastAdmin)
	is(t, s.SetDisabled(a.ID, true), ErrLastAdmin)
	ok(t, s.SetSysAdmin(b.ID, true))
	ok(t, s.SetDisabled(a.ID, true))                // b remains
	is(t, s.SetSysAdmin(b.ID, false), ErrLastAdmin) // a is disabled, so b is the last
	ok(t, s.SetDisabled(a.ID, false))
	ok(t, s.SetSysAdmin(b.ID, false))
	is(t, s.SetDisabled(a.ID, true), ErrLastAdmin)

	ok(t, s.SetLocalAdmin(localPass))
	ok(t, s.SetDisabled(a.ID, true))
	ok(t, s.SetSysAdmin(a.ID, false))
	ok(t, s.SetDisabled(b.ID, true)) // plain users are never blocked
}

func TestGroupsAndProjects(t *testing.T) {
	s, _, _ := newStore(t)
	for _, bad := range []string{"", "A", "-a", "a_b", "a b", strings.Repeat("a", 64), "é"} {
		if err := s.CreateGroup(Group{ID: bad, Name: "n"}); err == nil {
			t.Errorf("group id %q accepted", bad)
		}
	}
	if err := s.CreateGroup(Group{ID: "ok", Name: " "}); err == nil {
		t.Error("blank name accepted")
	}
	ok(t, s.CreateGroup(Group{ID: strings.Repeat("a", 63), Name: "long"}))
	ok(t, s.CreateGroup(Group{ID: "shop", Name: "Shop"}))
	is(t, s.CreateGroup(Group{ID: "shop", Name: "Again"}), ErrExists)
	ok(t, s.CreateGroup(Group{ID: "globex", Name: "Globex"}))

	is(t, s.CreateProject(Project{ID: "web", GroupID: "nope", Name: "Web"}), ErrNotFound)
	if err := s.CreateProject(Project{ID: "Web", GroupID: "shop", Name: "Web"}); err == nil {
		t.Error("bad project id accepted")
	}
	ok(t, s.CreateProject(Project{ID: "web", GroupID: "shop", Name: "Web"}))
	is(t, s.CreateProject(Project{ID: "web", GroupID: "globex", Name: "Web"}), ErrExists)

	p, err := s.Project("web")
	ok(t, err)
	if p != (Project{ID: "web", GroupID: "shop", Name: "Web"}) {
		t.Fatalf("%+v", p)
	}
	_, err = s.Project("nope")
	is(t, err, ErrNotFound)

	ok(t, s.RenameProject("web", "Webshop"))
	is(t, s.RenameProject("nope", "x"), ErrNotFound)
	if err := s.RenameProject("web", ""); err == nil {
		t.Error("blank name accepted")
	}
	ok(t, s.RenameGroup("shop", "Shops"))
	is(t, s.RenameGroup("nope", "x"), ErrNotFound)

	is(t, s.MoveProject("web", "nope"), ErrNotFound)
	is(t, s.MoveProject("nope", "globex"), ErrNotFound)
	ok(t, s.MoveProject("web", "globex"))
	ps, err := s.Projects()
	ok(t, err)
	if len(ps) != 1 || ps[0].GroupID != "globex" || ps[0].Name != "Webshop" {
		t.Fatalf("%+v", ps)
	}
	gs, err := s.Groups()
	ok(t, err)
	if len(gs) != 3 {
		t.Fatalf("%+v", gs)
	}

	is(t, s.DeleteGroup("globex"), ErrExists)
	is(t, s.DeleteGroup("nope"), ErrNotFound)
	ok(t, s.DeleteProject("web"))
	is(t, s.DeleteProject("web"), ErrNotFound)
	ok(t, s.DeleteGroup("globex"))
}

func rule(kind access.RuleKind, value string, role access.Role) access.Rule {
	return access.Rule{Kind: kind, Provider: "google", Value: value, Role: role}
}

func TestMembersAndRole(t *testing.T) {
	s, _, _ := newStore(t)
	ok(t, s.CreateGroup(Group{ID: "shop", Name: "Shop"}))
	ok(t, s.CreateGroup(Group{ID: "globex", Name: "Globex"}))
	ok(t, s.CreateProject(Project{ID: "web", GroupID: "shop", Name: "Web"}))
	gs, ps := Scope{"group", "shop"}, Scope{"project", "web"}

	u, err := s.UpsertLogin(User{Provider: "google", Issuer: "i", Subject: "1", Email: "Ann@Acme.test",
		EmailUsable: true, Groups: []string{"devs"}})
	ok(t, err)

	r, err := s.Role(u, "web")
	ok(t, err)
	if r != access.None {
		t.Fatalf("role %v", r)
	}

	ok(t, s.AddMember(gs, rule(access.KindIDPGroup, "devs", access.Reader)))
	ok(t, s.AddMember(ps, rule(access.KindEmail, " ANN@acme.test ", access.Admin))) // stored normalized
	ms, err := s.Members(ps)
	ok(t, err)
	if len(ms) != 1 || ms[0].Rule.Value != "ann@acme.test" || ms[0].Scope != ps || ms[0].ID == 0 {
		t.Fatalf("%+v", ms)
	}
	is(t, s.AddMember(ps, rule(access.KindEmail, "ann@acme.test", access.Admin)), ErrExists)
	ok(t, s.AddMember(ps, rule(access.KindEmail, "ann@acme.test", access.Reader))) // different role

	r, _ = s.Role(u, "web")
	if r != access.Admin {
		t.Fatalf("role %v", r)
	}
	gr, err := s.GroupRole(u, "shop")
	ok(t, err)
	if gr != access.Reader {
		t.Fatalf("group role %v", gr)
	}
	gr, _ = s.GroupRole(u, "globex")
	if gr != access.None {
		t.Fatalf("group role %v", gr)
	}

	_, err = s.Role(u, "nope")
	is(t, err, ErrNotFound)
	_, err = s.GroupRole(u, "nope")
	is(t, err, ErrNotFound)
	is(t, s.AddMember(Scope{"project", "nope"}, rule(access.KindEmail, "a@acme.test", access.Reader)), ErrNotFound)
	is(t, s.AddMember(Scope{"group", "nope"}, rule(access.KindEmail, "a@acme.test", access.Reader)), ErrNotFound)
	_, err = s.Members(Scope{"group", "nope"})
	is(t, err, ErrNotFound)
	if err := s.AddMember(Scope{"team", "shop"}, rule(access.KindEmail, "a@acme.test", access.Reader)); err == nil {
		t.Error("unknown scope kind accepted")
	}
	for _, bad := range []access.Rule{
		{Kind: access.KindEmail, Provider: "google", Value: "no-at", Role: access.Reader},
		{Kind: access.KindEmail, Provider: "google", Value: "a@acme.test", Role: access.None},
		{Kind: "x", Provider: "google", Value: "a@acme.test", Role: access.Reader},
	} {
		if err := s.AddMember(ps, bad); err == nil {
			t.Errorf("rule %+v accepted", bad)
		}
	}

	// DeleteMember is scoped: an id from another scope is not found.
	gms, _ := s.Members(gs)
	is(t, s.DeleteMember(ps, gms[0].ID), ErrNotFound)
	ok(t, s.DeleteMember(gs, gms[0].ID))
	is(t, s.DeleteMember(gs, gms[0].ID), ErrNotFound)
}

func TestRoleUsesCurrentUserRow(t *testing.T) {
	s, _, _ := newStore(t)
	ok(t, s.CreateGroup(Group{ID: "shop", Name: "Shop"}))
	ok(t, s.CreateProject(Project{ID: "web", GroupID: "shop", Name: "Web"}))
	ok(t, s.AddMember(Scope{"project", "web"}, rule(access.KindEmail, "ann@acme.test", access.Reader)))
	root := login(t, s, "google", "i", "root", "root@acme.test")
	ok(t, s.SetSysAdmin(root.ID, true))
	ann := login(t, s, "google", "i", "ann", "ann@acme.test")

	stale := ann
	stale.SysAdmin = true // a forged or outdated copy
	stale.Email = "other@acme.test"
	r, err := s.Role(stale, "web")
	ok(t, err)
	if r != access.Reader {
		t.Fatalf("stale copy changed the role: %v", r)
	}

	staleRoot := root                 // copy taken while root was still a sysadmin
	ok(t, s.SetLocalAdmin(localPass)) // otherwise root would be the last admin
	ok(t, s.SetSysAdmin(root.ID, false))
	r, _ = s.Role(staleRoot, "web")
	if r != access.None {
		t.Fatalf("demoted admin still has %v", r)
	}

	ok(t, s.SetDisabled(ann.ID, true))
	r, err = s.Role(ann, "web")
	ok(t, err)
	if r != access.None {
		t.Fatalf("disabled user has %v", r)
	}
	gr, _ := s.GroupRole(ann, "shop")
	if gr != access.None {
		t.Fatalf("disabled user has %v", gr)
	}
	r, err = s.Role(User{ID: "ghost", Provider: "google", Email: "ann@acme.test", EmailUsable: true, SysAdmin: true}, "web")
	ok(t, err)
	if r != access.None {
		t.Fatalf("unknown user has %v", r)
	}
	r, _ = s.Role(User{ID: LocalAdminID, SysAdmin: true}, "web") // configured above
	if r != access.Admin {
		t.Fatalf("local admin has %v", r)
	}
	ok(t, s.SetLocalAdmin(""))
	r, _ = s.Role(User{ID: LocalAdminID, SysAdmin: true}, "web")
	if r != access.None {
		t.Fatalf("unconfigured local admin has %v", r)
	}
}

func TestMoveProjectChangesInheritedRole(t *testing.T) {
	s, _, _ := newStore(t)
	ok(t, s.CreateGroup(Group{ID: "shop", Name: "Shop"}))
	ok(t, s.CreateGroup(Group{ID: "globex", Name: "Globex"}))
	ok(t, s.CreateProject(Project{ID: "web", GroupID: "shop", Name: "Web"}))
	ok(t, s.AddMember(Scope{"group", "shop"}, rule(access.KindEmail, "ann@acme.test", access.Admin)))
	ok(t, s.AddMember(Scope{"group", "globex"}, rule(access.KindEmail, "bob@acme.test", access.Reader)))
	ann := login(t, s, "google", "i", "ann", "ann@acme.test")
	bob := login(t, s, "google", "i", "bob", "bob@acme.test")
	role := func(u User) access.Role {
		r, err := s.Role(u, "web")
		ok(t, err)
		return r
	}
	if role(ann) != access.Admin || role(bob) != access.None {
		t.Fatal("before move")
	}
	ok(t, s.MoveProject("web", "globex"))
	if role(ann) != access.None || role(bob) != access.Reader {
		t.Fatal("after move")
	}
}

func TestDeleteProjectKeepsAuditDropsMembersAndGrants(t *testing.T) {
	s, _, _ := newStore(t)
	ok(t, s.CreateGroup(Group{ID: "shop", Name: "Shop"}))
	ok(t, s.CreateProject(Project{ID: "web", GroupID: "shop", Name: "Web"}))
	ok(t, s.AddMember(Scope{"project", "web"}, rule(access.KindEmail, "ann@acme.test", access.Reader)))
	ok(t, s.SetGrants("web", Grants{Roots: []string{"/srv/logs"}}))
	ok(t, s.Audit(AuditRow{Project: "web", Action: "read"}))
	ok(t, s.DeleteProject("web"))

	var n int
	ok(t, s.db.QueryRow("SELECT count(*) FROM members WHERE scope_kind='project'").Scan(&n))
	if n != 0 {
		t.Fatalf("%d members left", n)
	}
	ok(t, s.db.QueryRow("SELECT count(*) FROM grants").Scan(&n))
	if n != 0 {
		t.Fatalf("%d grants left", n)
	}
	rows, _, err := s.AuditLog("web", 10, 0)
	ok(t, err)
	if len(rows) != 1 {
		t.Fatalf("audit rows %d", len(rows))
	}
	// Re-creating the id starts without the old members.
	ok(t, s.CreateProject(Project{ID: "web", GroupID: "shop", Name: "Web"}))
	ms, _ := s.Members(Scope{"project", "web"})
	if len(ms) != 0 {
		t.Fatal("old members came back")
	}
	is(t, s.DeleteGroup("nope"), ErrNotFound)
	ok(t, s.DeleteProject("web"))
	ok(t, s.AddMember(Scope{"group", "shop"}, rule(access.KindEmail, "ann@acme.test", access.Reader)))
	ok(t, s.DeleteGroup("shop"))
	ok(t, s.db.QueryRow("SELECT count(*) FROM members").Scan(&n))
	if n != 0 {
		t.Fatalf("%d members left after group delete", n)
	}
}

func TestGrants(t *testing.T) {
	s, _, _ := newStore(t)
	ok(t, s.CreateGroup(Group{ID: "shop", Name: "Shop"}))
	ok(t, s.CreateProject(Project{ID: "web", GroupID: "shop", Name: "Web"}))
	g, err := s.Grants("web")
	ok(t, err)
	if len(g.Roots) != 0 || len(g.Containers) != 0 {
		t.Fatalf("%+v", g)
	}
	want := Grants{Roots: []string{"/srv/b", "/srv/a"}, Containers: []string{"web-1", "db"}}
	ok(t, s.SetGrants("web", want))
	g, _ = s.Grants("web")
	if strings.Join(g.Roots, ",") != "/srv/b,/srv/a" || strings.Join(g.Containers, ",") != "web-1,db" {
		t.Fatalf("order lost: %+v", g)
	}
	ok(t, s.SetGrants("web", Grants{Roots: []string{"/x", "/x"}}))
	g, _ = s.Grants("web")
	if len(g.Roots) != 1 || len(g.Containers) != 0 {
		t.Fatalf("%+v", g)
	}
	is(t, s.SetGrants("nope", want), ErrNotFound)
	_, err = s.Grants("nope")
	is(t, err, ErrNotFound)
	if err := s.SetGrants("web", Grants{Roots: []string{""}}); err == nil {
		t.Error("empty root accepted")
	}
	g, _ = s.Grants("web")
	if len(g.Roots) != 1 { // a rejected call changes nothing
		t.Fatalf("%+v", g)
	}
}

func TestAudit(t *testing.T) {
	s, _, _ := newStore(t)
	long := strings.Repeat("é", 3000) // 6000 bytes
	ok(t, s.Audit(AuditRow{User: "u", Project: "web", Action: "read", Args: long}))
	rows, _, err := s.AuditLog("", 10, 0)
	ok(t, err)
	got := rows[0].Args
	const suffix = "…[cut]"
	if !strings.HasSuffix(got, suffix) {
		t.Fatalf("no suffix: %q", got[len(got)-20:])
	}
	body := strings.TrimSuffix(got, suffix)
	if len(got) > 4096 || len(got) < 4094 || strings.Count(body, "é") != len(body)/2 {
		t.Fatalf("body %d bytes", len(body))
	}
	short := strings.Repeat("x", 4096)
	ok(t, s.Audit(AuditRow{Action: "a", Args: short}))
	rows, _, _ = s.AuditLog("", 1, 0)
	if rows[0].Args != short {
		t.Fatal("exact fit was cut")
	}
	ok(t, s.Audit(AuditRow{Action: "a", Args: "bad\xffbyte"}))
	rows, _, _ = s.AuditLog("", 1, 0)
	if !strings.Contains(rows[0].Args, "bad") || strings.Contains(rows[0].Args, "\xff") {
		t.Fatalf("%q", rows[0].Args)
	}
}

// Writers queue for a connection instead of competing for SQLite's lock, where
// the unlucky ones run into the busy timeout.
func TestManyAuditWriters(t *testing.T) {
	s, _, _ := newStore(t)
	if n := s.db.Stats().MaxOpenConnections; n < 1 || n > 8 {
		t.Fatalf("up to %d connections", n)
	}
	const n = 1000
	errs := make(chan error, n)
	for range n {
		go func() { errs <- s.Audit(AuditRow{Action: "a"}) }()
	}
	for range n {
		ok(t, <-errs)
	}
	var got int
	ok(t, s.db.QueryRow("SELECT count(*) FROM audit").Scan(&got))
	if got != n {
		t.Fatalf("%d rows", got)
	}
}

func TestAuditLogPagingAndPurge(t *testing.T) {
	s, clk, _ := newStore(t)
	for i := 0; i < 5; i++ {
		project := "web"
		if i%2 == 1 {
			project = "api"
		}
		ok(t, s.Audit(AuditRow{Project: project, Action: string(rune('a' + i))}))
		clk.add(time.Hour)
	}
	rows, next, err := s.AuditLog("", 2, 0)
	ok(t, err)
	if len(rows) != 2 || rows[0].Action != "e" || rows[1].Action != "d" || next == 0 {
		t.Fatalf("%+v next %d", rows, next)
	}
	rows, next, _ = s.AuditLog("", 2, next)
	if len(rows) != 2 || rows[0].Action != "c" || rows[1].Action != "b" || next == 0 {
		t.Fatalf("%+v next %d", rows, next)
	}
	rows, next, _ = s.AuditLog("", 2, next)
	if len(rows) != 1 || rows[0].Action != "a" || next != 0 {
		t.Fatalf("%+v next %d", rows, next)
	}
	rows, next, _ = s.AuditLog("web", 10, 0)
	if len(rows) != 3 || next != 0 || rows[0].Action != "e" {
		t.Fatalf("%+v", rows)
	}
	rows, next, _ = s.AuditLog("", 5, 0) // exactly the number of rows: no next page
	if len(rows) != 5 || next != 0 {
		t.Fatalf("%d next %d", len(rows), next)
	}
	rows, _, _ = s.AuditLog("", 0, 0)
	if len(rows) != 1 {
		t.Fatalf("limit 0 gave %d", len(rows))
	}
	rows, _, _ = s.AuditLog("", 100000, 0)
	if len(rows) != 5 {
		t.Fatalf("%d", len(rows))
	}
	if !rows[4].Time.Equal(time.Date(2026, 1, 10, 12, 0, 0, 0, time.UTC)) {
		t.Fatalf("time %v", rows[4].Time)
	}

	// Rows a..b are older than 2h after the start; the cut-off row itself stays.
	n, err := s.PurgeAudit(time.Date(2026, 1, 10, 14, 0, 0, 0, time.UTC))
	ok(t, err)
	if n != 2 {
		t.Fatalf("purged %d", n)
	}
	rows, _, _ = s.AuditLog("", 10, 0)
	if len(rows) != 3 || rows[2].Action != "c" {
		t.Fatalf("%+v", rows)
	}
}

func TestAuditLogClampsAtFiveHundred(t *testing.T) {
	s, _, _ := newStore(t)
	tx, err := s.db.Begin()
	ok(t, err)
	for i := 0; i < 510; i++ {
		_, err = tx.Exec("INSERT INTO audit(time,action) VALUES(1,'x')")
		ok(t, err)
	}
	ok(t, tx.Commit())
	rows, next, err := s.AuditLog("", 100000, 0)
	ok(t, err)
	if len(rows) != 500 || next == 0 {
		t.Fatalf("%d next %d", len(rows), next)
	}
}

func TestTwoHandlesConcurrently(t *testing.T) {
	clk := &clock{t: time.Date(2026, 1, 10, 12, 0, 0, 0, time.UTC)}
	path := filepath.Join(t.TempDir(), "hub.db")
	s1, err := Open(path, clk.now)
	ok(t, err)
	defer s1.Close()
	s2, err := Open(path, clk.now)
	ok(t, err)
	defer s2.Close()

	a := login(t, s1, "g", "i", "a", "a@acme.test")
	b := login(t, s1, "g", "i", "b", "b@acme.test")
	ok(t, s1.SetSysAdmin(a.ID, true))
	ok(t, s1.SetSysAdmin(b.ID, true))
	ok(t, s1.CreateGroup(Group{ID: "shop", Name: "Shop"}))

	var wg sync.WaitGroup
	errs := make(chan error, 200)
	// Two processes demote the two admins at once: exactly one may succeed.
	var demote [2]error
	wg.Add(2)
	go func() { defer wg.Done(); demote[0] = s1.SetSysAdmin(a.ID, false) }()
	go func() { defer wg.Done(); demote[1] = s2.SetSysAdmin(b.ID, false) }()
	wg.Wait()
	okCount := 0
	for _, e := range demote {
		switch {
		case e == nil:
			okCount++
		case !errors.Is(e, ErrLastAdmin):
			t.Fatalf("unexpected %v", e)
		}
	}
	if okCount != 1 {
		t.Fatalf("%d demotions succeeded, want 1", okCount)
	}
	admins := 0
	us, _ := s1.Users()
	for _, u := range us {
		if u.SysAdmin {
			admins++
		}
	}
	if admins != 1 {
		t.Fatalf("%d sysadmins left", admins)
	}

	for i, s := range []*Store{s1, s2} {
		s := s
		for j := 0; j < 20; j++ {
			i, j := i, j
			wg.Add(1)
			go func() {
				defer wg.Done()
				id := string(rune('a'+i)) + string(rune('a'+j))
				if err := s.CreateProject(Project{ID: "p-" + id, GroupID: "shop", Name: id}); err != nil {
					errs <- err
				}
				if err := s.Audit(AuditRow{Action: id}); err != nil {
					errs <- err
				}
				if _, err := s.UpsertLogin(User{Provider: "g", Issuer: "i", Subject: id, Email: id + "@acme.test"}); err != nil {
					errs <- err
				}
			}()
		}
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	ps, _ := s1.Projects()
	if len(ps) != 40 {
		t.Fatalf("%d projects", len(ps))
	}
	rows, _, _ := s2.AuditLog("", 500, 0)
	if len(rows) != 40 {
		t.Fatalf("%d audit rows", len(rows))
	}
}

func TestProjectAuditStartsWithTheProject(t *testing.T) {
	s, clk, _ := newStore(t)
	add := func(project, token, action string) {
		t.Helper()
		ok(t, s.Audit(AuditRow{Project: project, Token: token, Action: action}))
	}
	want := func(actions ...string) {
		t.Helper()
		rows, _, err := s.ProjectAudit("shop", 100, 0)
		ok(t, err)
		var got []string
		for _, r := range rows {
			got = append(got, r.Action)
		}
		if !reflect.DeepEqual(got, actions) {
			t.Errorf("rows %q, want %q", got, actions)
		}
	}
	create := func() { t.Helper(); ok(t, s.CreateProject(Project{ID: "shop", GroupID: "g", Name: "Shop"})) }
	ok(t, s.CreateGroup(Group{ID: "g", Name: "G"}))
	is(t, second(s.ProjectAudit("shop", 100, 0)), ErrNotFound)
	is(t, second(s.ProjectAudit("", 100, 0)), ErrNotFound)

	create()
	add("shop", "laptop", "old call")
	add("shop", "", ActionProjectCreate)
	want(ActionProjectCreate, "old call")
	ok(t, s.DeleteProject("shop"))
	is(t, second(s.ProjectAudit("shop", 100, 0)), ErrNotFound)

	// No row tells of the deletion or the creation: writing them has failed.
	create()
	want()
	add("shop", "", ActionProjectDelete) // the row of the deletion came late
	want()
	add("blog", "", ActionProjectCreate)
	add("shop", "laptop", ActionProjectDelete) // a plugin's tool of that name
	add("shop", "laptop", "new call")
	want("new call", ActionProjectDelete)
	if rows, _, err := s.ProjectAudit("shop", 100, 3); err != nil || rows != nil {
		t.Errorf("rows before the creation: %v %v", rows, err)
	}

	// The rows after a purge of all of them are still those of the project.
	clk.add(48 * time.Hour)
	if n, err := s.PurgeAudit(clk.now()); err != nil || n != 6 {
		t.Fatal(n, err)
	}
	add("shop", "laptop", "after the purge")
	want("after the purge")
}

func second[A, B any](_ A, _ B, err error) error { return err }

// A database of the first schema keeps its data, and the audit log of its
// projects starts where it did.
func TestMigrateFromSchema1(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hub.db")
	db, err := sql.Open("sqlite", path)
	ok(t, err)
	for _, q := range []string{schemaV1, "PRAGMA user_version = 1",
		"INSERT INTO groups VALUES('g', 'G')",
		"INSERT INTO projects(id, group_id, name) VALUES('shop', 'g', 'Shop'), ('blog', 'g', 'Blog')",
		"INSERT INTO grants VALUES('shop', 'root', 0, '/logs')",
		`INSERT INTO audit(id, project, token, action, time, args) VALUES
			(3, 'shop', 't', 'old call', 1, ''), (4, 'shop', '', 'project delete', 1, ''), (5, 'shop', '', 'project create', 1, ''),
			(6, 'shop', 't', 'project create', 1, ''), (7, 'blog', 't', 'call', 2, 'x'), (9, 'shop', 't', 'new call', 1, '')`,
	} {
		_, err := db.Exec(q)
		ok(t, err)
	}
	ok(t, db.Close())
	for range 2 { // the second time there is nothing to do
		s, err := Open(path, time.Now)
		ok(t, err)
		for project, want := range map[string][]string{"shop": {"new call", "project create", "project create"}, "blog": {"call"}} {
			rows, _, err := s.ProjectAudit(project, 10, 0)
			ok(t, err)
			var got []string
			for _, r := range rows {
				got = append(got, r.Action)
			}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("%s: %q, want %q", project, got, want)
			}
		}
		rows, _, err := s.AuditLog("", 100, 0)
		if err != nil || len(rows) != 6 || rows[1].Args != "x" || rows[1].Time.Unix() != 2 {
			t.Errorf("audit rows %+v %v", rows, err)
		}
		if g, err := s.Grants("shop"); err != nil || !reflect.DeepEqual(g.Roots, []string{"/logs"}) {
			t.Errorf("grants %+v %v", g, err)
		}
		ok(t, s.Close())
	}
}

func TestHasToken(t *testing.T) {
	s, _, _ := newStore(t)
	secret, _, err := s.CreateToken(login(t, s, "acme", "https://id.example", "ann", "ann@acme.example").ID, "laptop", 30)
	if err != nil {
		t.Fatal(err)
	}
	if !HasToken([]byte("use " + secret + ".")) {
		t.Error("a token was not found")
	}
	for _, text := range []string{"", "mlv_", "mlv_...", "mlv_" + "my_token", secret[4:]} {
		if HasToken([]byte(text)) {
			t.Errorf("%q is taken for a token", text)
		}
	}
}
