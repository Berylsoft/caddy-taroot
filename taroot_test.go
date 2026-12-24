package taroot

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/caddyserver/caddy/v2/caddyconfig/caddyfile"
	"github.com/klauspost/compress/zstd"
)

var testModTime = time.Unix(1700000000, 0).UTC()

type testEntry struct {
	name    string
	body    string
	typ     byte
	link    string
	mode    int64
	modeSet bool
	uid     int
	gid     int
	uname   string
	gname   string
	modTime time.Time
}

func buildTar(t *testing.T, entries []testEntry) []byte {
	t.Helper()

	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, e := range entries {
		typ := e.typ
		if typ == 0 {
			typ = tar.TypeReg
		}
		size := int64(len(e.body))
		if typ != tar.TypeReg && typ != tar.TypeRegA {
			size = 0
		}
		mode := e.mode
		if !e.modeSet && mode == 0 {
			if typ == tar.TypeDir {
				mode = 0o755
			} else {
				mode = 0o644
			}
		}
		modTime := e.modTime
		if modTime.IsZero() {
			modTime = testModTime
		}
		hdr := &tar.Header{
			Name:     e.name,
			Typeflag: typ,
			Mode:     mode,
			Uid:      e.uid,
			Gid:      e.gid,
			Uname:    e.uname,
			Gname:    e.gname,
			Size:     size,
			ModTime:  modTime,
			Linkname: e.link,
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatalf("writing tar header %q: %v", e.name, err)
		}
		if size > 0 {
			if _, err := tw.Write([]byte(e.body)); err != nil {
				t.Fatalf("writing tar body %q: %v", e.name, err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("closing tar writer: %v", err)
	}
	return buf.Bytes()
}

func writeArchive(t *testing.T, data []byte, compression string) string {
	t.Helper()

	switch compression {
	case "gzip":
		var buf bytes.Buffer
		gw := gzip.NewWriter(&buf)
		if _, err := gw.Write(data); err != nil {
			t.Fatal(err)
		}
		if err := gw.Close(); err != nil {
			t.Fatal(err)
		}
		data = buf.Bytes()
	case "zstd":
		var buf bytes.Buffer
		zw, err := zstd.NewWriter(&buf)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := zw.Write(data); err != nil {
			t.Fatal(err)
		}
		if err := zw.Close(); err != nil {
			t.Fatal(err)
		}
		data = buf.Bytes()
	case "", "plain":
	default:
		t.Fatalf("unknown compression %q", compression)
	}

	path := filepath.Join(t.TempDir(), "site.tar")
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func loadTestFS(t *testing.T, entries []testEntry, compression string, opts loadOptions) *archiveFS {
	t.Helper()
	tarPath := writeArchive(t, buildTar(t, entries), compression)
	fsys, err := loadArchive(tarPath, opts)
	if err != nil {
		t.Fatalf("loading archive: %v", err)
	}
	return fsys
}

func readFile(t *testing.T, fsys fs.FS, name string) string {
	t.Helper()
	f, err := fsys.Open(name)
	if err != nil {
		t.Fatalf("opening %q: %v", name, err)
	}
	defer f.Close()
	b, err := io.ReadAll(f)
	if err != nil {
		t.Fatalf("reading %q: %v", name, err)
	}
	return string(b)
}

func TestBasicFileSystem(t *testing.T) {
	entries := []testEntry{
		{name: "index.html", body: "hello index"},
		{name: "assets/", typ: tar.TypeDir},
		{name: "assets/app.js", body: "console.log(1);"},
		{name: "assets/app.js.gz", body: "precompressed"},
		{name: "empty.txt"},
		{name: "./dotted/file.txt", body: "dotted"},
	}
	fsys := loadTestFS(t, entries, "plain", loadOptions{})
	if fsys.stats.Mode != modeMemory {
		t.Fatalf("mode = %q, want %q", fsys.stats.Mode, modeMemory)
	}

	root, err := fs.Stat(fsys, ".")
	if err != nil {
		t.Fatalf("stat root: %v", err)
	}
	if !root.IsDir() {
		t.Fatal("root is not a directory")
	}

	if got := readFile(t, fsys, "index.html"); got != "hello index" {
		t.Fatalf("index.html = %q", got)
	}
	if got := readFile(t, fsys, "assets/app.js"); got != "console.log(1);" {
		t.Fatalf("assets/app.js = %q", got)
	}
	if got := readFile(t, fsys, "empty.txt"); got != "" {
		t.Fatalf("empty.txt = %q", got)
	}

	info, err := fs.Stat(fsys, "assets/app.js")
	if err != nil {
		t.Fatal(err)
	}
	if info.Size() != int64(len("console.log(1);")) {
		t.Fatalf("size = %d", info.Size())
	}
	if info.Name() != "app.js" {
		t.Fatalf("name = %q", info.Name())
	}
	if !info.ModTime().Equal(testModTime) {
		t.Fatalf("mod time = %v", info.ModTime())
	}
	if info.Mode().Perm() != 0o644 {
		t.Fatalf("mode = %v", info.Mode())
	}

	entriesRoot, err := fs.ReadDir(fsys, ".")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"assets", "dotted", "empty.txt", "index.html"}
	if len(entriesRoot) != len(want) {
		t.Fatalf("root entries = %v", entriesRoot)
	}
	for i, name := range want {
		if entriesRoot[i].Name() != name {
			t.Fatalf("root entry %d = %q, want %q", i, entriesRoot[i].Name(), name)
		}
	}
	if !entriesRoot[0].IsDir() {
		t.Fatal("assets should be a directory")
	}

	// Seek support is required for Range requests.
	f, err := fsys.Open("index.html")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	seeker, ok := f.(io.Seeker)
	if !ok {
		t.Fatal("opened file does not implement io.Seeker")
	}
	if _, err := seeker.Seek(6, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	rest, err := io.ReadAll(f)
	if err != nil {
		t.Fatal(err)
	}
	if string(rest) != "index" {
		t.Fatalf("after seek: %q", rest)
	}

	if _, err := fs.Stat(fsys, "missing.txt"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("missing stat error = %v", err)
	}
	if _, err := fsys.Open("../escape"); !errors.Is(err, fs.ErrInvalid) {
		t.Fatalf("invalid path error = %v", err)
	}
	if _, err := fs.ReadDir(fsys, "index.html"); err == nil {
		t.Fatal("reading a file as a directory should fail")
	}
}

func TestCompressionDetection(t *testing.T) {
	entries := []testEntry{{name: "index.html", body: "compressed archive"}}

	for _, compression := range []string{"plain", "gzip", "zstd"} {
		t.Run(compression, func(t *testing.T) {
			fsys := loadTestFS(t, entries, compression, loadOptions{})
			if got := readFile(t, fsys, "index.html"); got != "compressed archive" {
				t.Fatalf("content = %q", got)
			}
			wantKind := compression
			if wantKind == "plain" {
				wantKind = "tar"
			}
			if fsys.stats.Kind != wantKind {
				t.Fatalf("detected format = %q, want %q", fsys.stats.Kind, wantKind)
			}
		})
	}
}

func TestDiskModeServesFromArchive(t *testing.T) {
	entries := []testEntry{
		{name: "index.html", body: "hello disk mode"},
		{name: "dir/data.bin", body: "0123456789"},
		{name: "empty.txt"},
	}
	tarPath := writeArchive(t, buildTar(t, entries), "plain")
	fsys, err := loadArchive(tarPath, loadOptions{Mode: modeDisk})
	if err != nil {
		t.Fatalf("loading disk mode archive: %v", err)
	}
	if fsys.disk == nil {
		t.Fatal("disk source was not set")
	}
	if fsys.stats.Mode != modeDisk {
		t.Fatalf("mode = %q, want %q", fsys.stats.Mode, modeDisk)
	}
	if fsys.stats.Kind != "tar" {
		t.Fatalf("kind = %q, want tar", fsys.stats.Kind)
	}
	if want := int64(len("hello disk mode") + len("0123456789")); fsys.stats.Bytes != want {
		t.Fatalf("indexed bytes = %d, want %d", fsys.stats.Bytes, want)
	}
	for _, name := range []string{"index.html", "dir/data.bin", "empty.txt"} {
		if fsys.nodes[name].data != nil {
			t.Fatalf("%s content was retained in memory", name)
		}
	}

	if got := readFile(t, fsys, "index.html"); got != "hello disk mode" {
		t.Fatalf("index.html = %q", got)
	}
	if got := readFile(t, fsys, "dir/data.bin"); got != "0123456789" {
		t.Fatalf("dir/data.bin = %q", got)
	}
	if got := readFile(t, fsys, "empty.txt"); got != "" {
		t.Fatalf("empty.txt = %q", got)
	}

	info, err := fs.Stat(fsys, "dir/data.bin")
	if err != nil {
		t.Fatal(err)
	}
	if info.Size() != 10 {
		t.Fatalf("size = %d, want 10", info.Size())
	}

	f, err := fsys.Open("dir/data.bin")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, ok := f.(*diskFile); !ok {
		t.Fatalf("opened %T, want *diskFile", f)
	}
	seeker, ok := f.(io.Seeker)
	if !ok {
		t.Fatal("disk file does not implement io.Seeker")
	}
	if _, err := seeker.Seek(4, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	rest, err := io.ReadAll(f)
	if err != nil {
		t.Fatal(err)
	}
	if string(rest) != "456789" {
		t.Fatalf("after seek: %q", rest)
	}
}

func TestDiskModeRejectsCompressedArchives(t *testing.T) {
	for _, compression := range []string{"gzip", "zstd"} {
		t.Run(compression, func(t *testing.T) {
			tarPath := writeArchive(t, buildTar(t, []testEntry{{name: "index.html", body: "x"}}), compression)
			_, err := loadArchive(tarPath, loadOptions{Mode: modeDisk})
			if err == nil {
				t.Fatal("compressed archive should be rejected in disk mode")
			}
			if !strings.Contains(err.Error(), "uncompressed tar") {
				t.Fatalf("error %q does not explain the compression requirement", err)
			}
		})
	}
}

func TestInvalidMode(t *testing.T) {
	tarPath := writeArchive(t, buildTar(t, []testEntry{{name: "index.html", body: "x"}}), "plain")
	if _, err := loadArchive(tarPath, loadOptions{Mode: "bogus"}); err == nil || !strings.Contains(err.Error(), "invalid mode") {
		t.Fatalf("expected invalid mode error, got %v", err)
	}
}

func TestDiskModeRejectsMaxSize(t *testing.T) {
	tarPath := writeArchive(t, buildTar(t, []testEntry{{name: "index.html", body: "x"}}), "plain")
	_, err := loadArchive(tarPath, loadOptions{Mode: modeDisk, MaxSize: 1})
	if err == nil || !strings.Contains(err.Error(), "max_size") {
		t.Fatalf("expected max_size to be rejected, got %v", err)
	}
}

func TestDiskModeSubdir(t *testing.T) {
	entries := []testEntry{
		{name: "a/index.html", body: "site a"},
		{name: "a/assets/app.js", body: "js"},
		{name: "b/index.html", body: "site b"},
		{name: "c/index.html", body: "site c"},
	}
	tarPath := writeArchive(t, buildTar(t, entries), "plain")
	fsys, err := loadArchive(tarPath, loadOptions{Mode: modeDisk, Subdir: "a"})
	if err != nil {
		t.Fatalf("loading disk mode subdir: %v", err)
	}
	if want := int64(len("site a") + len("js")); fsys.stats.Bytes != want {
		t.Fatalf("indexed bytes = %d, want %d", fsys.stats.Bytes, want)
	}
	if fsys.stats.Ignored != 2 {
		t.Fatalf("ignored entries = %d, want 2", fsys.stats.Ignored)
	}
	if got := readFile(t, fsys, "index.html"); got != "site a" {
		t.Fatalf("index.html = %q", got)
	}
	if got := readFile(t, fsys, "assets/app.js"); got != "js" {
		t.Fatalf("assets/app.js = %q", got)
	}
	for _, name := range []string{"b/index.html", "c/index.html"} {
		if _, err := fs.Stat(fsys, name); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("%s should not be visible, got %v", name, err)
		}
	}
}

func TestDiskModeArchiveChanged(t *testing.T) {
	newFS := func(t *testing.T) (*archiveFS, string) {
		t.Helper()
		p := writeArchive(t, buildTar(t, []testEntry{{name: "index.html", body: "original"}}), "plain")
		fsys, err := loadArchive(p, loadOptions{Mode: modeDisk})
		if err != nil {
			t.Fatal(err)
		}
		return fsys, p
	}

	t.Run("modified", func(t *testing.T) {
		fsys, p := newFS(t)
		if err := os.WriteFile(p, []byte("changed and no longer a tar archive"), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := fsys.Open("index.html"); err == nil {
			t.Fatal("expected an error after modifying the archive")
		} else if !errors.Is(err, errArchiveChanged) {
			t.Fatalf("unexpected error: %v", err)
		}
	})

	t.Run("removed", func(t *testing.T) {
		fsys, p := newFS(t)
		if err := os.Remove(p); err != nil {
			t.Fatal(err)
		}
		if _, err := fsys.Open("index.html"); err == nil {
			t.Fatal("expected an error after removing the archive")
		}
	})

	t.Run("replaced", func(t *testing.T) {
		fsys, p := newFS(t)
		replacement := writeArchive(t, buildTar(t, []testEntry{{name: "index.html", body: "replacement"}}), "plain")
		if err := os.Rename(replacement, p); err != nil {
			t.Skipf("cannot replace archive by rename: %v", err)
		}
		if _, err := fsys.Open("index.html"); err == nil {
			t.Fatal("expected an error after replacing the archive")
		} else if !errors.Is(err, errArchiveChanged) {
			t.Fatalf("unexpected error: %v", err)
		}
	})
}

func TestDiskModeRejectsTruncatedArchive(t *testing.T) {
	entries := []testEntry{
		{name: "first.txt", body: "first"},
		{name: "second.bin", body: string(bytes.Repeat([]byte("x"), 4096))},
	}
	tarPath := writeArchive(t, buildTar(t, entries), "plain")
	info, err := os.Stat(tarPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(tarPath, info.Size()-1200); err != nil {
		t.Fatal(err)
	}
	if _, err := loadArchive(tarPath, loadOptions{Mode: modeDisk}); err == nil {
		t.Fatal("truncated archive should be rejected")
	}
}

func TestDiskModePAXOffsets(t *testing.T) {
	longName := strings.Repeat("dir/", 40) + "long.txt"
	entries := []testEntry{
		{name: longName, body: "long content"},
		{name: "after.txt", body: "after"},
	}
	tarPath := writeArchive(t, buildTar(t, entries), "plain")
	fsys, err := loadArchive(tarPath, loadOptions{Mode: modeDisk})
	if err != nil {
		t.Fatalf("loading disk mode PAX archive: %v", err)
	}
	if got := readFile(t, fsys, longName); got != "long content" {
		t.Fatalf("long-name file = %q", got)
	}
	if got := readFile(t, fsys, "after.txt"); got != "after" {
		t.Fatalf("after.txt = %q", got)
	}
}

func TestDiskModeConcurrentAccess(t *testing.T) {
	entries := []testEntry{
		{name: "a.txt", body: "a"},
		{name: "b.txt", body: "b"},
	}
	tarPath := writeArchive(t, buildTar(t, entries), "plain")
	fsys, err := loadArchive(tarPath, loadOptions{Mode: modeDisk})
	if err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 50; j++ {
				for _, name := range []string{"a.txt", "b.txt"} {
					f, err := fsys.Open(name)
					if err != nil {
						t.Errorf("open %s: %v", name, err)
						return
					}
					b, err := io.ReadAll(f)
					_ = f.Close()
					if err != nil {
						t.Errorf("read %s: %v", name, err)
						return
					}
					want := "a"
					if name == "b.txt" {
						want = "b"
					}
					if string(b) != want {
						t.Errorf("%s = %q, want %q", name, b, want)
						return
					}
				}
			}
		}()
	}
	wg.Wait()
}

func TestUnsafePathsAreSkipped(t *testing.T) {
	entries := []testEntry{
		{name: "../evil.txt", body: "evil"},
		{name: "/absolute.txt", body: "absolute"},
		{name: "a/../../escape.txt", body: "escape"},
		{name: "ok.txt", body: "ok"},
		{name: "a/../ok2.txt", body: "ok2"},
	}
	fsys := loadTestFS(t, entries, "plain", loadOptions{})

	for _, name := range []string{"evil.txt", "escape.txt", "absolute.txt"} {
		if _, err := fs.Stat(fsys, name); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("%q should not exist, got %v", name, err)
		}
	}
	if got := readFile(t, fsys, "ok.txt"); got != "ok" {
		t.Fatalf("ok.txt = %q", got)
	}
	if got := readFile(t, fsys, "ok2.txt"); got != "ok2" {
		t.Fatalf("ok2.txt = %q", got)
	}
	if fsys.stats.Skipped != 3 {
		t.Fatalf("skipped = %d, want 3", fsys.stats.Skipped)
	}
}

func TestLimits(t *testing.T) {
	body := string(bytes.Repeat([]byte("x"), 100))
	entries := []testEntry{
		{name: "a.txt", body: body},
		{name: "b.txt", body: body},
	}

	t.Run("max size", func(t *testing.T) {
		tarPath := writeArchive(t, buildTar(t, entries), "plain")
		_, err := loadArchive(tarPath, loadOptions{MaxSize: 150})
		if err == nil {
			t.Fatal("expected an error for max_size")
		}
	})

	t.Run("max size exact", func(t *testing.T) {
		tarPath := writeArchive(t, buildTar(t, entries), "plain")
		if _, err := loadArchive(tarPath, loadOptions{MaxSize: 200}); err != nil {
			t.Fatalf("exact size should be accepted: %v", err)
		}
	})

	t.Run("max files", func(t *testing.T) {
		tarPath := writeArchive(t, buildTar(t, entries), "plain")
		_, err := loadArchive(tarPath, loadOptions{MaxFiles: 1})
		if err == nil {
			t.Fatal("expected an error for max_files")
		}
	})
}

func TestSubdir(t *testing.T) {
	entries := []testEntry{
		{name: "site/index.html", body: "site index"},
		{name: "site/css/style.css", body: "body{}"},
		{name: "site/nested/x.txt", body: "x"},
		{name: "other/secret.txt", body: "secret"},
	}

	fsys := loadTestFS(t, entries, "plain", loadOptions{Subdir: "/site/"})
	if got := readFile(t, fsys, "index.html"); got != "site index" {
		t.Fatalf("index = %q", got)
	}
	if got := readFile(t, fsys, "css/style.css"); got != "body{}" {
		t.Fatalf("css = %q", got)
	}
	if got := readFile(t, fsys, "nested/x.txt"); got != "x" {
		t.Fatalf("nested = %q", got)
	}
	if _, err := fs.Stat(fsys, "other/secret.txt"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("outside subdir should not be visible: %v", err)
	}
	rootEntries, err := fs.ReadDir(fsys, ".")
	if err != nil {
		t.Fatal(err)
	}
	if len(rootEntries) != 3 || rootEntries[0].Name() != "css" || rootEntries[1].Name() != "index.html" || rootEntries[2].Name() != "nested" {
		t.Fatalf("subdir root entries = %v", rootEntries)
	}

	for _, subdir := range []string{"missing", "site/index.html", "../site"} {
		tarPath := writeArchive(t, buildTar(t, entries), "plain")
		if _, err := loadArchive(tarPath, loadOptions{Subdir: subdir}); err == nil {
			t.Fatalf("subdir %q should fail", subdir)
		}
	}
}

func TestLinksAreRejected(t *testing.T) {
	tests := []struct {
		name string
		typ  byte
		want string
	}{
		{"symlink", tar.TypeSymlink, "a symbolic link"},
		{"hardlink", tar.TypeLink, "a hard link"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			entries := []testEntry{
				{name: "index.html", body: "ok"},
				{name: "link", typ: tc.typ, link: "index.html"},
			}
			tarPath := writeArchive(t, buildTar(t, entries), "plain")
			_, err := loadArchive(tarPath, loadOptions{})
			if err == nil {
				t.Fatal("expected the archive to be rejected")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error %q does not mention %q", err, tc.want)
			}
			if !strings.Contains(err.Error(), "only regular files and directories are allowed") {
				t.Fatalf("error %q does not explain the policy", err)
			}
		})
	}
}

func TestFileDirectoryConflict(t *testing.T) {
	entries := []testEntry{
		{name: "a", body: "file"},
		{name: "a/b", body: "child"},
	}
	tarPath := writeArchive(t, buildTar(t, entries), "plain")
	if _, err := loadArchive(tarPath, loadOptions{}); err == nil {
		t.Fatal("expected a file/directory conflict error")
	}
}

func TestDirectoryReadDirFile(t *testing.T) {
	entries := []testEntry{
		{name: "dir/a.txt", body: "a"},
		{name: "dir/b.txt", body: "b"},
		{name: "dir/c.txt", body: "c"},
	}
	fsys := loadTestFS(t, entries, "plain", loadOptions{})

	f, err := fsys.Open("dir")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	rdf, ok := f.(fs.ReadDirFile)
	if !ok {
		t.Fatal("directory does not implement fs.ReadDirFile")
	}

	first, err := rdf.ReadDir(1)
	if err != nil || len(first) != 1 || first[0].Name() != "a.txt" {
		t.Fatalf("first ReadDir(1) = %v, %v", first, err)
	}
	rest, err := rdf.ReadDir(0)
	if err != nil || len(rest) != 2 {
		t.Fatalf("ReadDir(0) = %v, %v", rest, err)
	}
	if _, err := rdf.ReadDir(1); !errors.Is(err, io.EOF) {
		t.Fatalf("expected EOF, got %v", err)
	}
}

func TestEmptyArchive(t *testing.T) {
	fsys := loadTestFS(t, nil, "plain", loadOptions{})
	entries, err := fs.ReadDir(fsys, ".")
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("root entries = %v", entries)
	}
}

func TestModes(t *testing.T) {
	entries := []testEntry{
		{name: "bin/tool", body: "#!/bin/sh", mode: 0o755},
		{name: "private/", typ: tar.TypeDir, mode: 0o750},
	}
	fsys := loadTestFS(t, entries, "plain", loadOptions{})

	info, err := fs.Stat(fsys, "bin/tool")
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o755 {
		t.Fatalf("file mode = %v", info.Mode())
	}

	dirInfo, err := fs.Stat(fsys, "private")
	if err != nil {
		t.Fatal(err)
	}
	if !dirInfo.IsDir() || dirInfo.Mode().Perm() != 0o750 {
		t.Fatalf("dir mode = %v, isDir = %v", dirInfo.Mode(), dirInfo.IsDir())
	}
}

func TestPermissionsAndOwnership(t *testing.T) {
	entries := []testEntry{
		{
			name:  "private.txt",
			body:  "private but served",
			mode:  0o600,
			uid:   1234,
			gid:   5678,
			uname: "alice",
			gname: "staff",
		},
		{name: "zero-mode.txt", body: "zero mode", modeSet: true},
		{name: "setuid.sh", body: "#!/bin/sh", mode: 0o4755},
	}
	tarPath := writeArchive(t, buildTar(t, entries), "plain")

	for _, mode := range []string{"", modeDisk} {
		name := "memory"
		if mode == modeDisk {
			name = "disk"
		}
		t.Run(name, func(t *testing.T) {
			fsys, err := loadArchive(tarPath, loadOptions{Mode: mode})
			if err != nil {
				t.Fatal(err)
			}

			info, err := fs.Stat(fsys, "private.txt")
			if err != nil {
				t.Fatal(err)
			}
			if info.Mode().Perm() != 0o600 {
				t.Fatalf("private.txt mode = %v, want 0600", info.Mode())
			}
			if info.Sys() != nil {
				t.Fatalf("Sys() = %#v, want nil (ownership must not be exposed)", info.Sys())
			}
			if got := readFile(t, fsys, "private.txt"); got != "private but served" {
				t.Fatalf("private.txt = %q; file modes must not restrict serving", got)
			}

			zero, err := fs.Stat(fsys, "zero-mode.txt")
			if err != nil {
				t.Fatal(err)
			}
			if zero.Mode().Perm() != 0o644 {
				t.Fatalf("zero-mode.txt mode = %v, want 0644 fallback", zero.Mode())
			}
			if got := readFile(t, fsys, "zero-mode.txt"); got != "zero mode" {
				t.Fatalf("zero-mode.txt = %q", got)
			}

			setuid, err := fs.Stat(fsys, "setuid.sh")
			if err != nil {
				t.Fatal(err)
			}
			if setuid.Mode().Perm() != 0o755 {
				t.Fatalf("setuid.sh mode = %v, want 0755 (special bits stripped)", setuid.Mode())
			}
			if got := readFile(t, fsys, "setuid.sh"); got != "#!/bin/sh" {
				t.Fatalf("setuid.sh = %q", got)
			}
		})
	}
}

func TestConcurrentAccess(t *testing.T) {
	entries := []testEntry{
		{name: "index.html", body: "hello"},
		{name: "dir/a.txt", body: "a"},
		{name: "dir/b.txt", body: "b"},
	}
	fsys := loadTestFS(t, entries, "plain", loadOptions{})

	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 200; j++ {
				f, err := fsys.Open("dir/a.txt")
				if err != nil {
					t.Errorf("open: %v", err)
					return
				}
				b, err := io.ReadAll(f)
				_ = f.Close()
				if err != nil || string(b) != "a" {
					t.Errorf("read = %q, %v", b, err)
					return
				}
				if _, err := fsys.ReadDir("."); err != nil {
					t.Errorf("readdir: %v", err)
					return
				}
				if _, err := fsys.Stat("index.html"); err != nil {
					t.Errorf("stat: %v", err)
					return
				}
			}
		}()
	}
	wg.Wait()
}

