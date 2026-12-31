package logs

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"strings"
	"time"

	"github.com/skromesch/mcplogview-go/internal/config"
)

const (
	dockerIDPrefix = "__MCPLOGVIEW_DOCKER_ID__:"
	errPrefix      = "__MCPLOGVIEW_ERR__:"
)

// ContainerNotFoundError is returned when the container does not exist.
type ContainerNotFoundError struct{ Name string }

func (e *ContainerNotFoundError) Error() string {
	return fmt.Sprintf("container not found: %s", e.Name)
}

// DockerError wraps a failure reported by the docker CLI or its absence.
type DockerError struct{ Msg string }

func (e *DockerError) Error() string { return e.Msg }

// dockerCursor continues a container log.
//
// `docker logs --since T` prints an append-only text: the lines from T on, in
// the order the daemon wrote them. The position is a number of bytes in the
// text for Since, so it is exact however many lines share a time or a content.
//
// Since moves along so that the daemon does not have to print everything again
// and again. It stays at least resumeOverlap behind the newest line, because
// the daemon stamps stdout and stderr in separate goroutines and can write a
// line *after* one with a newer timestamp. Next is the line that becomes Since
// when the log is that far. No line before it may be newer and none after it
// older, or the texts for the two would not be the same from there on.
//
// Over and Sum recognise the last line delivered. When the text is another one
// (the daemon dropped old log files), and for cursors of old versions, which
// only have the first four fields, findPosition looks for the lines in Recent.
//
// ID ties the cursor to one container incarnation (recreation resets it).
type dockerCursor struct {
	Source string `json:"source"`
	ID     string `json:"id"`
	TS     string `json:"ts"`     // the newest timestamp delivered
	Recent string `json:"recent"` // hashes of the last recentMax lines

	Exact bool   `json:"exact,omitempty"` // the fields below are set
	Since string `json:"since,omitempty"` // empty: from the first line
	Skip  int64  `json:"skip,omitempty"`  // bytes delivered of the text for Since
	Over  int    `json:"over,omitempty"`  // length of the last line, at most overMax
	Sum   string `json:"sum,omitempty"`   // hash of those last Over bytes
	Next  string `json:"next,omitempty"`  // the timestamp of that line
	Ahead int64  `json:"ahead,omitempty"` // bytes delivered from there on
}

const (
	resumeOverlap = 250 * time.Millisecond
	recentMax     = 64
	hashLen       = 8
	overMax       = 4096
)

func lineHash(line string) string {
	h := fnv.New32a()
	_, _ = h.Write([]byte(line))
	return fmt.Sprintf("%08x", h.Sum32())
}

func dockerFingerprint(s config.Source) string {
	return fmt.Sprintf("docker:%s:%s", s.Host, s.Container)
}

// dockerScript inspects the container and (unless probeOnly) streams its logs
// with timestamps, stdout and stderr merged, without the first skip bytes. It is
// capped at maxSSHBytes and lineCap lines (0: any), so a page of a big log does
// not transfer megabytes. Another container than expectID is read from the start.
func dockerScript(container, since, expectID string, skip int64, lineCap int, probeOnly bool) string {
	var b strings.Builder
	b.WriteString(`command -v docker >/dev/null 2>&1 || { echo "` + errPrefix + `nodocker"; exit 13; }; `)
	fmt.Fprintf(&b, `OUT=$(docker container inspect --format '{{.Id}}' %s 2>&1) || { printf '%sinspect:%%s\n' "$OUT"; exit 12; }; `, shellQuote(container), errPrefix)
	fmt.Fprintf(&b, `printf '%s%%s\n' "$OUT"; `, dockerIDPrefix)
	if probeOnly {
		return b.String()
	}
	fmt.Fprintf(&b, `SINCE=%s; EXPECT=%s; START=%d; `, shellQuote(since), shellQuote(expectID), skip+1)
	b.WriteString(`if [ -n "$EXPECT" ] && [ "$EXPECT" != "$OUT" ]; then SINCE=''; START=1; fi; `)
	head := ""
	if lineCap > 0 {
		head = fmt.Sprintf("head -n %d | ", lineCap)
	}
	fmt.Fprintf(&b, `if [ -n "$SINCE" ]; then docker logs --timestamps --since "$SINCE" %[1]s 2>&1; else docker logs --timestamps %[1]s 2>&1; fi | tail -c +"$START" | %[3]shead -c %[2]d`,
		shellQuote(container), maxSSHBytes, head)
	return b.String()
}

