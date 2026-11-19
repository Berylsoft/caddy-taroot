// Package taroot implements a Caddy file system module (caddy.fs.taroot)
// that serves the contents of a tar archive as the root of a file server.
//
// The archive is read once per file-system entry when the Caddy configuration
// is provisioned. Only the selected subtree is retained in memory; request
// handling therefore never touches the host file system, which makes it
// possible to deploy a complete static site as a single tarball.
//
// Only regular files and directories are accepted. Archives containing
// symbolic links, hard links, devices or other special entries are rejected.
package taroot

import (
	"errors"
	"fmt"
	"io/fs"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/caddyserver/caddy/v2"
	"github.com/caddyserver/caddy/v2/caddyconfig/caddyfile"
	"go.uber.org/zap"
)

func init() {
	caddy.RegisterModule(TarRoot{})
}

// TarRoot is a read-only file system backed by a tar archive held in memory.
//
// It reads one archive file at startup, indexes its entries, and exposes the
// result as an fs.FS. gzip and zstd compression are detected automatically from
// the archive's magic bytes; the file extension is not consulted.
//
// The module is meant to be used with the file_server handler:
//
//	{
//	    filesystem www taroot /srv/site.tar.gz
//	}
//
//	example.com {
//	    fs www
//	    file_server
//	}
//
// Because the file system is rooted at the archive, file_server must not be
// given an absolute root. Requests are resolved purely against the in-memory
// index and are never passed to the operating system.
type TarRoot struct {
	// Archive is the path to the tar archive. Relative paths are interpreted
	// relative to Caddy's working directory, as usual. Required.
	//
	// The format (plain tar, gzip or zstd) is detected from the file contents.
	Archive string `json:"archive,omitempty"`

	// Subdir is an optional directory inside the archive to use as the root
	// of the file system. This is useful for archives that contain a single
	// top-level directory, such as those produced by GitHub, or one archive
	// that contains several independent sites.
	//
	// Only entries inside Subdir are materialized in memory; entries outside
	// it are skipped. gzip and zstd are stream formats, so the archive is
	// still read sequentially to find the selected entries, but data for
	// unselected entries is not retained.
	//
	// It must be a relative path inside the archive. Archives containing
	// symlinks, hardlinks or other non-regular entries are rejected.
	Subdir string `json:"subdir,omitempty"`

	// MaxSize is the maximum total uncompressed size of the regular files
	// that are retained in memory, in bytes. Entries outside Subdir are not
	// counted because they are not materialized. Retained data larger than
	// this is rejected while loading. It guards against decompression bombs.
	//
	// Default: 268435456 (256 MiB)
	MaxSize int64 `json:"max_size,omitempty"`

	// MaxFiles is the maximum number of archive entries (files, directories
	// and links) that will be processed. It guards against archives with an
	// excessive number of entries.
	//
	// Default: 100000
	MaxFiles int `json:"max_files,omitempty"`

	logger *zap.Logger
	fsys   *archiveFS
}

// CaddyModule returns the Caddy module information.
func (TarRoot) CaddyModule() caddy.ModuleInfo {
	return caddy.ModuleInfo{
		ID:  "caddy.fs.taroot",
		New: func() caddy.Module { return new(TarRoot) },
	}
}

// Validate ensures the configuration is sane before the archive is read.
func (t *TarRoot) Validate() error {
	if strings.TrimSpace(t.Archive) == "" {
		return errors.New("archive path is required")
	}
	if t.MaxSize < 0 {
		return errors.New("max_size cannot be negative")
	}
	if t.MaxFiles < 0 {
		return errors.New("max_files cannot be negative")
	}
	if _, err := normalizeSubdir(t.Subdir); err != nil {
		return err
	}
	return nil
}

// Provision reads the archive and builds the in-memory file system.
func (t *TarRoot) Provision(ctx caddy.Context) error {
	if err := t.Validate(); err != nil {
		return err
	}

	t.logger = ctx.Logger()
	start := time.Now()

	fsys, err := loadArchive(t.Archive, loadOptions{
		MaxSize:  t.MaxSize,
		MaxFiles: t.MaxFiles,
		Subdir:   t.Subdir,
	})
	if err != nil {
		return fmt.Errorf("loading archive: %w", err)
	}
	t.fsys = fsys

	t.logger.Info("loaded tar archive",
		zap.String("archive", t.Archive),
		zap.String("format", fsys.stats.Kind),
		zap.Int("files", fsys.stats.Files),
		zap.Int("directories", fsys.stats.Dirs),
		zap.Int("skipped_entries", fsys.stats.Skipped),
		zap.Int("ignored_entries", fsys.stats.Ignored),
		zap.Int64("uncompressed_bytes", fsys.stats.Bytes),
		zap.String("subdir", t.Subdir),
		zap.Duration("duration", time.Since(start)),
	)
	return nil
}