func TestSubdirOnlyLoadsSelectedData(t *testing.T) {
	big := string(bytes.Repeat([]byte("x"), 1<<20))
	entries := []testEntry{
		// Unselected entries come first on purpose: the tar reader must
		// discard their bodies correctly before reaching the selected data.
		{name: "c/index.html", body: big},
		{name: "b/index.html", body: big},
		{name: "a/index.html", body: "site a"},
		{name: "a/assets/x.css", body: "css"},
	}

	for _, compression := range []string{"plain", "gzip", "zstd"} {
		t.Run(compression, func(t *testing.T) {
			// The unselected files (1 MiB each) are larger than max_size.
			// Loading succeeds only if their data is never materialized.
			fsys := loadTestFS(t, entries, compression, loadOptions{
				Subdir:  "a",
				MaxSize: 64 << 10,
			})

			if got := readFile(t, fsys, "index.html"); got != "site a" {
				t.Fatalf("index.html = %q", got)
			}
			if got := readFile(t, fsys, "assets/x.css"); got != "css" {
				t.Fatalf("assets/x.css = %q", got)
			}

			for _, name := range []string{"b/index.html", "c/index.html"} {
				if _, err := fs.Stat(fsys, name); !errors.Is(err, fs.ErrNotExist) {
					t.Fatalf("%s should not be visible, got %v", name, err)
				}
			}

			if want := int64(len("site a") + len("css")); fsys.stats.Bytes != want {
				t.Fatalf("retained bytes = %d, want %d", fsys.stats.Bytes, want)
			}
			if fsys.stats.Files != 2 {
				t.Fatalf("retained files = %d, want 2", fsys.stats.Files)
			}
			if fsys.stats.Ignored != 2 {
				t.Fatalf("ignored entries = %d, want 2", fsys.stats.Ignored)
			}
			if fsys.stats.Dirs != 1 {
				t.Fatalf("directories = %d, want 1 (assets)", fsys.stats.Dirs)
			}

			rootEntries, err := fs.ReadDir(fsys, ".")
			if err != nil {
				t.Fatal(err)
			}
			if len(rootEntries) != 2 || rootEntries[0].Name() != "assets" || rootEntries[1].Name() != "index.html" {
				t.Fatalf("root entries = %v", rootEntries)
			}
		})
	}
}