func parseDockerFailure(src config.Source, out []byte) error {
	// Docker sometimes emits a blank line before its message; keep all of it.
	msg := strings.Join(strings.Fields(strings.TrimPrefix(string(out), errPrefix)), " ")
	switch {
	case msg == "nodocker":
		where := "this machine"
		if src.Remote() {
			where = src.Host
		}
		return &DockerError{Msg: "docker CLI not found on " + where}
	case strings.HasPrefix(msg, "inspect:"):
		detail := strings.TrimSpace(strings.TrimPrefix(msg, "inspect:"))
		if strings.Contains(detail, "No such") {
			return &ContainerNotFoundError{Name: src.Container}
		}
		return &DockerError{Msg: detail}
	}
	return &DockerError{Msg: msg}
}

func splitTimestamp(line string) (time.Time, string, bool) {
	sp := strings.IndexByte(line, ' ')
	if sp <= 0 {
		return time.Time{}, "", false
	}
	t, err := time.Parse(time.RFC3339Nano, line[:sp])
	if err != nil {
		return time.Time{}, "", false
	}
	return t, line[:sp], true
}

// dockerText returns the id of the container and its log as dockerScript
// prints it.
func dockerText(ctx context.Context, src config.Source, since, expectID string, skip int64, lineCap int) (id string, body []byte, err error) {
	out, err := RunScript(ctx, src, dockerScript(src.Container, since, expectID, skip, lineCap, false))
	if bytes.HasPrefix(out, []byte(errPrefix)) {
		return "", nil, parseDockerFailure(src, out)
	}
	if err != nil {
		return "", nil, err
	}
	head, body, ok := bytes.Cut(out, []byte{'\n'})
	if !ok || !bytes.HasPrefix(head, []byte(dockerIDPrefix)) {
		return "", nil, &InvalidSSHResponseError{Msg: "invalid docker log response header"}
	}
	return strings.TrimSpace(string(head[len(dockerIDPrefix):])), body, nil
}

// ReadDocker reads container logs through the docker CLI, locally or over ssh.
func ReadDocker(ctx context.Context, src config.Source, cursor string, maxLines int) (Chunk, error) {
	ctx, cancel := context.WithTimeout(ctx, sshTimeout)
	defer cancel()

	fp := dockerFingerprint(src)
	var cur dockerCursor
	if decodeCursor(cursor, &cur) != nil || cur.Source != fp {
		cur = dockerCursor{Exact: true}
	}
	cur.Source = fp

	found := false // the position comes from findPosition
	for {
		if !cur.valid() {
			if found {
				return Chunk{}, errors.New("cannot continue this container log")
			}
			next, err := findPosition(ctx, src, cur)
			if err != nil {
				return Chunk{}, err
			}
			cur, found = next, true
		}
		// The last line again, the page, and one line more to see if there is any.
		id, body, err := dockerText(ctx, src, cur.Since, cur.ID, cur.Skip-int64(cur.Over), maxLines+2)
		if err != nil {
			return Chunk{}, err
		}
		if id != cur.ID { // a new container, read from its start
			cur = dockerCursor{Source: fp, ID: id, Exact: true}
		}
		over := cur.Over
		if len(body) < over || cur.Sum != sumOf(body[:over]) {
			cur.Exact = false
			continue
		}
		lines, eof := cur.take(body, maxLines)
		if len(lines) == 0 && found {
			// Keep what findPosition needs: this position has no line to be
			// recognised by.
			return Chunk{Lines: lines, Cursor: cursor, EOF: eof}, nil
		}
		return Chunk{Lines: lines, Cursor: encodeCursor(cur), EOF: eof}, nil
	}
}

// valid reports whether the cursor has a position that can be used as it is.
func (c *dockerCursor) valid() bool {
	return c.Exact && c.Over >= 0 && c.Over <= overMax && c.Skip >= int64(c.Over)
}

func sumOf(b []byte) string {
	if len(b) == 0 {
		return ""
	}
	h := fnv.New64a()
	_, _ = h.Write(b)
	return fmt.Sprintf("%016x", h.Sum64())
}

