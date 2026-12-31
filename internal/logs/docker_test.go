package logs

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/skromesch/mcplogview-go/internal/config"
)

func dockerSrc() config.Source {
	return config.Source{Type: config.SourceDocker, ID: "d", Label: "D", Container: "my-api"}
}

func withLocal(t *testing.T, fn func(script string) ([]byte, error)) {
	t.Helper()
	old := localRun
	localRun = func(_ context.Context, script string) ([]byte, error) { return fn(script) }
	t.Cleanup(func() { localRun = old })
}

const (
	t1 = "2026-10-17T10:00:00.000000001Z"
	t2 = "2026-10-17T10:00:00.000000002Z"
	t3 = "2026-10-17T10:00:01.500000000Z"
)

// fakeDocker answers the scripts of ReadDocker like the daemon would.
type fakeDocker struct {
	id, log string
	// filter: the daemon leaves out every line older than --since, else only
	// those before the first one that is not.
	filter bool
	reads  int
}

var dockerArgs = regexp.MustCompile(`SINCE='([^']*)'; EXPECT='([^']*)'; START=(\d+);`)
var dockerHead = regexp.MustCompile(`head -n (\d+) `)

func (d *fakeDocker) install(t *testing.T) {
	withLocal(t, func(script string) ([]byte, error) {
		d.reads++
		m := dockerArgs.FindStringSubmatch(script)
		if m == nil {
			t.Fatalf("script: %s", script)
		}
		since, start := m[1], m[3]
		if m[2] != "" && m[2] != d.id {
			since, start = "", "1"
		}
		var from time.Time
		if since != "" {
			var err error
			if from, err = time.Parse(time.RFC3339Nano, since); err != nil {
				t.Fatal(err)
			}
		}
		text, on := "", false
		var b strings.Builder
		for _, l := range strings.SplitAfter(d.log, "\n") {
			ts, _, _ := splitTimestamp(l)
			if !ts.Before(from) {
				on = true
			} else if d.filter {
				continue
			}
			if on {
				b.WriteString(l)
			}
		}
		text = b.String()
		skip, _ := strconv.Atoi(start)
		text = text[min(skip-1, len(text)):]
		if m := dockerHead.FindStringSubmatch(script); m != nil {
			n, _ := strconv.Atoi(m[1])
			ls := strings.SplitAfter(text, "\n")
			text = strings.Join(ls[:min(n, len(ls))], "")
		}
		return []byte(dockerIDPrefix + d.id + "\n" + text[:min(len(text), maxSSHBytes)]), nil
	})
}

// drain reads until EOF and returns everything; it fails when reading does not
// get on.
func drain(t *testing.T, cursor string, maxLines int) (all []string, last string) {
	t.Helper()
	for {
		r, err := ReadDocker(context.Background(), dockerSrc(), cursor, maxLines)
		if err != nil {
			t.Fatal(err)
		}
		if len(r.Lines) == 0 && !r.EOF {
			t.Fatalf("no progress after %d lines", len(all))
		}
		all = append(all, r.Lines...)
		cursor = r.Cursor
		if len(all) > 20000 {
			t.Fatal("reads without end")
		}
		if r.EOF {
			return all, cursor
		}
	}
}

func wantText(t *testing.T, got []string, want string) {
	t.Helper()
	if g := strings.Join(got, "\n") + "\n"; g != want {
		t.Fatalf("got %d lines, want %d", len(got), strings.Count(want, "\n"))
	}
}

