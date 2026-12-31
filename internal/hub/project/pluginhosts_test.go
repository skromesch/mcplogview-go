package project

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"

	"github.com/skromesch/mcplogview-go/internal/config"
	"github.com/skromesch/mcplogview-go/internal/logs"
)

func TestPluginSSHTarget(t *testing.T) {
	e := newEnv(t)
	e.write(e.p.Config(), `{"plugins":[
		{"name":"a","allow":["ssh"],"ssh":{"user":"u","identityFile":"ssh/keys/id","allowedCIDRs":["10.0.0.0/24","fd00::/8"]}},
		{"name":"a","allow":["ssh"],"ssh":{"user":"u","identityFile":"ssh/keys/id","allowedCIDRs":["10.1.0.0/24"]}},
		{"Name":"b","enabled":false,"allow":["ssh"],"ssh":{"user":"u","identityFile":"ssh/keys/id","port":2222,"allowedCIDRs":["10.0.0.5/32"]}},
		{"name":"unused","ssh":{"user":"u","identityFile":"ssh/keys/id","allowedCIDRs":["10.0.0.0/24"]}},
		{"name":"keyless","allow":["ssh"],"ssh":{"user":"u","identityFile":"ssh/keys/none","allowedCIDRs":["10.0.0.0/24"]}},
		{"name":3}]}`)
	f, err := ReadPlugins(e.p, e.g)
	e.must(err)
	var got []string
	for _, name := range []string{"a", "b", "unused", "keyless", "", "nope"} {
		got = append(got, fmt.Sprint(f.FindSSH(name)))
	}
	if s := strings.Join(got, " "); s != "0 2 -1 -1 -1 -1" {
		t.Fatalf("found %s", s)
	}
	for host, want := range map[string]int{"10.0.0.5": 22, "10.0.0.255": 22, "10.1.0.5": 0, "fd00::1": 0, "010.0.0.5": 0, "web1": 0, "": 0} {
		if port, ok := f.Entries[0].SSHTarget(host); port != want || ok != (want != 0) {
			t.Errorf("%q: %d %t", host, port, ok)
		}
	}
	if port, ok := f.Entries[2].SSHTarget("10.0.0.5"); port != 2222 || !ok {
		t.Errorf("port %d %t", port, ok)
	}
	if _, ok := f.Entries[4].SSHTarget("10.0.0.5"); ok {
		t.Error("a refused plugin has a target")
	}
}

func TestOtherKnownHosts(t *testing.T) {
	e := newEnv(t)
	pub := func() ssh.PublicKey { return newSigner(t, "").PublicKey() }
	key := func(k ssh.PublicKey) string {
		return " " + strings.TrimSpace(string(ssh.MarshalAuthorizedKey(k))) + "\n"
	}
	// The names hashed as ssh-keygen -H does.
	hashed := func(name string) string { return knownhosts.HashHostname(knownhosts.Normalize(name)) }
	bad := pub()
	e.write(e.p.KnownHosts(), "# note\n\n10.0.0.1,Shop.Example"+key(pub())+"10.0.0.1"+key(pub())+"[10.0.0.2]:2222"+key(pub())+
		"10.0.0.9"+key(pub())+hashed("10.0.0.9")+key(pub())+ // both of a host that is listed
		"10.0.0.3 ssh-ed25519 damaged\n10.0.0.4"+key(bad)+
		hashed("10.0.0.8")+key(pub())+"10.1.*,10.0.0.6"+key(pub())+"!10.0.0.7,10.2.0.?"+key(pub())+"-x"+key(pub())+"@revoked 10.0.0.4"+key(bad)+"@cert-authority *"+key(pub()))
	k, err := ReadKnownHosts(e.p)
	e.must(err)
	hosts, hidden := k.Others([]HostAddr{{"10.0.0.9", 0}})
	if want := []HostAddr{{"10.0.0.1", 22}, {"shop.example", 22}, {"10.0.0.2", 2222}, {"10.0.0.4", 22}, {"10.0.0.6", 22}}; !reflect.DeepEqual(hosts, want) || hidden != 6 {
		t.Errorf("%v, %d hidden", hosts, hidden)
	}
	if len(k.Keys("10.0.0.4", 22)) != 0 {
		t.Error("a revoked key is trusted")
	}
	if hosts, hidden := (KnownHosts{}).Others(nil); len(hosts) != 0 || hidden != 0 {
		t.Errorf("empty: %v %d", hosts, hidden)
	}
}