// take returns up to maxLines lines of body, which starts with the last line
// delivered, and moves the cursor behind them.
func (c *dockerCursor) take(body []byte, maxLines int) (lines []string, eof bool) {
	capped := len(body) >= maxSSHBytes
	midLine := c.Over > 0 && body[c.Over-1] != '\n'
	body = body[c.Over:]
	if last := bytes.LastIndexByte(body, '\n'); capped && last >= 0 {
		body = body[:last+1] // else a piece of one huge line, taken as a line
	}
	newest, _ := time.Parse(time.RFC3339Nano, c.TS)
	next, _ := time.Parse(time.RFC3339Nano, c.Next)
	lines = make([]string, 0, maxLines)
	var hashes strings.Builder
	hashes.WriteString(c.Recent)
	for len(lines) < maxLines && len(body) > 0 {
		n := bytes.IndexByte(body, '\n') + 1
		if n == 0 {
			n = len(body)
		}
		raw := body[:n]
		body = body[n:]
		line := string(bytes.TrimSuffix(raw, []byte{'\n'}))
		lines = append(lines, line)
		hashes.WriteString(lineHash(line))

		c.Skip += int64(n)
		t, ts, ok := splitTimestamp(line)
		ok = ok && !midLine
		if ok && c.Next != "" && t.Before(next) {
			c.Next, c.Ahead = "", 0
		}
		if c.Next != "" {
			c.Ahead += int64(n)
		}
		if ok && (c.TS == "" || t.After(newest)) {
			newest, c.TS = t, ts
			if c.Next != "" && !t.Before(next.Add(resumeOverlap)) {
				c.Since, c.Skip, c.Next = c.Next, c.Ahead, ""
			}
			if c.Next == "" {
				next, c.Next, c.Ahead = t, ts, int64(n)
			}
		}
		tail := raw[max(0, n-overMax):]
		c.Over, c.Sum = len(tail), sumOf(tail)
		midLine = raw[n-1] != '\n'
	}
	c.Recent = hashes.String()
	c.Recent = c.Recent[max(0, len(c.Recent)-recentMax*hashLen):]
	return lines, len(body) == 0 && !capped
}

// findPosition finds the lines of cur.Recent, the last ones delivered, in the
// log from a little before cur.TS on, and returns a cursor behind them. When
// none of them is there, it is before the first line.
//
// The search ends at the first line newer than cur.TS. That is safe although
// timestamps are not strictly in order: what was delivered is everything up to
// some line of the log, and cur.TS is the newest of it. So a newer line was not
// delivered, and neither was any line after it, whatever its timestamp.
func findPosition(ctx context.Context, src config.Source, cur dockerCursor) (dockerCursor, error) {
	at := dockerCursor{Source: cur.Source, ID: cur.ID, TS: cur.TS, Recent: cur.Recent, Exact: true}
	if t, err := time.Parse(time.RFC3339Nano, cur.TS); err == nil {
		at.Since = t.Add(-resumeOverlap).UTC().Format(time.RFC3339Nano)
	} else {
		at.TS = ""
	}
	want := cur.Recent[:len(cur.Recent)/hashLen*hashLen]
	want = want[max(0, len(want)-recentMax*hashLen):]
	if want == "" {
		return at, nil
	}

	var pos int64     // of the byte after the last line seen
	seen := ""        // hashes of the last lines, as many as in want
	h := fnv.New32a() // of the line being read
	var start []byte  // of that line, enough for its timestamp
	var length int64  // of that line so far
	newest, _ := time.Parse(time.RFC3339Nano, at.TS)
	match := func() bool { // after each line
		t, _, ok := splitTimestamp(string(start))
		start = start[:0]
		if ok && t.After(newest) {
			return true
		}
		seen += fmt.Sprintf("%08x", h.Sum32())
		h.Reset()
		pos += length
		length = 0
		short := len(seen) < len(want) // the text starts with fewer lines than want has
		if len(seen) > len(want) {
			seen = seen[hashLen:]
		}
		if strings.HasSuffix(want, seen) {
			at.Skip = pos
			return !short
		}
		// Lines from before Since are in want, but not in the text. After as
		// many lines as want has, a match at the start is all there is.
		return !short && at.Skip > 0
	}
	for off := int64(0); ; {
		id, body, err := dockerText(ctx, src, at.Since, cur.ID, off, 0)
		if err != nil {
			return at, err
		}
		if id != cur.ID {
			return dockerCursor{Source: cur.Source, ID: id, Exact: true}, nil
		}
		off += int64(len(body))
		more := len(body) >= maxSSHBytes
		for len(body) > 0 {
			line, rest, whole := bytes.Cut(body, []byte{'\n'})
			_, _ = h.Write(line)
			start = append(start, line[:min(len(line), 64-len(start))]...)
			length += int64(len(line))
			body = rest
			if whole {
				length++
				if match() {
					return at, nil
				}
			}
		}
		if !more {
			if length > 0 {
				match()
			}
			return at, nil
		}
	}
}
