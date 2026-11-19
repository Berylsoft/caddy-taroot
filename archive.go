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
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/klauspost/compress/zstd"
	"go.uber.org/zap"
)

const (
	// defaultMaxSize is the default limit on the total uncompressed size of
	// the archive's regular files.
	defaultMaxSize int64 = 256 << 20

	// defaultMaxFiles is the default limit on the number of archive entries.
	defaultMaxFiles = 100_000

	// maxLinkHops bounds symlink chain resolution, similar to the kernel's
	// ELOOP limit.
	maxLinkHops = 40

	// maxPathLen is a sanity limit for entry names inside the archive.
	maxPathLen = 4096
)

type loadOptions struct {
	MaxSize  int64
	MaxFiles int
	Subdir   string
}

type archiveStats struct {
	Kind    string
	Files   int
	Dirs    int
	Links   int
	Skipped int
	Ignored int
	Bytes   int64
}

// rawEntry is one entry read from the tar stream before the tree is built.
type rawEntry struct {
	typ     byte
	link    string
	data    []byte
	modTime time.Time
	mode    fs.FileMode
}

// loadArchive reads filename, decompresses it if necessary, verifies and
// indexes every entry, and returns an immutable in-memory file system.
func loadArchive(filename string, opts loadOptions, logger *zap.Logger) (*archiveFS, error) {
	if logger == nil {
		logger = zap.NewNop()
	}
	if opts.MaxSize < 0 {
		return nil, errors.New("max_size cannot be negative")
	}
	if opts.MaxFiles < 0 {
		return nil, errors.New("max_files cannot be negative")
	}
	if opts.MaxSize == 0 {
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

	br := bufio.NewReaderSize(f, 64<<10)
	reader, closeReader, kind, err := decompressor(br, opts.MaxSize)
	if err != nil {
		return nil, err
	}
	defer closeReader()

	entries, stats, err := readTar(reader, opts, subdir)
	if err != nil {
		return nil, err
	}
	stats.Kind = kind

	if err := resolveLinks(entries, &stats, logger); err != nil {
		return nil, err
	}

	tree, err := buildTree(entries, fileInfo.ModTime())
	if err != nil {
		return nil, err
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

// decompressor detects the compression format from the first bytes of the
// archive. The file extension is deliberately ignored: a .tar file containing
// a gzip stream is handled correctly, and a .tar.gz file that is not actually
// compressed is treated as plain tar.
func decompressor(br *bufio.Reader, maxSize int64) (io.Reader, func(), string, error) {
	magic, err := br.Peek(4)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, nil, "", fmt.Errorf("reading archive header: %w", err)
	}

	switch {
	case len(magic) >= 2 && magic[0] == 0x1f && magic[1] == 0x8b:
		zr, err := gzip.NewReader(br)
		if err != nil {
			return nil, nil, "", fmt.Errorf("opening gzip stream: %w", err)
		}
		return zr, func() { _ = zr.Close() }, "gzip", nil

	case len(magic) >= 4 && magic[0] == 0x28 && magic[1] == 0xb5 && magic[2] == 0x2f && magic[3] == 0xfd:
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
		return zr, func() { zr.Close() }, "zstd", nil

	default:
		return br, func() {}, "tar", nil
	}
}

// readTar consumes the tar stream and returns the raw entries keyed by their
// cleaned, archive-relative path. Unsafe paths are skipped (and counted);
// entries outside subdir are ignored without retaining their contents;
// resource limits are fatal.
func readTar(r io.Reader, opts loadOptions, subdir string) (map[string]*rawEntry, archiveStats, error) {
	entries := make(map[string]*rawEntry)
	var stats archiveStats
	var total int64
	seen := 0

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

		name, ok := sanitizeEntryName(hdr.Name)
		if !ok {
			stats.Skipped++
			continue
		}
		if !underSubdir(name, subdir) {
			stats.Ignored++
			continue
		}

		switch hdr.Typeflag {
		case tar.TypeDir:
			entries[name] = &rawEntry{
				typ:     tar.TypeDir,
				modTime: hdr.ModTime,
				mode:    entryMode(hdr, true),
			}

		case tar.TypeReg, tar.TypeRegA:
			if hdr.Size < 0 {
				return nil, stats, fmt.Errorf("archive entry %q has a negative size", name)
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
				modTime: hdr.ModTime,
				mode:    entryMode(hdr, false),
			}
			stats.Files++
			stats.Bytes += hdr.Size

		case tar.TypeSymlink, tar.TypeLink:
			entries[name] = &rawEntry{
				typ:     hdr.Typeflag,
				link:    hdr.Linkname,
				modTime: hdr.ModTime,
				mode:    entryMode(hdr, false),
			}
			stats.Links++

		default:
			// Character/block devices, FIFOs, sparse files, etc. are not
			// meaningful for a web root and are skipped.
			stats.Skipped++
		}
	}

	return entries, stats, nil
}

// sanitizeEntryName turns a tar header name into a valid fs.FS path. It
// returns false for anything that could escape the archive root, is not a
// valid fs path, or is impossibly long.
// underSubdir reports whether name is the selected subdirectory itself or
// lies below it. An empty subdir selects the whole archive.
func underSubdir(name, subdir string) bool {
	if subdir == "" {
		return true
	}
	return name == subdir || strings.HasPrefix(name, subdir+"/")
}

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

// resolveLinks replaces symlink and hardlink entries with a reference to the
// data of the file they point at. Links that are broken, escape the archive,
// point at a directory, or form a cycle are removed with a warning.
func resolveLinks(entries map[string]*rawEntry, stats *archiveStats, logger *zap.Logger) error {
	paths := make([]string, 0, len(entries))
	for p := range entries {
		paths = append(paths, p)
	}
	sort.Strings(paths)

	for _, p := range paths {
		e := entries[p]
		if e.typ != tar.TypeSymlink && e.typ != tar.TypeLink {
			continue
		}

		target, err := resolveEntry(entries, p, 0)
		if err != nil {
			logger.Warn("skipping link that cannot be resolved inside the archive",
				zap.String("path", p),
				zap.String("target", e.link),
				zap.Error(err),
			)
			delete(entries, p)
			stats.Skipped++
			continue
		}

		e.typ = tar.TypeReg
		e.data = target.data
		e.mode = target.mode
		if !target.modTime.IsZero() {
			e.modTime = target.modTime
		}
		e.link = ""
	}
	return nil
}

func resolveEntry(entries map[string]*rawEntry, name string, depth int) (*rawEntry, error) {
	if depth > maxLinkHops {
		return nil, errors.New("too many levels of symbolic links")
	}

	e, ok := entries[name]
	if !ok {
		return nil, fs.ErrNotExist
	}

	switch e.typ {
	case tar.TypeReg, tar.TypeRegA:
		return e, nil
	case tar.TypeDir:
		return nil, errors.New("target is a directory")
	case tar.TypeSymlink, tar.TypeLink:
		target, ok := linkTarget(name, e)
		if !ok {
			return nil, errors.New("link target escapes the archive root")
		}
		return resolveEntry(entries, target, depth+1)
	default:
		return nil, errors.New("unsupported link target")
	}
}

// linkTarget computes the archive-relative path a link points at. Symlink
// targets are relative to the directory containing the link (absolute targets
// are interpreted relative to the archive root, like a chroot), while hardlink
// targets are archive-relative by definition.
func linkTarget(from string, e *rawEntry) (string, bool) {
	if e.typ == tar.TypeSymlink && !strings.HasPrefix(e.link, "/") {
		return cleanRelativeTarget(path.Join(path.Dir(from), e.link))
	}
	return cleanRootTarget(e.link)
}

func cleanRootTarget(target string) (string, bool) {
	cleaned := path.Clean(strings.TrimPrefix(target, "/"))
	return validCleanTarget(cleaned)
}

func cleanRelativeTarget(target string) (string, bool) {
	return validCleanTarget(path.Clean(target))
}

func validCleanTarget(cleaned string) (string, bool) {
	if cleaned == "." {
		return ".", true
	}
	if cleaned == ".." || strings.HasPrefix(cleaned, "../") || !fs.ValidPath(cleaned) {
		return "", false
	}
	return cleaned, true
}

// node is a single immutable file or directory in the in-memory tree.
type node struct {
	name    string
	dir     bool
	data    []byte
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
		size:    int64(len(n.data)),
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

	return &archiveFS{nodes: nodes, stats: a.stats}, nil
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
