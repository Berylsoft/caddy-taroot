package taroot

import (
	"archive/tar"
	"bufio"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/klauspost/compress/zstd"
)

const (
	// defaultMaxSize is the default limit on the total uncompressed size of
	// the archive's regular files.
	defaultMaxSize int64 = 256 << 20

	// defaultMaxFiles is the default limit on the number of archive entries.
	defaultMaxFiles = 100_000

	// maxPathLen is a sanity limit for entry names inside the archive.
	maxPathLen = 4096
)

type loadOptions struct {
	MaxSize  int64
	MaxFiles int
	Subdir   string
	Mode     string
}

type archiveStats struct {
	Kind    string
	Mode    string
	Files   int
	Dirs    int
	Skipped int
	Ignored int
	Bytes   int64
}

// rawEntry is one entry read from the tar stream before the tree is built.
type rawEntry struct {
	typ     byte
	data    []byte
	offset  int64
	size    int64
	modTime time.Time
	mode    fs.FileMode
}

// loadArchive reads filename, decompresses it if necessary, verifies and
// indexes every entry, and returns an immutable file system index.
func loadArchive(filename string, opts loadOptions) (*archiveFS, error) {
	mode, err := normalizeMode(opts.Mode)
	if err != nil {
		return nil, err
	}
	opts.Mode = mode

	if opts.MaxSize < 0 {
		return nil, errors.New("max_size cannot be negative")
	}
	if opts.MaxFiles < 0 {
		return nil, errors.New("max_files cannot be negative")
	}
	if mode == modeDisk && opts.MaxSize > 0 {
		return nil, fmt.Errorf("max_size cannot be used with mode %q", modeDisk)
	}
	if mode == modeMemory && opts.MaxSize == 0 {
		opts.MaxSize = defaultMaxSize
	}
	if opts.MaxFiles == 0 {
		opts.MaxFiles = defaultMaxFiles
	}

	subdir, err := normalizeSubdir(opts.Subdir)
	if err != nil {
		return nil, err
	}

	f, err := os.Open(filename)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	fileInfo, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if fileInfo.IsDir() {
		return nil, fmt.Errorf("%s is a directory, not a tar archive", filename)
	}
	if !fileInfo.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", filename)
	}

	sourcePath := filename
	if mode == modeDisk {
		sourcePath, err = filepath.Abs(filename)
		if err != nil {
			return nil, fmt.Errorf("resolving archive path: %w", err)
		}
	}

	var (
		reader      io.Reader
		closeReader func()
		kind        string
	)
	if mode == modeDisk {
		// Disk mode requires an uncompressed tar: its file payloads must be
		// addressable at fixed offsets later.
		magic := make([]byte, 4)
		n, readErr := f.ReadAt(magic, 0)
		if readErr != nil && !errors.Is(readErr, io.EOF) {
			return nil, fmt.Errorf("reading archive header: %w", readErr)
		}
		kind = detectCompression(magic[:n])
		if kind != "tar" {
			return nil, fmt.Errorf("mode %q only supports uncompressed tar archives; archive looks like %s", modeDisk, kind)
		}
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			return nil, fmt.Errorf("seeking archive: %w", err)
		}
		reader = f
		closeReader = func() {}
	} else {
		br := bufio.NewReaderSize(f, 64<<10)
		reader, closeReader, kind, err = decompressor(br, opts.MaxSize)
		if err != nil {
			return nil, err
		}
	}
	defer closeReader()

	entries, stats, err := readTar(reader, opts, subdir)
	if err != nil {
		return nil, err
	}
	stats.Kind = kind
	stats.Mode = mode

	if mode == modeDisk {
		for name, e := range entries {
			if e.typ != tar.TypeReg {
				continue
			}
			if e.offset < 0 || e.size < 0 || e.offset > fileInfo.Size() || e.size > fileInfo.Size()-e.offset {
				return nil, fmt.Errorf("archive entry %q extends beyond the archive file", name)
			}
		}
	}

	tree, err := buildTree(entries, fileInfo.ModTime())
	if err != nil {
		return nil, err
	}
	if mode == modeDisk {
		tree.disk = &diskSource{path: sourcePath, info: fileInfo}
	}

	if subdir != "" {
		tree, err = tree.subtree(subdir)
		if err != nil {
			return nil, err
		}
	}

	stats.Dirs = tree.countDirs()
	tree.stats = stats
	return tree, nil
}

