package pluginmgr

import (
	"archive/zip"
	"bytes"
	"compress/flate"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// packed is one entry of a zip file made by a test.
type packed struct {
	name, data string
	mode       fs.FileMode
	flags      uint16
	raw        bool // data is packed already, and size what the header says
	size       uint64
}

func makeZip(t *testing.T, items ...packed) []byte {
	t.Helper()
	var b bytes.Buffer
	w := zip.NewWriter(&b)
	for _, it := range items {
		h := &zip.FileHeader{Name: it.name, Method: zip.Deflate, Flags: it.flags}
		if it.mode != 0 {
			h.SetMode(it.mode)
		}
		create := w.CreateHeader
		if it.raw {
			h.CompressedSize64, h.UncompressedSize64 = uint64(len(it.data)), it.size
			create = w.CreateRaw
		}
		f, err := create(h)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.Write([]byte(it.data)); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// installZip installs a zip file into an empty folder, which it returns.
func installZip(t *testing.T, data []byte) (dir, digest string, err error) {
	t.Helper()
	dir = t.TempDir()
	s, err := ZipSource(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return dir, "", err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	digest, err = s.Install(context.Background(), root)
	return dir, digest, err
}

func digestOf(t *testing.T, path string) (string, error) {
	t.Helper()
	root, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	s, err := OpenSource(root, filepath.Base(path))
	if err != nil {
		return "", err
	}
	defer s.Close()
	return s.Digest(context.Background())
}

// writeTree makes files, given as name and content.
func writeTree(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, data := range files {
		path := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func TestDigestIsTheSameForFolderAndZip(t *testing.T) {
	files := map[string]string{"init.lua": "return {}", "tests/a_test.lua": "x", "ő/ű.txt": ""}
	var plain, prefixed, finder []packed
	for name, data := range files {
		plain = append(plain, packed{name: name, data: data})
		prefixed = append(prefixed, packed{name: "shop-1.0/" + name, data: data})
	}
	finder = append([]packed{{name: "shop/", mode: fs.ModeDir | 0o755}, {name: "shop/.DS_Store", data: "z"}, {name: "__MACOSX/shop/._init.lua", data: "z"},
		{name: "shop/.git/config", data: "z"}, {name: "shop/empty/", mode: fs.ModeDir | 0o755}}, plain...)
	for i := 5; i < len(finder); i++ {
		finder[i].name = "shop/" + finder[i].name
	}

	dir := t.TempDir()
	writeTree(t, dir, files)
	want, err := digestOf(t, dir)
	if err != nil || len(want) != 64 {
		t.Fatal(want, err)
	}
	writeTree(t, dir, map[string]string{".git/config": "z", ".DS_Store": "z", "tests/._a_test.lua": "z"})
	if err := os.Mkdir(filepath.Join(dir, "empty"), 0o755); err != nil {
		t.Fatal(err)
	}
	inner := t.TempDir()
	writeTree(t, filepath.Join(inner, "shop"), files)
	for name, path := range map[string]string{"with files to leave out": dir, "in one folder": inner} {
		if got, err := digestOf(t, path); got != want || err != nil {
			t.Errorf("%s: %s %v", name, got, err)
		}
	}
	for name, items := range map[string][]packed{"plain": plain, "prefix": prefixed, "finder": finder} {
		got, digest, err := installZip(t, makeZip(t, items...))
		if err != nil || digest != want {
			t.Errorf("%s: %s %v", name, digest, err)
			continue
		}
		if installed, err := digestOf(t, got); installed != want || err != nil {
			t.Errorf("%s: the installed files have %s, %v", name, installed, err)
		}
		if _, err := os.Lstat(filepath.Join(got, ".git")); err == nil {
			t.Errorf("%s: .git was installed", name)
		}
	}

	// Any change of a name or content is another digest, also one that moves
	// bytes from one to the other.
	seen := map[string]bool{want: true}
	for _, other := range [][]packed{
		{{name: "init.lua"}, {name: "a", data: "bc"}}, {{name: "init.lua"}, {name: "ab", data: "c"}}, {{name: "init.lua"}, {name: "a"}, {name: "bc"}}, {{name: "init.lua", data: "abc"}},
	} {
		_, digest, err := installZip(t, makeZip(t, other...))
		if err != nil || seen[digest] {
			t.Errorf("%v: %s %v", other, digest, err)
		}
		seen[digest] = true
	}
}

func deflated(t *testing.T, n int) string {
	t.Helper()
	var b bytes.Buffer
	w, _ := flate.NewWriter(&b, flate.BestCompression)
	if _, err := w.Write(make([]byte, n)); err != nil {
		t.Fatal(err)
	}
	w.Close()
	return b.String()
}

func TestHostileZip(t *testing.T) {
	lua := packed{name: "init.lua", data: "return {}"}
	many := []packed{lua}
	for i := range maxTreeFiles {
		many = append(many, packed{name: fmt.Sprintf("f%d", i)})
	}
	bomb := deflated(t, maxTreeSize+1)
	for name, c := range map[string]struct {
		items []packed
		want  error
	}{
		"parent":            {[]packed{lua, {name: "../evil"}}, ErrName},
		"inner parent":      {[]packed{lua, {name: "a/../../evil"}}, ErrName},
		"parent left out":   {[]packed{lua, {name: ".git/../../evil"}}, ErrName},
		"absolute":          {[]packed{lua, {name: "/etc/evil"}}, ErrName},
		"backslash":         {[]packed{lua, {name: `..\evil`}}, ErrName},
		"drive":             {[]packed{lua, {name: "C:/evil"}}, ErrName},
		"NUL":               {[]packed{lua, {name: "a\x00b"}}, ErrName},
		"UTF-8":             {[]packed{lua, {name: "a\xff"}}, ErrName},
		"dot":               {[]packed{lua, {name: "a/./b"}}, ErrName},
		"empty part":        {[]packed{lua, {name: "a//b"}}, ErrName},
		"device name":       {[]packed{lua, {name: "lib/nul.lua"}}, ErrName},
		"device folder":     {[]packed{lua, {name: "Com1/a"}}, ErrName},
		"device and space":  {[]packed{lua, {name: "AUX .txt"}}, ErrName},
		"console":           {[]packed{lua, {name: "conout$"}}, ErrName},
		"superscript":       {[]packed{lua, {name: "LPT²"}}, ErrName},
		"dot at the end":    {[]packed{lua, {name: "a."}}, ErrName},
		"dot of a folder":   {[]packed{lua, {name: "a./b"}}, ErrName},
		"space at the end":  {[]packed{lua, {name: "a "}}, ErrName},
		"question mark":     {[]packed{lua, {name: "a?"}}, ErrName},
		"normalisation":     {[]packed{lua, {name: "\u00e1"}, {name: "a\u0301"}}, ErrDuplicate},
		"both":              {[]packed{lua, {name: "\u00c1/x"}, {name: "a\u0301/y"}}, ErrDuplicate},
		"long":              {[]packed{lua, {name: strings.Repeat("a", 256)}}, ErrName},
		"deep":              {[]packed{lua, {name: strings.Repeat("a/", 40) + "b"}}, ErrName},
		"link":              {[]packed{lua, {name: "l", data: "/etc/passwd", mode: fs.ModeSymlink | 0o777}}, ErrLink},
		"init.lua a link":   {[]packed{{name: "init.lua", data: "/etc/passwd", mode: fs.ModeSymlink | 0o777}}, ErrLink},
		"fifo":              {[]packed{lua, {name: "p", mode: fs.ModeNamedPipe | 0o644}}, ErrLink},
		"device":            {[]packed{lua, {name: "d", mode: fs.ModeDevice | 0o644}}, ErrLink},
		"twice":             {[]packed{lua, lua}, ErrDuplicate},
		"case":              {[]packed{lua, {name: "README"}, {name: "readme"}}, ErrDuplicate},
		"case, not ASCII":   {[]packed{lua, {name: "Ő"}, {name: "ő"}}, ErrDuplicate},
		"case of a folder":  {[]packed{lua, {name: "A/x"}, {name: "a/y"}}, ErrDuplicate},
		"file and folder":   {[]packed{lua, {name: "a"}, {name: "a/b"}}, ErrDuplicate},
		"folder and file":   {[]packed{lua, {name: "a/b"}, {name: "A"}}, ErrDuplicate},
		"encrypted":         {[]packed{lua, {name: "s", data: "x", raw: true, flags: 1, size: 1}}, ErrEncrypted},
		"no init.lua":       {[]packed{{name: "a.lua"}}, ErrNoPlugin},
		"empty":             {nil, ErrNoPlugin},
		"two folders":       {[]packed{{name: "a/init.lua"}, {name: "b/init.lua"}}, ErrNoPlugin},
		"beside the folder": {[]packed{{name: "a/init.lua"}, {name: "README"}}, ErrNoPlugin},
		"too deep":          {[]packed{{name: "a/b/init.lua"}}, ErrNoPlugin},
		"many files":        {many, ErrTooLarge},
		"bomb":              {[]packed{lua, {name: "b", data: bomb, raw: true, size: maxTreeSize + 1}}, ErrTooLarge},
		"lying bomb":        {[]packed{lua, {name: "b", data: bomb, raw: true, size: 10}}, nil},
		"two halves":        {[]packed{lua, {name: "b", data: strings.Repeat("a", maxTreeSize/2)}, {name: "c", data: strings.Repeat("a", maxTreeSize/2)}}, ErrTooLarge},
		"damaged":           {[]packed{lua, {name: "b", data: "garbage", raw: true, size: 10}}, ErrZip},
	} {
		t.Run(name, func(t *testing.T) {
			dir, _, err := installZip(t, makeZip(t, c.items...))
			if err == nil || c.want != nil && !errors.Is(err, c.want) {
				t.Fatalf("error %v, want %v", err, c.want)
			}
			if name == "lying bomb" && !errors.Is(err, ErrZip) && !errors.Is(err, ErrTooLarge) {
				t.Fatal(err)
			}
			if _, err := os.Lstat(filepath.Join(filepath.Dir(dir), "evil")); err == nil {
				t.Fatal("a file was written outside")
			}
			var size int64
			_ = filepath.WalkDir(dir, func(_ string, d fs.DirEntry, _ error) error {
				if st, err := d.Info(); err == nil && d.Type().IsRegular() {
					size += st.Size()
				}
				return nil
			})
			if size > maxTreeSize+1<<20 {
				t.Fatalf("%d bytes were written", size)
			}
		})
	}
}

func TestZipFileLimits(t *testing.T) {
	if _, err := ZipSource(bytes.NewReader(nil), MaxZip+1); !errors.Is(err, ErrTooLarge) {
		t.Error("large file:", err)
	}
	for _, data := range []string{"", "no zip", strings.Repeat("PK\x05\x06", 100)} {
		if _, err := ZipSource(strings.NewReader(data), int64(len(data))); !errors.Is(err, ErrZip) {
			t.Errorf("%.10q: %v", data, err)
		}
	}
	// A list of entries far longer than the number in its header.
	entry := make([]byte, 46+1)
	copy(entry, "PK\x01\x02")
	binary.LittleEndian.PutUint16(entry[28:], 1)
	entry[46] = 'a'
	data := bytes.Repeat(entry, 300_000)
	end := make([]byte, 22)
	copy(end, "PK\x05\x06")
	binary.LittleEndian.PutUint16(end[8:], 1)
	binary.LittleEndian.PutUint16(end[10:], 1)
	binary.LittleEndian.PutUint32(end[12:], uint32(len(data)))
	data = append(data, end...)
	if _, err := ZipSource(bytes.NewReader(data), int64(len(data))); !errors.Is(err, ErrTooLarge) {
		t.Error("many entries:", err)
	}
}

func TestFolderSource(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("links need a right on Windows")
	}
	for name, bad := range map[string]func(dir string) error{
		"link":           func(dir string) error { return os.Symlink("/etc/passwd", filepath.Join(dir, "l")) },
		"link to a file": func(dir string) error { return os.Symlink("init.lua", filepath.Join(dir, "l")) },
		"link to a folder": func(dir string) error {
			return os.Symlink(t.TempDir(), filepath.Join(dir, "sub"))
		},
	} {
		dir := t.TempDir()
		writeTree(t, dir, map[string]string{"init.lua": "x"})
		if err := bad(dir); err != nil {
			t.Fatal(err)
		}
		if _, err := digestOf(t, dir); !errors.Is(err, ErrLink) {
			t.Errorf("%s: %v", name, err)
		}
	}
	dir := t.TempDir()
	writeTree(t, dir, map[string]string{"real/init.lua": "x"})
	if err := os.Symlink("real", filepath.Join(dir, "shop")); err != nil {
		t.Fatal(err)
	}
	if _, err := digestOf(t, filepath.Join(dir, "shop")); !errors.Is(err, ErrLink) {
		t.Error("the folder itself:", err)
	}
}

func TestSourceThatChangesWhileItIsRead(t *testing.T) {
	dir := t.TempDir()
	writeTree(t, dir, map[string]string{"init.lua": "one", "z.lua": "one"})
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	s := folderSource(root)
	defer s.Close()
	inner, calls := s.stamp, 0
	s.stamp = func(ctx context.Context) (string, error) {
		if calls++; calls == 2 { // after the files, before the second look
			writeTree(t, dir, map[string]string{"z.lua": "two"})
			later := time.Now().Add(time.Minute)
			if err := os.Chtimes(filepath.Join(dir, "z.lua"), later, later); err != nil {
				t.Fatal(err)
			}
		}
		return inner(ctx)
	}
	if _, err := s.Digest(context.Background()); !errors.Is(err, ErrChanged) {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := s.Digest(ctx); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}