func TestReadDockerPagingWithSharedTimestamps(t *testing.T) {
	d := &fakeDocker{id: "id1", log: t1 + " a\n" + t1 + " b\n" + t2 + " c\n" + t3 + " d\n"}
	d.install(t)
	r1, err := ReadDocker(context.Background(), dockerSrc(), "", 1)
	if err != nil || len(r1.Lines) != 1 || r1.Lines[0] != t1+" a" || r1.EOF {
		t.Fatalf("page1: %+v %v", r1, err)
	}
	r2, _ := ReadDocker(context.Background(), dockerSrc(), r1.Cursor, 2)
	if got := strings.Join(r2.Lines, "|"); got != t1+" b|"+t2+" c" || r2.EOF {
		t.Fatalf("page2 must continue inside the shared timestamp: %q", got)
	}
	r3, _ := ReadDocker(context.Background(), dockerSrc(), r2.Cursor, 10)
	if got := strings.Join(r3.Lines, "|"); got != t3+" d" || !r3.EOF {
		t.Fatalf("page3: %q eof=%v", got, r3.EOF)
	}
	r4, _ := ReadDocker(context.Background(), dockerSrc(), r3.Cursor, 10)
	if len(r4.Lines) != 0 || !r4.EOF || r4.Lines == nil {
		t.Fatalf("nothing new: %+v", r4)
	}
}

// A burst within one instant used to be read in a circle.
func TestReadDockerBurst(t *testing.T) {
	bursts := map[string]func(i int) string{
		"times differ":   func(i int) string { return fmt.Sprintf("2026-10-17T10:00:00.%09dZ line %d\n", i, i) },
		"one time":       func(i int) string { return fmt.Sprintf("%s line %d\n", t1, i) },
		"one time, text": func(int) string { return t1 + " same\n" },
		"times go back":  func(i int) string { return fmt.Sprintf("2026-10-17T10:00:00.%09dZ line %d\n", (i^3)*1000, i) },
		"longer than 1 s": func(i int) string {
			return fmt.Sprintf("2026-10-17T10:00:%02d.%03d000000Z line %d\n", i/200, i%200*5, i)
		},
	}
	for name, line := range bursts {
		for _, filter := range []bool{false, true} {
			var b strings.Builder
			for i := 0; i < 1000; i++ {
				b.WriteString(line(i))
			}
			d := &fakeDocker{id: "id1", log: b.String(), filter: filter}
			d.install(t)
			for _, maxLines := range []int{1, 100, 500} {
				t.Run(fmt.Sprintf("%s/filter=%v/%d", name, filter, maxLines), func(t *testing.T) {
					d.log, d.reads = b.String(), 0
					got, cursor := drain(t, "", maxLines)
					wantText(t, got, d.log)
					if want := 1000/maxLines + 1; d.reads > want {
						t.Errorf("%d reads, want at most %d", d.reads, want)
					}
					// what comes later is read, too, and nothing again
					const more = "2026-10-17T10:00:09.000000000Z more\n"
					want := t1 + " late\n" + more
					d.log += want
					if filter && name == "longer than 1 s" {
						want = more // seconds late: the daemon itself leaves it out
					}
					got, _ = drain(t, cursor, maxLines)
					wantText(t, got, want)
				})
			}
		}
	}
}

// oldCursor is what versions before the exact position gave out after the
// first n lines of the log.
func oldCursor(log string, n int) string {
	ls := strings.Split(strings.TrimSuffix(log, "\n"), "\n")[:n]
	c := struct {
		Source string `json:"source"`
		ID     string `json:"id"`
		TS     string `json:"ts"`
		Recent string `json:"recent"`
	}{Source: "docker::my-api", ID: "id1"}
	for _, l := range ls {
		if _, ts, _ := splitTimestamp(l); ts > c.TS {
			c.TS = ts
		}
		c.Recent += lineHash(l)
	}
	c.Recent = c.Recent[max(0, len(c.Recent)-recentMax*hashLen):]
	return encodeCursor(c)
}

func TestReadDockerOldCursor(t *testing.T) {
	var burst, slow strings.Builder
	for i := 0; i < 1000; i++ {
		fmt.Fprintf(&burst, "2026-10-17T10:00:00.%09dZ line %d\n", i, i)
		fmt.Fprintf(&slow, "2026-10-17T10:%02d:%02d.000000000Z line %d\n", i/60, i%60, i)
	}
	for name, log := range map[string]string{"burst": burst.String(), "slow": slow.String()} {
		for _, n := range []int{1, 63, 64, 163, 700, 1000} {
			t.Run(fmt.Sprintf("%s/%d", name, n), func(t *testing.T) {
				(&fakeDocker{id: "id1", log: log}).install(t)
				want := strings.Join(strings.SplitAfter(log, "\n")[n:], "")
				got, _ := drain(t, oldCursor(log, n), 100)
				if want == "" && len(got) == 0 {
					return
				}
				wantText(t, got, want)
			})
		}
	}
}