// detectCompression identifies the compression format from magic bytes.
func detectCompression(magic []byte) string {
	switch {
	case len(magic) >= 2 && magic[0] == 0x1f && magic[1] == 0x8b:
		return "gzip"
	case len(magic) >= 4 && magic[0] == 0x28 && magic[1] == 0xb5 && magic[2] == 0x2f && magic[3] == 0xfd:
		return "zstd"
	default:
		return "tar"
	}
}

// decompressor wraps br with the decompressor matching its first bytes. The
// file extension is deliberately ignored: a .tar file containing a gzip stream
// is handled correctly, and a .tar.gz file that is not actually compressed is
// treated as plain tar.
func decompressor(br *bufio.Reader, maxSize int64) (io.Reader, func(), string, error) {
	magic, err := br.Peek(4)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, nil, "", fmt.Errorf("reading archive header: %w", err)
	}

	switch kind := detectCompression(magic); kind {
	case "gzip":
		zr, err := gzip.NewReader(br)
		if err != nil {
			return nil, nil, "", fmt.Errorf("opening gzip stream: %w", err)
		}
		return zr, func() { _ = zr.Close() }, kind, nil

	case "zstd":
		// Allow a decompression window big enough for the configured limit,
		// but not the zstd default of 64 GiB, so a hostile frame cannot make
		// the decoder allocate an unreasonable amount of memory.
		maxWindow := uint64(64 << 20)
		if maxSize > 0 {
			if doubled := uint64(maxSize) * 2; doubled > maxWindow {
				maxWindow = doubled
			}
		}
		zr, err := zstd.NewReader(br,
			zstd.WithDecoderConcurrency(1),
			zstd.WithDecoderMaxMemory(maxWindow),
		)
		if err != nil {
			return nil, nil, "", fmt.Errorf("opening zstd stream: %w", err)
		}
		return zr, func() { zr.Close() }, kind, nil

	default:
		return br, func() {}, kind, nil
	}
}

// readTar consumes the tar stream and returns the raw entries keyed by their
// cleaned, archive-relative path. Unsafe paths are skipped (and counted);
// entries outside subdir are ignored without retaining their contents.
// Unsupported entry types and resource limit violations are fatal.
func readTar(r io.Reader, opts loadOptions, subdir string) (map[string]*rawEntry, archiveStats, error) {
	entries := make(map[string]*rawEntry)
	var stats archiveStats
	var total int64
	seen := 0
	disk := opts.Mode == modeDisk

	tr := tar.NewReader(r)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, stats, fmt.Errorf("reading tar archive: %w", err)
		}

		seen++
		if seen > opts.MaxFiles {
			return nil, stats, fmt.Errorf("archive contains more than %d entries (max_files)", opts.MaxFiles)
		}

		var dataOffset int64
		if disk {
			// The underlying reader is the archive file. tar.Reader uses Seek
			// to skip the previous entry's payload and reads one header block
			// at a time, so this position is the first payload byte of hdr.
			seeker, ok := r.(io.Seeker)
			if !ok {
				return nil, stats, errors.New("internal error: disk mode requires a seekable archive reader")
			}
			dataOffset, err = seeker.Seek(0, io.SeekCurrent)
			if err != nil {
				return nil, stats, fmt.Errorf("reading archive position: %w", err)
			}
		}

		// Only regular files and directories are allowed. Validate this before
		// the subdir filter so that a link anywhere in the archive rejects the
		// whole configuration, even if it is outside the selected subtree.
		switch hdr.Typeflag {
		case tar.TypeXGlobalHeader:
			// PAX global metadata, not a file system entry.
			continue
		case tar.TypeDir, tar.TypeReg, tar.TypeRegA:
			// allowed
		default:
			return nil, stats, fmt.Errorf("archive entry %q is %s; only regular files and directories are allowed", hdr.Name, entryTypeDescription(hdr.Typeflag))
		}

		if (hdr.Typeflag == tar.TypeReg || hdr.Typeflag == tar.TypeRegA) && hdr.Size < 0 {
			return nil, stats, fmt.Errorf("archive entry %q has a negative size", hdr.Name)
		}

		name, ok := sanitizeEntryName(hdr.Name)
		if !ok {
			stats.Skipped++
			continue
		}
		if !underSubdir(name, subdir) {
			stats.Ignored++
			continue
		}

		if hdr.Typeflag == tar.TypeDir {
			entries[name] = &rawEntry{
				typ:     tar.TypeDir,
				modTime: hdr.ModTime,
				mode:    entryMode(hdr, true),
			}
			continue
		}

		if disk {
			entries[name] = &rawEntry{
				typ:     tar.TypeReg,
				offset:  dataOffset,
				size:    hdr.Size,
				modTime: hdr.ModTime,
				mode:    entryMode(hdr, false),
			}
			stats.Files++
			stats.Bytes += hdr.Size
			continue
		}

		if hdr.Size > opts.MaxSize-total {
			return nil, stats, fmt.Errorf("archive exceeds the maximum uncompressed size of %d bytes (max_size)", opts.MaxSize)
		}
		if hdr.Size > int64(maxInt()) {
			return nil, stats, fmt.Errorf("archive entry %q is too large to load", name)
		}
		total += hdr.Size
		data := make([]byte, int(hdr.Size))
		if _, err := io.ReadFull(tr, data); err != nil {
			return nil, stats, fmt.Errorf("reading archive entry %q: %w", name, err)
		}
		entries[name] = &rawEntry{
			typ:     tar.TypeReg,
			data:    data,
			size:    hdr.Size,
			modTime: hdr.ModTime,
			mode:    entryMode(hdr, false),
		}
		stats.Files++
		stats.Bytes += hdr.Size
	}

	return entries, stats, nil
}

