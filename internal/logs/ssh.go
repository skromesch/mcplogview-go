package logs

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/skromesch/mcplogview-go/internal/config"
)

const (
	missingFileMarker = "__MCPLOGVIEW_ERR__:missing"
	sizeHeaderPrefix  = "__MCPLOGVIEW_SIZE__:"
	// maxSSHBytes caps how much of the remote file is transferred per read.
	maxSSHBytes = 4 * 1024 * 1024
	sshTimeout  = 60 * time.Second
)

type sshCursor struct {
	Source string `json:"source"`
	Offset int64  `json:"offset"`
	// Inode is 0 when the host did not tell it, and in cursors of old versions.
	Inode uint64 `json:"inode,omitempty"`
}

// sshRun executes ssh with args and returns stdout. Replaced in tests.
var sshRun = func(ctx context.Context, args []string) ([]byte, error) {
	return output(exec.CommandContext(ctx, "ssh", args...))
}

func shellQuote(v string) string {
	return "'" + strings.ReplaceAll(v, "'", `'\''`) + "'"
}

// sshOptValue makes a path safe as the value of an ssh_config option given
// with -o: a literal '%' is doubled so it is not read as a token, and a value
// with whitespace or quotes is double-quoted. Plain paths are unchanged.
func sshOptValue(v string) string {
	return sshQuote(strings.ReplaceAll(v, "%", "%%"))
}

// sshQuote double-quotes v for ssh_config when it needs it.
func sshQuote(v string) string {
	if !strings.ContainsAny(v, " \t\"\\'") {
		return v
	}
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(v) + `"`
}

func sourceFingerprint(s config.Source) string {
	return fmt.Sprintf("%s@%s:%d:%s", s.User, s.Host, s.Port, s.Path)
}

// BuildSSHArgs returns the argument list passed to the ssh binary. Empty
// identity file, user and port are left to the user's ssh configuration.
func BuildSSHArgs(s config.Source, remoteCommand string) []string {
	// accept-new trusts a host on first contact but refuses a changed key;
	// "no" would let anyone on the path impersonate the host.
	strict := "accept-new"
	if s.StrictHostKeyChecking {
		strict = "yes"
	}
	args := []string{}
	if s.Isolated {
		// Nothing from the user's ssh configuration, agent, default keys or
		// known hosts. -i would still let ssh add ~/.ssh/id_* when the file
		// is empty or missing, so the key goes in as IdentityFile and "none"
		// stands for no key at all.
		key := "none"
		if s.IdentityFile != "" {
			key = sshOptValue(s.IdentityFile)
		}
		known := "/dev/null"
		if s.KnownHostsFile != "" {
			known = sshOptValue(s.KnownHostsFile)
		} else {
			// No known-hosts file: every host is unknown, so refuse it.
			strict = "yes"
		}
		args = append(args, "-F", "/dev/null", "-o", "IdentitiesOnly=yes", "-o", "IdentityAgent=none",
			"-o", "IdentityFile="+key, "-o", "UserKnownHostsFile="+known, "-o", "GlobalKnownHostsFile=/dev/null")
	} else if s.IdentityFile != "" {
		args = append(args, "-i", s.IdentityFile)
	}
	if s.Port != 0 {
		args = append(args, "-p", strconv.Itoa(s.Port))
	}
	args = append(args, "-o", "BatchMode=yes", "-o", "StrictHostKeyChecking="+strict)
	if s.Multiplex {
		// Plugin sources: fail fast on a dead server (connect, or a
		// ControlMaster whose peer went away) instead of waiting sshTimeout.
		args = append(args, "-o", "ConnectTimeout=10",
			"-o", "ServerAliveInterval=5", "-o", "ServerAliveCountMax=2")
		dir, path := s.MuxDir, ""
		switch {
		case dir != "":
			path = sshQuote(strings.ReplaceAll(dir, "%", "%%") + "/%C")
		case !s.Isolated:
			// An isolated call never shares the default directory: %C does
			// not include the key, so it could reuse another key's master.
			if dir = muxDirFunc(); dir != "" {
				path = dir + "/%C"
			}
		}
		if path != "" {
			args = append(args, "-o", "ControlMaster=auto",
				"-o", "ControlPersist=60", "-o", "ControlPath="+path)
		}
	}
	target := s.Host
	if s.User != "" {
		target = s.User + "@" + s.Host
	}
	// "--" keeps a target that starts with '-' from being read as an option.
	return append(args, "--", target, remoteCommand)
}

// MaxSSHBytes caps how much a single ssh call may transfer.
const MaxSSHBytes = maxSSHBytes

// RangeResult is one read of a remote file: up to maxLines whole lines
// starting at a byte offset, the offset after them, the file size and
// whether the end of the file was reached.
type RangeResult struct {
	Lines  []string
	Offset int64
	Size   int64
	EOF    bool

	inode uint64 // 0 when unknown
}