// The daemon drops its oldest log file: positions in the text shift.
func TestReadDockerAfterLogRotation(t *testing.T) {
	var b strings.Builder
	for i := 0; i < 1000; i++ {
		fmt.Fprintf(&b, "2026-10-17T10:00:00.%09dZ line %d\n", i, i)
	}
	d := &fakeDocker{id: "id1", log: b.String()}
	d.install(t)
	r, err := ReadDocker(context.Background(), dockerSrc(), "", 500)
	if err != nil {
		t.Fatal(err)
	}
	for _, dropped := range []int{10, 490, 700} {
		d.log = strings.Join(strings.SplitAfter(b.String(), "\n")[dropped:], "")
		got, _ := drain(t, r.Cursor, 100)
		wantText(t, got, strings.Join(strings.SplitAfter(b.String(), "\n")[max(500, dropped):], ""))
	}
}

// When none of the delivered lines is left, a long log must not be read to its
// end in search of them.
func TestReadDockerLinesGoneFromALongLog(t *testing.T) {
	stamp := func(ms int) string {
		return time.Date(2026, 10, 17, 10, 0, 0, ms*1e6, time.UTC).Format("2006-01-02T15:04:05.000000000Z")
	}
	var before strings.Builder
	for i := 0; i < 100; i++ {
		fmt.Fprintf(&before, "%s line %d\n", stamp(i), i)
	}
	// Undelivered lines around the newest delivered one (99 ms), then 20 MiB.
	near := stamp(99) + " same time\n" + stamp(40) + " late\n" + stamp(100) + " newer\n" + stamp(50) + " later still\n"
	long := near + strings.Repeat(stamp(5000)+" "+strings.Repeat("x", 1000)+"\n", 20<<10)

	d := &fakeDocker{id: "id1", log: before.String()}
	d.install(t)
	r, err := ReadDocker(context.Background(), dockerSrc(), "", 500)
	if err != nil || len(r.Lines) != 100 {
		t.Fatalf("%d lines, %v", len(r.Lines), err)
	}
	for name, cursor := range map[string]string{"new": r.Cursor, "old": oldCursor(before.String(), 100)} {
		d.log, d.reads = long, 0
		got, err := ReadDocker(context.Background(), dockerSrc(), cursor, 5)
		if err != nil {
			t.Fatal(err)
		}
		if d.reads > 3 {
			t.Errorf("%s cursor: %d calls", name, d.reads)
		}
		if g := strings.Join(got.Lines[:4], "\n") + "\n"; g != near {
			t.Errorf("%s cursor: %q", name, g)
		}
	}
}

// Output without a newline at its end is delivered at once and only once.
func TestReadDockerUnfinishedAndHugeLines(t *testing.T) {
	d := &fakeDocker{id: "id1", log: t1 + " a\n" + t2 + " Password:"}
	d.install(t)
	got, cursor := drain(t, "", 10)
	wantText(t, got, d.log+"\n")
	d.log += " ok\n" + t3 + " b\n"
	got, _ = drain(t, cursor, 10)
	wantText(t, got, " ok\n"+t3+" b\n")

	d.log = t1 + " " + strings.Repeat("x", maxSSHBytes+100) + "\n" + t2 + " b\n"
	got, _ = drain(t, "", 10)
	if len(got) != 3 || strings.Join(got[:2], "")+"\n"+got[2]+"\n" != d.log {
		t.Fatalf("huge line: %d lines", len(got))
	}
}