func TestHostKeyErrorForAgents(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no sh")
	}
	exit := func(code int, text string) error {
		return fmt.Errorf("%w: %s", exec.Command("sh", "-c", fmt.Sprint("exit ", code)).Run(), text)
	}
	const (
		unknown = "No ED25519 host key is known for 10.0.0.5 and you have requested strict checking.\r\nHost key verification failed."
		changed = "@@@\nAdd correct host key in /data/projects/shop/ssh/known_hosts\nHost key for [10.0.0.5]:2222 has changed and you have requested strict checking.\nHost key verification failed."
		revoked = "The ED25519 host key for 10.0.0.5 is marked as revoked.\nHost key verification failed."
	)
	for _, c := range []struct {
		port, code int
		text, want string // "" for the error as it is
	}{
		{22, 255, unknown, "not approved"}, {0, 255, unknown, "not approved"}, {2222, 255, changed, "has changed"}, {22, 255, revoked, "system administrator"},
		{2222, 255, unknown, ""}, {22, 255, changed, ""}, {22, 1, unknown, ""}, {22, 255, "No ED25519 host key is known for 10.0.0.50 and you", ""}, {22, 255, "Connection refused", ""},
	} {
		in := exit(c.code, c.text)
		out := hostKeyError(config.Source{Host: "10.0.0.5", Port: c.port}, in)
		if c.want == "" {
			if out != in {
				t.Errorf("%+v: %v", c, out)
			}
			continue
		}
		var ee *exec.ExitError
		if !strings.Contains(out.Error(), c.want) || strings.Contains(out.Error(), "/") || strings.Contains(out.Error(), "@") || !errors.As(out, &ee) || ee.ExitCode() != 255 {
			t.Errorf("%+v: %v", c, out)
		}
	}
	if hostKeyError(config.Source{}, nil) != nil {
		t.Error("an error out of nothing")
	}
}

func TestPluginErrorsNameNoPathOfTheHub(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no sh")
	}
	src := config.Source{Host: "10.0.0.5", IdentityFile: "/real/hub/projects/shop/ssh/keys/deploy", KnownHostsFile: "/srv/hub/projects/shop/ssh/known_hosts", MuxDir: "/tmp/mlvhub-1"}
	for _, c := range []struct {
		code     int
		in, want string
	}{
		{255, "Load key \"/real/hub/projects/shop/ssh/keys/deploy\": bad\r\nu@10.0.0.5: Permission denied (publickey).", "exit status 255: u@10.0.0.5: Permission denied (publickey)."},
		{255, "Bad owner or permissions on /etc/x", "exit status 255"},
		{255, "ssh: connect to host 10.0.0.5 port 22: Connection refused", "exit status 255: ssh: connect to host 10.0.0.5 port 22: Connection refused"},
		{1, "ControlSocket /tmp/mlvhub-1/ab already exists\ncat: /var/log/x: No such file\n  at /srv/hub/hub.db", "exit status 1: cat: /var/log/x: No such file"},
		{1, "/srv/hub/projects/shop/ssh/known_hosts", "exit status 1"},
	} {
		in := fmt.Errorf("%w: %s", exec.Command("sh", "-c", fmt.Sprint("exit ", c.code)).Run(), c.in)
		out := pluginError(src, in)
		var ee *exec.ExitError
		if out.Error() != c.want || !errors.As(out, &ee) || ee.ExitCode() != c.code {
			t.Errorf("%q: %q", c.in, out)
		}
	}
	for _, err := range []error{nil, logs.ErrOutputTooLarge, &logs.RemoteFileNotFoundError{Path: "/home/x/.ssh/y"}} {
		if out := pluginError(src, err); out != err {
			t.Errorf("%v became %v", err, out)
		}
	}
}

