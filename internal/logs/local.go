package logs

import (
	"bufio"
	"io"
	"os"
	"path/filepath"

	"github.com/skromesch/mcplogview-go/internal/config"
	"github.com/skromesch/mcplogview-go/internal/confine"
)

type localCursor struct {
	Inode  uint64 `json:"inode"`
	Offset int64  `json:"offset"`
}

// ReadLocal reads up to maxLines lines from path starting at the cursor. It
// seeks to the stored offset instead of loading the whole file. The cursor is
// ignored (restart from 0) when the inode changed or the file got truncated.
func ReadLocal(path, cursor string, maxLines int) (Chunk, error) {
	return readLocal(config.Source{Path: path}, cursor, maxLines)
}

// openLocal opens the file of a local source. With a Root the file must lie
// below it: it is opened through an os.Root, which refuses ".." and symlinks
// that leave the root without a check-then-open race, and only if it is a
// regular file. A relative path is taken relative to the root.
func openLocal(src config.Source) (*os.File, error) {
	if src.Root == "" {
		return os.Open(src.Path)
	}
	rel := src.Path
	if filepath.IsAbs(rel) {
		var err error
		if rel, err = filepath.Rel(src.Root, rel); err != nil {
			return nil, err
		}
	}
	r, err := openRoot(src)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	f, _, err := confine.OpenFile(r, rel)
	return f, err
}

func openRoot(src config.Source) (*os.Root, error) {
	return confine.OpenRoot(src.Root, confine.Limits{Forbidden: src.Forbidden})
}

func readLocal(src config.Source, cursor string, maxLines int) (Chunk, error) {
	f, err := openLocal(src)
	if err != nil {
		return Chunk{}, err
	}
	defer f.Close()

	st, err := f.Stat()
	if err != nil {
		return Chunk{}, err
	}
	ino := inodeOf(st)

	var offset int64
	var prev localCursor
	if decodeCursor(cursor, &prev) == nil && prev.Inode == ino && prev.Offset >= 0 && prev.Offset <= st.Size() {
		offset = prev.Offset
	}
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		return Chunk{}, err
	}

	// A read takes whole lines only: a last line without its newline may
	// still be being written, so it stays unread until it is complete. At
	// most maxSSHBytes are read per call; a longer line is cut at that size.
	r := bufio.NewReaderSize(f, 64*1024)
	lines := make([]string, 0, maxLines)
	var consumed int64
	var line []byte
	eof := false

	for len(lines) < maxLines && consumed < maxSSHBytes {
		frag, rerr := r.ReadSlice('\n')
		line = append(line, frag...)
		switch {
		case rerr == bufio.ErrBufferFull:
			if len(line) < maxSSHBytes {
				continue
			}
			consumed += int64(len(line))
			lines = append(lines, string(line))
		case rerr == io.EOF:
			eof = true
		case rerr != nil:
			return Chunk{}, rerr
		default:
			consumed += int64(len(line))
			lines = append(lines, string(line[:len(line)-1]))
		}
		line = line[:0]
		if eof {
			break
		}
	}
	if !eof {
		_, perr := r.Peek(1)
		eof = perr == io.EOF
	}

	return Chunk{
		Lines:  lines,
		Cursor: encodeCursor(localCursor{Inode: ino, Offset: offset + consumed}),
		EOF:    eof,
	}, nil
}