func TestReadDockerCursorFromOtherContainerOrIncarnationIsIgnored(t *testing.T) {
	withLocal(t, func(script string) ([]byte, error) {
		id := "id1"
		if strings.Contains(script, "EXPECT='id1'") {
			id = "id2" // container was recreated
		}
		return []byte("__MCPLOGVIEW_DOCKER_ID__:" + id + "\n" + t1 + " a\n" + t2 + " b\n"), nil
	})
	r1, _ := ReadDocker(context.Background(), dockerSrc(), "", 10)
	r2, _ := ReadDocker(context.Background(), dockerSrc(), r1.Cursor, 10)
	if len(r2.Lines) != 2 {
		t.Fatalf("recreated container must restart from the beginning: %+v", r2)
	}

	other := dockerSrc()
	other.Container = "other"
	r3, _ := ReadDocker(context.Background(), other, r1.Cursor, 10)
	if len(r3.Lines) != 2 {
		t.Fatalf("foreign cursor must be ignored: %+v", r3)
	}
}

func TestReadDockerErrors(t *testing.T) {
	cases := []struct {
		name, out string
		check     func(error) bool
	}{
		{"missing", "__MCPLOGVIEW_ERR__:inspect:Error: No such container: my-api\n", func(e error) bool {
			var nf *ContainerNotFoundError
			return errors.As(e, &nf)
		}},
		{"no docker", "__MCPLOGVIEW_ERR__:nodocker\n", func(e error) bool {
			var de *DockerError
			return errors.As(e, &de) && strings.Contains(de.Msg, "docker CLI not found")
		}},
		{"daemon down", "__MCPLOGVIEW_ERR__:inspect:Cannot connect to the Docker daemon\n", func(e error) bool {
			var de *DockerError
			return errors.As(e, &de) && strings.Contains(de.Msg, "Cannot connect")
		}},
		{"garbage", "hello\n", func(e error) bool {
			var iv *InvalidSSHResponseError
			return errors.As(e, &iv)
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var runErr error
			if strings.Contains(c.out, "__MCPLOGVIEW_ERR__") {
				runErr = errors.New("exit status 12")
			}
			withLocal(t, func(string) ([]byte, error) { return []byte(c.out), runErr })
			if _, err := ReadDocker(context.Background(), dockerSrc(), "", 1); err == nil || !c.check(err) {
				t.Fatalf("got %v", err)
			}
		})
	}
}

func TestDockerRemoteGoesThroughSSH(t *testing.T) {
	src := dockerSrc()
	src.Host, src.User = "prod", "ubuntu"
	var args []string
	withSSH(t, func(a []string) ([]byte, error) {
		args = a
		return []byte("__MCPLOGVIEW_DOCKER_ID__:x\n" + t1 + " hi\n"), nil
	})
	r, err := ReadChunk(context.Background(), src, "", 10)
	if err != nil || len(r.Lines) != 1 {
		t.Fatalf("%+v %v", r, err)
	}
	joined := strings.Join(args, " ")
	if !strings.Contains(joined, "ubuntu@prod") || strings.Contains(joined, "-p ") || strings.Contains(joined, "-i ") {
		t.Fatalf("unset port/identity must be left to ssh config: %s", joined)
	}
	if !strings.Contains(joined, "docker container inspect") {
		t.Fatalf("%s", joined)
	}
}

func TestDockerScriptQuotesUntrustedValues(t *testing.T) {
	s := dockerScript("a'b", "", "", 0, 10, false)
	if !strings.Contains(s, `'a'\''b'`) {
		t.Fatalf("container name must be shell-quoted: %s", s)
	}
}

func TestListDirRemoteParsing(t *testing.T) {
	withSSH(t, func([]string) ([]byte, error) { return []byte("syslog\nnginx/\nauth.log\napt/\n"), nil })
	got, err := ListDir(config.Source{Host: "h"}, "/var/log")
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range got {
		names = append(names, fmt.Sprintf("%s:%v", e.Name, e.IsDir))
	}
	if strings.Join(names, ",") != "apt:true,nginx:true,auth.log:false,syslog:false" {
		t.Fatalf("%v", names)
	}
}