// Only with status 255 is the text ssh's own. Otherwise the remote command wrote
// most of it, and the hub's data folder may have the name of a remote one.
func TestLinesWithoutHubPaths(t *testing.T) {
	for _, data := range []string{"/data", "/srv/hub"} {
		root := data + "/projects/shop"
		src := config.Source{Host: "10.0.0.5", IdentityFile: "/real/keys/deploy", KnownHostsFile: root + "/ssh/known_hosts", MuxDir: "/tmp/mlvhub-1"}
		keep := func(own, want bool, lines ...string) {
			t.Helper()
			for _, l := range lines {
				if got := len(LinesWithoutHubPaths(l+"\n", own, src, data)) == 1; got != want {
					t.Errorf("%s, own %t, %q: kept %t, want %t", data, own, l, got, want)
				}
			}
		}
		remote := []string{"cat: /data/logs/app.log: No such file or directory", "grep: /srv/database/x.log: Permission denied", "cat: /var/log/x: Permission denied",
			"cat: /srv" + root + "/x: No such file", "ls: " + data + "/projects-old/x: No such file", "ls: " + data + "/hub.dbx", "ls: " + data + "/hub.logs/x", "ls: /tmp/mlvhub-12/x", "ls: /real/keys/deploy2"}
		keep(false, true, remote...)
		keep(true, false, remote...)
		hub := []string{"see " + root + "/mcplogview.json", "Load key \"" + root + "/ssh/keys/deploy\": bad", "ls: " + data + "/projects: x", data + "/projects", "file://" + root + "/x",
			"open " + data + "/hub.db: x", "open " + data + "/hub.db-wal", "open " + data + "/hub.db-shm", "in " + data + "/hub.log", "in " + data + "/hub.log.2",
			"Load key \"/real/keys/deploy\": bad", "add to (" + src.KnownHostsFile + ").", "ControlSocket /tmp/mlvhub-1/ab already exists", "ControlPath=/tmp/mlvhub-1"}
		keep(false, false, hub...)
		keep(true, false, hub...)
	}
	// The folder may be a link, and ssh gets some paths resolved.
	real := t.TempDir()
	link := filepath.Join(t.TempDir(), "data")
	if err := os.Symlink(real, link); err != nil {
		t.Skip("no symlinks:", err)
	}
	real, err := filepath.EvalSymlinks(real)
	if err != nil {
		t.Fatal(err)
	}
	if out := LinesWithoutHubPaths("x "+real+"/projects/shop/y\nx "+link+"/hub.log\nrest", false, config.Source{}, link); len(out) != 1 || out[0] != "rest" {
		t.Errorf("%q", out)
	}
}

// The file is parsed once, not once per host: twice the hosts may cost about
// twice the work, which allocations count without a clock.
func TestKnownHostsAreParsedOnce(t *testing.T) {
	e := newEnv(t)
	key := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(newSigner(t, ssh.KeyAlgoED25519).PublicKey())))
	work := func(n int) float64 {
		var b strings.Builder
		for i := range n {
			fmt.Fprintf(&b, "host%d.example %s\n", i, key)
		}
		e.write(e.p.KnownHosts(), b.String())
		return testing.AllocsPerRun(1, func() {
			k, err := ReadKnownHosts(e.p)
			e.must(err)
			if _, others, _, _ := k.Trusted(nil, n); len(others) != n || len(others[n-1].Keys) != 1 {
				t.Fatalf("%d hosts", len(others))
			}
		})
	}
	if one, two := work(100), work(200); two > 2.5*one {
		t.Errorf("%v allocations for 100 hosts, %v for 200", one, two)
	}
}

// A host gets its keys from every kind of line that names it, in their order.
func TestKnownHostsOfAllKinds(t *testing.T) {
	e := newEnv(t)
	var keys []string
	for range 5 {
		keys = append(keys, strings.TrimSpace(string(ssh.MarshalAuthorizedKey(newSigner(t, ssh.KeyAlgoED25519).PublicKey()))))
	}
	const host = "web.example"
	e.write(e.p.KnownHosts(), "*.example,!db.example "+keys[0]+"\n"+
		knownhosts.HashHostname(host)+" "+keys[1]+"\nWEB.example,web.example,10.0.0.5 "+keys[2]+"\n"+
		"@revoked *.example "+keys[3]+"\nweb.example "+keys[3]+"\ndb.example "+keys[4]+"\n")
	k, err := ReadKnownHosts(e.p)
	e.must(err)
	list := func(host string) (out []string) {
		for _, h := range k.Keys(host, 22) {
			out = append(out, strings.TrimPrefix(h.Line, host+" "))
		}
		return out
	}
	eq(t, list(host), keys[:3])
	eq(t, list("db.example"), keys[4:])
	eq(t, list("10.0.0.5"), keys[2:3])
	eq(t, list("other.example"), keys[:1])
	hosts, hidden := k.Others([]HostAddr{{host, 0}})
	eq(t, hosts, []HostAddr{{"10.0.0.5", 22}, {"db.example", 22}})
	eq(t, hidden, 2)
}
