// Package logs reads chunks of lines from local and SSH log sources.
package logs

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/skromesch/mcplogview-go/internal/config"
)

// Chunk is the result of a read: the lines, the cursor to continue from and
// whether the end of the file was reached.
type Chunk struct {
	Lines  []string `json:"lines"`
	Cursor string   `json:"cursor"`
	EOF    bool     `json:"eof"`
}

// RemoteFileNotFoundError is returned when the remote log file is missing.
type RemoteFileNotFoundError struct{ Path string }

func (e *RemoteFileNotFoundError) Error() string {
	return fmt.Sprintf("remote log file not found: %s", e.Path)
}

// InvalidSSHResponseError is returned for malformed remote responses.
type InvalidSSHResponseError struct{ Msg string }

func (e *InvalidSSHResponseError) Error() string { return e.Msg }

// ReadChunk dispatches on the source type. Remote sources share one ssh
// connection between reads, so follow_log's polling does not log in each time.
func ReadChunk(ctx context.Context, src config.Source, cursor string, maxLines int) (Chunk, error) {
	if src.Remote() {
		src.Multiplex = true
	}
	switch src.Type {
	case config.SourceSSH:
		return ReadSSH(ctx, src, cursor, maxLines)
	case config.SourceDocker:
		return ReadDocker(ctx, src, cursor, maxLines)
	}
	return ReadLocal(src.Path, cursor, maxLines)
}

func encodeCursor(v any) string {
	b, _ := json.Marshal(v)
	return base64.StdEncoding.EncodeToString(b)
}

func decodeCursor(cursor string, out any) error {
	if cursor == "" {
		return errors.New("empty cursor")
	}
	b, err := base64.StdEncoding.DecodeString(cursor)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, out)
}

// extractLines splits up to maxLines whole lines out of chunk. A trailing
// piece without newline may still be being written: it is neither returned
// nor consumed, and eof reports that no whole line is left.
func extractLines(chunk []byte, maxLines int) (lines []string, consumed int, eof bool) {
	lines = make([]string, 0, maxLines)
	for len(lines) < maxLines {
		nl := bytes.IndexByte(chunk[consumed:], '\n')
		if nl < 0 {
			break
		}
		lines = append(lines, string(chunk[consumed:consumed+nl]))
		consumed += nl + 1
	}
	return lines, consumed, bytes.IndexByte(chunk[consumed:], '\n') < 0
}