// ---- real Docker -----------------------------------------------------------

func requireDocker(t *testing.T) {
	t.Helper()
	if err := exec.Command("docker", "info").Run(); err != nil {
		t.Skip("docker not available")
	}
	if err := exec.Command("docker", "image", "inspect", "alpine:latest").Run(); err != nil {
		t.Skip("alpine:latest not present locally")
	}
}

func startTicker(t *testing.T, name string) {
	t.Helper()
	_ = exec.Command("docker", "rm", "-f", name).Run()
	out, err := exec.Command("docker", "run", "-d", "--name", name, "alpine:latest", "sh", "-c",
		`i=0; while true; do echo "tick $i"; echo "err $i" >&2; i=$((i+1)); sleep 0.1; done`).CombinedOutput()
	if err != nil {
		t.Fatalf("docker run: %v %s", err, out)
	}
	t.Cleanup(func() { _ = exec.Command("docker", "rm", "-f", name).Run() })
}

func TestRealDockerCursorNoLossNoDuplicates(t *testing.T) {
	requireDocker(t)
	name := "mcplogview-it-" + strconv.Itoa(time.Now().Nanosecond())
	startTicker(t, name)
	src := config.Source{Type: config.SourceDocker, ID: "it", Label: "IT", Container: name}

	if err := Probe(src); err != nil {
		t.Fatalf("probe: %v", err)
	}
	time.Sleep(1200 * time.Millisecond)

	var all []string
	cursor := ""
	for round := 0; round < 3; round++ {
		for i := 0; i < 50; i++ { // drain in small pages
			r, err := ReadChunk(context.Background(), src, cursor, 4)
			if err != nil {
				t.Fatal(err)
			}
			all = append(all, r.Lines...)
			cursor = r.Cursor
			if r.EOF {
				break
			}
		}
		time.Sleep(700 * time.Millisecond) // more output arrives between rounds
	}

	seen := map[string]int{}
	for _, l := range all {
		seen[l]++
	}
	for l, n := range seen {
		if n > 1 {
			t.Fatalf("duplicate line across pages/rounds: %q x%d", l, n)
		}
	}
	// stdout and stderr both present, and ticks are gapless 0..n-1
	maxTick := -1
	for _, l := range all {
		if f := strings.Fields(l); len(f) == 3 && f[1] == "tick" {
			n, _ := strconv.Atoi(f[2])
			if n > maxTick {
				maxTick = n
			}
		}
	}
	if maxTick < 15 {
		t.Fatalf("expected a few seconds of ticks, got max %d (%d lines)", maxTick, len(all))
	}
	for i := 0; i <= maxTick; i++ {
		if seen[findLine(all, "tick "+strconv.Itoa(i))] == 0 || seen[findLine(all, "err "+strconv.Itoa(i))] == 0 {
			t.Fatalf("missing tick/err %d in output", i)
		}
	}
}

func findLine(lines []string, suffix string) string {
	for _, l := range lines {
		if strings.HasSuffix(l, " "+suffix) {
			return l
		}
	}
	return ""
}

func TestRealDockerMissingContainerAndList(t *testing.T) {
	requireDocker(t)
	src := config.Source{Type: config.SourceDocker, ID: "x", Label: "X", Container: "mcplogview-does-not-exist"}
	var nf *ContainerNotFoundError
	if _, err := ReadChunk(context.Background(), src, "", 1); !errors.As(err, &nf) {
		t.Fatalf("got %v", err)
	}
	if err := Probe(src); !errors.As(err, &nf) {
		t.Fatalf("probe: %v", err)
	}

	name := "mcplogview-it-list-" + strconv.Itoa(time.Now().Nanosecond())
	startTicker(t, name)
	cs, err := ListContainers(config.Source{})
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, c := range cs {
		if c.Name == name && strings.HasPrefix(c.Image, "alpine") {
			found = true
		}
	}
	if !found {
		t.Fatalf("test container not listed among %d containers", len(cs))
	}
}