// ReadSSH tails a remote file through the system ssh client. At most
// maxSSHBytes are transferred per call; the response is cut at the last
// newline so cursors do not point into the middle of a line, unless the line
// itself is longer than that. A cursor of a file that was replaced since (other
// inode) starts at the beginning.
func ReadSSH(ctx context.Context, src config.Source, cursor string, maxLines int) (Chunk, error) {
	if src.Port == 0 {
		src.Port = 22
	}
	fingerprint := sourceFingerprint(src)

	var requested int64
	var inode uint64
	var prev sshCursor
	if decodeCursor(cursor, &prev) == nil && prev.Source == fingerprint && prev.Offset > 0 {
		requested, inode = prev.Offset, prev.Inode
	}

	r, err := readSSHRange(ctx, src, src.Path, requested, inode, maxLines)
	if err != nil {
		return Chunk{}, err
	}
	return Chunk{
		Lines:  r.Lines,
		Cursor: encodeCursor(sshCursor{Source: fingerprint, Offset: r.Offset, Inode: r.inode}),
		EOF:    r.EOF,
	}, nil
}

// ReadSSHRange reads up to maxLines lines of the remote file path on src's
// host, starting at byte offset (restarting at 0 when offset is past the end,
// i.e. the file was truncated or rotated). At most maxSSHBytes are
// transferred; a capped response is cut at its last newline and never
// reports EOF. The call is bounded by ctx and sshTimeout.
func ReadSSHRange(ctx context.Context, src config.Source, path string, offset int64, maxLines int) (RangeResult, error) {
	return readSSHRange(ctx, src, path, offset, 0, maxLines)
}

// readSSHRange is ReadSSHRange for a file that had the given inode before (0:
// not known). The host looks at the inode first: when the file is replaced
// during the call, the next one notices and nothing gets lost.
func readSSHRange(ctx context.Context, src config.Source, path string, offset int64, inode uint64, maxLines int) (RangeResult, error) {
	offset = max(offset, 0)
	script := fmt.Sprintf(
		`FILE=%s; `+
			`INODE=$(ls -Ldi -- "$FILE" 2>/dev/null | sed -n '1s/^ *\([0-9][0-9]*\) .*/\1/p'); `+
			`SIZE=$(wc -c < "$FILE" 2>/dev/null || echo -1); `+
			`if [ "$SIZE" -lt 0 ]; then echo "%s"; exit 12; fi; `+
			`REQ_OFFSET=%d; `+
			`if [ "$REQ_OFFSET" -gt "$SIZE" ]; then REQ_OFFSET=0; fi; `+
			`if [ %d != 0 ] && [ "${INODE:-0}" != 0 ] && [ "$INODE" != %[4]d ]; then REQ_OFFSET=0; fi; `+
			`START=$((REQ_OFFSET + 1)); `+
			`printf "%s%%s %%s\n" "$SIZE" "$INODE"; `+
			`tail -c +"$START" "$FILE" | head -c %d`,
		shellQuote(path), missingFileMarker, offset, inode, sizeHeaderPrefix, maxSSHBytes,
	)

	ctx, cancel := context.WithTimeout(ctx, sshTimeout)
	defer cancel()

	stdout, err := runRemote(ctx, src, script)
	if bytes.HasPrefix(stdout, []byte(missingFileMarker)) {
		return RangeResult{}, &RemoteFileNotFoundError{Path: path}
	}
	if err != nil {
		return RangeResult{}, err
	}

	nl := bytes.IndexByte(stdout, '\n')
	if nl < 0 {
		return RangeResult{}, &InvalidSSHResponseError{Msg: "invalid ssh log response header"}
	}
	header, body := string(stdout[:nl]), stdout[nl+1:]
	if !strings.HasPrefix(header, sizeHeaderPrefix) {
		return RangeResult{}, &InvalidSSHResponseError{Msg: "missing ssh size header"}
	}
	fields := append(strings.Fields(strings.TrimPrefix(header, sizeHeaderPrefix)), "", "")
	remoteSize, err := strconv.ParseInt(fields[0], 10, 64)
	if err != nil {
		return RangeResult{}, &InvalidSSHResponseError{Msg: "missing ssh size header"}
	}
	now, _ := strconv.ParseUint(fields[1], 10, 64) // none: unknown

	if offset > remoteSize || (inode != 0 && now != 0 && now != inode) {
		offset = 0
	}
	r := CutRange(body, offset, remoteSize, maxLines)
	r.inode = now
	return r, nil
}

// CutRange takes the lines out of body, which is what the file has from offset
// on, up to MaxSSHBytes. A last line without its newline may still be being
// written and stays unread, but a piece as long as MaxSSHBytes counts as a
// line, or reading would never get past it.
func CutRange(body []byte, offset, size int64, maxLines int) RangeResult {
	capped := len(body) >= maxSSHBytes
	if capped {
		if last := bytes.LastIndexByte(body, '\n'); last >= 0 {
			body = body[:last+1]
		} else {
			return RangeResult{Lines: []string{string(body)}, Offset: offset + int64(len(body)), Size: size}
		}
	}

	lines, consumed, eof := extractLines(body, maxLines)
	return RangeResult{
		Lines:  lines,
		Offset: offset + int64(consumed),
		Size:   size,
		EOF:    eof && !capped,
	}
}