func TestLinksOutsideSubdirAreRejected(t *testing.T) {
	entries := []testEntry{
		{name: "site/index.html", body: "ok"},
		{name: "other/link", typ: tar.TypeSymlink, link: "../site/index.html"},
	}
	tarPath := writeArchive(t, buildTar(t, entries), "plain")
	_, err := loadArchive(tarPath, loadOptions{Subdir: "site"})
	if err == nil {
		t.Fatal("expected a link outside the subdir to reject the whole archive")
	}
	if !strings.Contains(err.Error(), "symbolic link") {
		t.Fatalf("error %q does not mention the symbolic link", err)
	}
}

func TestSpecialEntriesAreRejected(t *testing.T) {
	entries := []testEntry{
		{name: "index.html", body: "ok"},
		{name: "fifo", typ: tar.TypeFifo},
	}
	tarPath := writeArchive(t, buildTar(t, entries), "plain")
	_, err := loadArchive(tarPath, loadOptions{})
	if err == nil {
		t.Fatal("expected a FIFO entry to reject the archive")
	}
	if !strings.Contains(err.Error(), "FIFO") {
		t.Fatalf("error %q does not mention the FIFO", err)
	}
}

func TestPAXGlobalHeaderAllowed(t *testing.T) {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	err := tw.WriteHeader(&tar.Header{
		Name:       "pax_global_header",
		Typeflag:   tar.TypeXGlobalHeader,
		Format:     tar.FormatPAX,
		PAXRecords: map[string]string{"comment": "metadata"},
	})
	if err != nil {
		t.Fatalf("writing PAX global header: %v", err)
	}
	err = tw.WriteHeader(&tar.Header{
		Name:     "index.html",
		Typeflag: tar.TypeReg,
		Mode:     0o644,
		Size:     int64(len("ok")),
		ModTime:  testModTime,
	})
	if err != nil {
		t.Fatalf("writing regular header: %v", err)
	}
	if _, err := tw.Write([]byte("ok")); err != nil {
		t.Fatalf("writing regular body: %v", err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}

	tarPath := writeArchive(t, buf.Bytes(), "plain")
	for _, mode := range []string{"", modeDisk} {
		fsys, err := loadArchive(tarPath, loadOptions{Mode: mode})
		if err != nil {
			t.Fatalf("PAX global metadata should not reject mode %q: %v", mode, err)
		}
		if got := readFile(t, fsys, "index.html"); got != "ok" {
			t.Fatalf("mode %q: index.html = %q", mode, got)
		}
	}
}

func TestDiskModeEmptyArchive(t *testing.T) {
	tarPath := writeArchive(t, buildTar(t, nil), "plain")
	fsys, err := loadArchive(tarPath, loadOptions{Mode: modeDisk})
	if err != nil {
		t.Fatalf("loading empty disk mode archive: %v", err)
	}
	rootEntries, err := fs.ReadDir(fsys, ".")
	if err != nil {
		t.Fatal(err)
	}
	if len(rootEntries) != 0 {
		t.Fatalf("root entries = %v", rootEntries)
	}
}

func TestSubdirEmptyDirectory(t *testing.T) {
	entries := []testEntry{
		{name: "empty/", typ: tar.TypeDir},
		{name: "other/x.txt", body: "x"},
	}
	fsys := loadTestFS(t, entries, "plain", loadOptions{Subdir: "empty"})

	if _, err := fs.Stat(fsys, "."); err != nil {
		t.Fatalf("stat root: %v", err)
	}
	rootEntries, err := fs.ReadDir(fsys, ".")
	if err != nil {
		t.Fatal(err)
	}
	if len(rootEntries) != 0 {
		t.Fatalf("root entries = %v", rootEntries)
	}
	if fsys.stats.Ignored != 1 {
		t.Fatalf("ignored entries = %d, want 1", fsys.stats.Ignored)
	}
	if fsys.stats.Dirs != 0 {
		t.Fatalf("directories = %d, want 0", fsys.stats.Dirs)
	}
}

func TestSubdirMustBeDirectory(t *testing.T) {
	entries := []testEntry{{name: "site", body: "not a directory"}}
	tarPath := writeArchive(t, buildTar(t, entries), "plain")
	if _, err := loadArchive(tarPath, loadOptions{Subdir: "site"}); err == nil {
		t.Fatal("expected subdir to fail when it is a regular file")
	}
}

func TestParseSize(t *testing.T) {
	tests := map[string]int64{
		"0":       0,
		"1024":    1024,
		"1KB":     1000,
		"1KiB":    1024,
		"1.5MiB":  1572864,
		"2G":      2000000000,
		"1TiB":    1 << 40,
		" 8 MiB ": 8 << 20,
	}
	for input, want := range tests {
		got, err := parseSize(input)
		if err != nil {
			t.Fatalf("parseSize(%q): %v", input, err)
		}
		if got != want {
			t.Fatalf("parseSize(%q) = %d, want %d", input, got, want)
		}
	}

	for _, input := range []string{"", "abc", "-1", "1XB", "1.2.3MiB"} {
		if _, err := parseSize(input); err == nil {
			t.Fatalf("parseSize(%q) should fail", input)
		}
	}
}

func TestUnmarshalCaddyfile(t *testing.T) {
	input := `taroot /srv/site.tar.gz {
		subdir public
		max_size 1.5MiB
		max_files 42
	}`
	var tr TarRoot
	if err := tr.UnmarshalCaddyfile(caddyfile.NewTestDispenser(input)); err != nil {
		t.Fatal(err)
	}
	if tr.Archive != "/srv/site.tar.gz" {
		t.Fatalf("archive = %q", tr.Archive)
	}
	if tr.Subdir != "public" {
		t.Fatalf("subdir = %q", tr.Subdir)
	}
	if tr.MaxSize != 1572864 {
		t.Fatalf("max_size = %d", tr.MaxSize)
	}
	if tr.MaxFiles != 42 {
		t.Fatalf("max_files = %d", tr.MaxFiles)
	}

	var inline TarRoot
	if err := inline.UnmarshalCaddyfile(caddyfile.NewTestDispenser("taroot /tmp/site.tar")); err != nil {
		t.Fatal(err)
	}
	if inline.Archive != "/tmp/site.tar" {
		t.Fatalf("inline archive = %q", inline.Archive)
	}

	var block TarRoot
	err := block.UnmarshalCaddyfile(caddyfile.NewTestDispenser("taroot {\n\tarchive /tmp/a.tar\n}"))
	if err != nil {
		t.Fatal(err)
	}
	if block.Archive != "/tmp/a.tar" {
		t.Fatalf("block archive = %q", block.Archive)
	}

	var disk TarRoot
	if err := disk.UnmarshalCaddyfile(caddyfile.NewTestDispenser("taroot /tmp/a.tar {\n\tmode disk\n}")); err != nil {
		t.Fatal(err)
	}
	if disk.Mode != "disk" {
		t.Fatalf("mode = %q, want disk", disk.Mode)
	}

	for _, input := range []string{
		"taroot",
		"taroot {\n\tmax_size 1MiB\n}",
		"taroot /a.tar /b.tar",
		"taroot /a.tar {\n\tnope\n}",
		"taroot /a.tar {\n\tmax_files 0\n}",
		"taroot /a.tar {\n\tmax_size nope\n}",
		"taroot /a.tar {\n\tmode nope\n}",
		"taroot /a.tar {\n\tmode disk\n\tmax_size 1MiB\n}",
	} {
		var tr TarRoot
		if err := tr.UnmarshalCaddyfile(caddyfile.NewTestDispenser(input)); err == nil {
			t.Fatalf("input %q should fail", input)
		}
	}
}