func TestRealDockerRecreatedContainerResetsCursor(t *testing.T) {
	requireDocker(t)
	name := "mcplogview-it-re-" + strconv.Itoa(time.Now().Nanosecond())
	startTicker(t, name)
	src := config.Source{Type: config.SourceDocker, ID: "it", Label: "IT", Container: name}
	time.Sleep(600 * time.Millisecond)

	r1, err := ReadChunk(context.Background(), src, "", 1000)
	if err != nil || len(r1.Lines) == 0 {
		t.Fatalf("%+v %v", r1, err)
	}
	startTicker(t, name) // removes and recreates under the same name
	time.Sleep(600 * time.Millisecond)

	r2, err := ReadChunk(context.Background(), src, r1.Cursor, 1000)
	if err != nil {
		t.Fatal(err)
	}
	// stdout/stderr order within the first ~100ms is not guaranteed
	if len(r2.Lines) < 2 || !strings.HasSuffix(r2.Lines[0], " tick 0") && !strings.HasSuffix(r2.Lines[0], " err 0") {
		t.Fatalf("new container must be read from its start, got first line %q", firstOr(r2.Lines))
	}
}

func firstOr(l []string) string {
	if len(l) == 0 {
		return "<none>"
	}
	return l[0]
}

func TestReadDockerDeliversLateLinesWithOlderTimestamp(t *testing.T) {
	// The daemon can append a line whose timestamp is older than one already
	// delivered. It must still reach the agent.
	const early = "2026-10-17T10:00:00.100000000Z"
	const late = "2026-10-17T10:00:00.100100000Z"
	const inverted = "2026-10-17T10:00:00.100050000Z" // older than `late`, written after it

	d := &fakeDocker{id: "x", log: early + " e\n" + late + " l\n"}
	d.install(t)
	r1, _ := ReadDocker(context.Background(), dockerSrc(), "", 10)
	if len(r1.Lines) != 2 {
		t.Fatalf("%+v", r1)
	}
	d.log += inverted + " i\n"
	r2, _ := ReadDocker(context.Background(), dockerSrc(), r1.Cursor, 10)
	if len(r2.Lines) != 1 || r2.Lines[0] != inverted+" i" {
		t.Fatalf("late line lost or duplicates delivered: %+v", r2)
	}
	r3, _ := ReadDocker(context.Background(), dockerSrc(), r2.Cursor, 10)
	if len(r3.Lines) != 0 {
		t.Fatalf("must not repeat: %+v", r3)
	}
}

func TestReadDockerCursorStaysSmall(t *testing.T) {
	var b strings.Builder
	b.WriteString("__MCPLOGVIEW_DOCKER_ID__:x\n")
	for i := 0; i < 2000; i++ {
		fmt.Fprintf(&b, "2026-10-17T10:00:00.%09dZ line %d\n", i, i)
	}
	withLocal(t, func(string) ([]byte, error) { return []byte(b.String()), nil })
	r, _ := ReadDocker(context.Background(), dockerSrc(), "", 2000)
	if len(r.Lines) != 2000 || len(r.Cursor) > 1400 {
		t.Fatalf("lines=%d cursor=%d bytes", len(r.Lines), len(r.Cursor))
	}
}

func TestDockerScriptCapsLines(t *testing.T) {
	if s := dockerScript("c", "", "", 0, 164, false); !strings.Contains(s, "head -n 164 |") {
		t.Fatalf("a page must be capped by lines, not only bytes: %s", s)
	}
}

func TestReadChunkMultiplexesRemoteSources(t *testing.T) {
	var got []string
	withSSH(t, func(args []string) ([]byte, error) { got = args; return nil, errors.New("stop") })
	_, _ = ReadChunk(context.Background(), sshSource(), "", 1)
	if !strings.Contains(strings.Join(got, " "), "ServerAliveInterval") {
		t.Fatalf("remote reads must share one ssh connection: %v", got)
	}
}