// entryTypeDescription describes an unsupported tar entry type for errors.
func entryTypeDescription(flag byte) string {
	switch flag {
	case tar.TypeSymlink:
		return "a symbolic link"
	case tar.TypeLink:
		return "a hard link"
	case tar.TypeChar:
		return "a character device"
	case tar.TypeBlock:
		return "a block device"
	case tar.TypeFifo:
		return "a FIFO"
	case tar.TypeGNUSparse:
		return "a sparse file"
	default:
		return fmt.Sprintf("an unsupported entry type %q", flag)
	}
}

// sanitizeEntryName turns a tar header name into a valid fs.FS path. It
// returns false for anything that could escape the archive root, is not a
// valid fs path, or is impossibly long.
func sanitizeEntryName(name string) (string, bool) {
	if name == "" || strings.ContainsRune(name, '\x00') {
		return "", false
	}
	if strings.HasPrefix(name, "/") {
		return "", false
	}

	cleaned := path.Clean(name)
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return "", false
	}
	if len(cleaned) > maxPathLen {
		return "", false
	}
	if !fs.ValidPath(cleaned) {
		return "", false
	}
	return cleaned, true
}

// underSubdir reports whether name is the selected subdirectory itself or
// lies below it. An empty subdir selects the whole archive.
func underSubdir(name, subdir string) bool {
	if subdir == "" {
		return true
	}
	return name == subdir || strings.HasPrefix(name, subdir+"/")
}

// entryMode reads only the permission bits from the tar header and returns
// them as fs.FileMode. Ownership fields (UID/GID, user and group names) are
// intentionally not read. A zero mode falls back to 0644 for files and 0755
// for directories.
func entryMode(hdr *tar.Header, dir bool) fs.FileMode {
	mode := hdr.FileInfo().Mode().Perm()
	if mode == 0 {
		if dir {
			return 0o755
		}
		return 0o644
	}
	return mode
}

func maxInt() int {
	return int(^uint(0) >> 1)
}

// node is a single immutable file or directory in the in-memory tree.
type node struct {
	name    string
	dir     bool
	data    []byte
	offset  int64
	size    int64
	modTime time.Time
	mode    fs.FileMode
	entries []*node
	dirents []fs.DirEntry
	fi      *fileInfo
}

// buildTree turns the flat entry map into a directory tree with implicit
// parent directories, sorted children, and cached FileInfos.
func buildTree(entries map[string]*rawEntry, fallbackModTime time.Time) (*archiveFS, error) {
	nodes := map[string]*node{
		".": {name: ".", dir: true, mode: 0o755},
	}

	paths := make([]string, 0, len(entries))
	for p := range entries {
		paths = append(paths, p)
	}
	sort.Strings(paths)

	for _, p := range paths {
		e := entries[p]

		// Make sure every parent directory exists. Paths are sorted, so a
		// parent is always processed before its children when it has an
		// explicit entry; implicit parents are created here.
		for parent := path.Dir(p); parent != "."; parent = path.Dir(parent) {
			n, ok := nodes[parent]
			if !ok {
				nodes[parent] = &node{name: path.Base(parent), dir: true, mode: 0o755}
				continue
			}
			if !n.dir {
				return nil, fmt.Errorf("archive entry %q is both a file and a directory", parent)
			}
		}

		n, ok := nodes[p]
		if !ok {
			n = &node{name: path.Base(p)}
			nodes[p] = n
		} else if n.dir != (e.typ == tar.TypeDir) {
			return nil, fmt.Errorf("archive entry %q is both a file and a directory", p)
		}

		if e.typ == tar.TypeDir {
			n.dir = true
			n.mode = e.mode
			n.modTime = e.modTime
		} else {
			n.dir = false
			n.data = e.data
			n.offset = e.offset
			n.size = e.size
			n.mode = e.mode
			n.modTime = e.modTime
		}
	}

	root := nodes["."]
	for p, n := range nodes {
		if p == "." {
			continue
		}
		parent, ok := nodes[path.Dir(p)]
		if !ok || !parent.dir {
			return nil, fmt.Errorf("archive entry %q has no parent directory", p)
		}
		parent.entries = append(parent.entries, n)
	}

	finalize(root, fallbackModTime)
	return &archiveFS{nodes: nodes}, nil
}