// Open implements fs.FS.
func (t *TarRoot) Open(name string) (fs.File, error) {
	if t == nil || t.fsys == nil {
		return nil, &fs.PathError{Op: "open", Path: name, Err: errNotLoaded}
	}
	return t.fsys.Open(name)
}

// Stat implements fs.StatFS.
func (t *TarRoot) Stat(name string) (fs.FileInfo, error) {
	if t == nil || t.fsys == nil {
		return nil, &fs.PathError{Op: "stat", Path: name, Err: errNotLoaded}
	}
	return t.fsys.Stat(name)
}

// ReadDir implements fs.ReadDirFS.
func (t *TarRoot) ReadDir(name string) ([]fs.DirEntry, error) {
	if t == nil || t.fsys == nil {
		return nil, &fs.PathError{Op: "readdir", Path: name, Err: errNotLoaded}
	}
	return t.fsys.ReadDir(name)
}

// UnmarshalCaddyfile parses the taroot module. Syntax:
//
//	taroot <archive> {
//	    archive   <path>
//	    subdir    <path>
//	    max_size  <size>
//	    max_files <count>
//	}
//
// The archive may be given either as the first argument or with the archive
// subdirective. Sizes accept B, KB, MB, GB, TB, KiB, MiB, GiB and TiB suffixes.
func (t *TarRoot) UnmarshalCaddyfile(d *caddyfile.Dispenser) error {
	d.Next() // consume module name

	args := d.RemainingArgs()
	if len(args) > 1 {
		return d.ArgErr()
	}
	if len(args) == 1 {
		t.Archive = args[0]
	}

	for nesting := d.Nesting(); d.NextBlock(nesting); {
		switch d.Val() {
		case "archive":
			if !d.NextArg() {
				return d.ArgErr()
			}
			t.Archive = d.Val()

		case "subdir":
			if !d.NextArg() {
				return d.ArgErr()
			}
			t.Subdir = d.Val()

		case "max_size":
			if !d.NextArg() {
				return d.ArgErr()
			}
			size, err := parseSize(d.Val())
			if err != nil {
				return d.Errf("parsing max_size: %v", err)
			}
			t.MaxSize = size

		case "max_files":
			if !d.NextArg() {
				return d.ArgErr()
			}
			count, err := strconv.Atoi(d.Val())
			if err != nil || count <= 0 {
				return d.Errf("max_files must be a positive integer")
			}
			t.MaxFiles = count

		default:
			return d.Errf("unrecognized option %q", d.Val())
		}

		if d.NextArg() {
			return d.ArgErr()
		}
	}

	if strings.TrimSpace(t.Archive) == "" {
		return d.Err("archive path is required")
	}
	return nil
}

var errNotLoaded = errors.New("archive is not loaded")

// parseSize parses a byte size such as "256MiB", "10MB" or "1048576".
func parseSize(s string) (int64, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, errors.New("empty size")
	}

	i := 0
	for i < len(s) && (s[i] >= '0' && s[i] <= '9' || s[i] == '.') {
		i++
	}
	number := s[:i]
	unit := strings.ToLower(strings.TrimSpace(s[i:]))
	if number == "" {
		return 0, fmt.Errorf("invalid size %q", s)
	}

	value, err := strconv.ParseFloat(number, 64)
	if err != nil || math.IsNaN(value) || math.IsInf(value, 0) || value < 0 {
		return 0, fmt.Errorf("invalid size %q", s)
	}

	var multiplier float64 = 1
	switch unit {
	case "", "b":
	case "k", "kb":
		multiplier = 1e3
	case "m", "mb":
		multiplier = 1e6
	case "g", "gb":
		multiplier = 1e9
	case "t", "tb":
		multiplier = 1e12
	case "ki", "kib":
		multiplier = 1 << 10
	case "mi", "mib":
		multiplier = 1 << 20
	case "gi", "gib":
		multiplier = 1 << 30
	case "ti", "tib":
		multiplier = 1 << 40
	default:
		return 0, fmt.Errorf("unrecognized size unit %q", unit)
	}

	bytes := value * multiplier
	if bytes > math.MaxInt64 {
		return 0, fmt.Errorf("size %q is too large", s)
	}
	return int64(bytes), nil
}

// Interface guards
var (
	_ caddy.Module          = TarRoot{}
	_ caddy.Validator       = (*TarRoot)(nil)
	_ caddy.Provisioner     = (*TarRoot)(nil)
	_ caddyfile.Unmarshaler = (*TarRoot)(nil)
	_ fs.FS                 = (*TarRoot)(nil)
	_ fs.StatFS             = (*TarRoot)(nil)
	_ fs.ReadDirFS          = (*TarRoot)(nil)
)