// finalize sorts children and computes metadata bottom-up. Directories without
// a usable timestamp inherit the newest timestamp of their contents.
func finalize(n *node, fallback time.Time) time.Time {
	if !n.dir {
		n.freeze()
		return n.modTime
	}

	sort.Slice(n.entries, func(i, j int) bool {
		return n.entries[i].name < n.entries[j].name
	})

	var newest time.Time
	for _, child := range n.entries {
		if t := finalize(child, fallback); t.After(newest) {
			newest = t
		}
	}
	if n.modTime.IsZero() {
		n.modTime = newest
	}
	if n.modTime.IsZero() {
		n.modTime = fallback
	}
	n.freeze()
	return n.modTime
}

func (n *node) freeze() {
	mode := n.mode.Perm()
	if n.dir {
		mode |= fs.ModeDir
	}
	n.fi = &fileInfo{
		name:    n.name,
		size:    n.size,
		mode:    mode,
		modTime: n.modTime,
		dir:     n.dir,
	}
	if n.dir {
		n.dirents = make([]fs.DirEntry, len(n.entries))
		for i, child := range n.entries {
			n.dirents[i] = dirEntry{fi: child.fi}
		}
	}
}

// archiveFS is the immutable file system view over the in-memory tree.
type archiveFS struct {
	nodes map[string]*node
	stats archiveStats
	disk  *diskSource
}

// countDirs reports the number of directories in the tree, excluding the root.
func (a *archiveFS) countDirs() int {
	count := 0
	for name, n := range a.nodes {
		if name != "." && n.dir {
			count++
		}
	}
	return count
}

// normalizeFSPath converts the OS-specific separators that Caddy's file
// server may produce on Windows into the slash-separated paths used by tar.
func normalizeFSPath(name string) string {
	if runtime.GOOS == "windows" {
		// Caddy's file server joins paths with the OS separator and may
		// leave a trailing backslash on directories before stats them.
		name = strings.ReplaceAll(name, `\`, "/")
		name = strings.TrimSuffix(name, "/")
	}
	return name
}

// subtree returns a new view rooted at subdir. Data is shared; only the
// directory metadata is copied.
func (a *archiveFS) subtree(subdir string) (*archiveFS, error) {
	root, ok := a.nodes[subdir]
	if !ok {
		return nil, fmt.Errorf("subdir %q not found in archive", subdir)
	}
	if !root.dir {
		return nil, fmt.Errorf("subdir %q is not a directory in archive", subdir)
	}

	nodes := make(map[string]*node, len(a.nodes))
	var clone func(rel string, src *node) *node
	clone = func(rel string, src *node) *node {
		name := "."
		if rel != "." {
			name = path.Base(rel)
		}
		dst := &node{
			name:    name,
			dir:     src.dir,
			data:    src.data,
			offset:  src.offset,
			size:    src.size,
			modTime: src.modTime,
			mode:    src.mode,
		}
		if src.dir {
			for _, child := range src.entries {
				childRel := child.name
				if rel != "." {
					childRel = rel + "/" + child.name
				}
				dst.entries = append(dst.entries, clone(childRel, child))
			}
		}
		dst.freeze()
		nodes[rel] = dst
		return dst
	}
	clone(".", root)

	return &archiveFS{nodes: nodes, stats: a.stats, disk: a.disk}, nil
}

// normalizeSubdir validates and cleans a configured archive subdirectory.
func normalizeSubdir(subdir string) (string, error) {
	subdir = strings.TrimSpace(subdir)
	subdir = strings.Trim(subdir, "/")
	if subdir == "" {
		return "", nil
	}

	cleaned := path.Clean(subdir)
	if cleaned == "." {
		return "", nil
	}
	if cleaned == ".." || strings.HasPrefix(cleaned, "../") || !fs.ValidPath(cleaned) {
		return "", fmt.Errorf("invalid subdir %q: must be a relative path inside the archive", subdir)
	}
	return cleaned, nil
}
