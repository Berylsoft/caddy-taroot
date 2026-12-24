package taroot

import (
	"bytes"
	"errors"
	"io"
	"io/fs"
	"time"
)

var errNotDirectory = errors.New("not a directory")

// fileInfo implements fs.FileInfo for both files and directories.
type fileInfo struct {
	name    string
	size    int64
	mode    fs.FileMode
	modTime time.Time
	dir     bool
}

func (fi *fileInfo) Name() string       { return fi.name }
func (fi *fileInfo) Size() int64        { return fi.size }
func (fi *fileInfo) Mode() fs.FileMode  { return fi.mode }
func (fi *fileInfo) ModTime() time.Time { return fi.modTime }
func (fi *fileInfo) IsDir() bool        { return fi.dir }

// Sys returns nil: ownership metadata from the tar header is not exposed.
func (fi *fileInfo) Sys() any { return nil }

// dirEntry implements fs.DirEntry.
type dirEntry struct {
	fi *fileInfo
}

func (d dirEntry) Name() string               { return d.fi.name }
func (d dirEntry) IsDir() bool                { return d.fi.dir }
func (d dirEntry) Type() fs.FileMode          { return d.fi.mode.Type() }
func (d dirEntry) Info() (fs.FileInfo, error) { return d.fi, nil }

// archiveFile is an opened regular file. It implements io.ReadSeeker, which
// lets Caddy's file server support Range requests through http.ServeContent.
type archiveFile struct {
	fi *fileInfo
	r  *bytes.Reader
}

func (f *archiveFile) Stat() (fs.FileInfo, error) { return f.fi, nil }
func (f *archiveFile) Read(p []byte) (int, error) { return f.r.Read(p) }
func (f *archiveFile) Close() error               { return nil }

func (f *archiveFile) Seek(offset int64, whence int) (int64, error) {
	return f.r.Seek(offset, whence)
}

// dirFile is an opened directory. It implements fs.ReadDirFile as required
// by directory browsing in Caddy's file server.
type dirFile struct {
	fi      *fileInfo
	entries []fs.DirEntry
	offset  int
}

func (d *dirFile) Stat() (fs.FileInfo, error) { return d.fi, nil }
func (d *dirFile) Close() error               { return nil }

func (d *dirFile) Read([]byte) (int, error) {
	return 0, &fs.PathError{Op: "read", Path: d.fi.name, Err: errNotDirectory}
}

func (d *dirFile) ReadDir(n int) ([]fs.DirEntry, error) {
	if n <= 0 {
		entries := copyDirEntries(d.entries[d.offset:])
		d.offset = len(d.entries)
		return entries, nil
	}
	if d.offset >= len(d.entries) {
		return nil, io.EOF
	}
	end := d.offset + n
	if end > len(d.entries) {
		end = len(d.entries)
	}
	entries := copyDirEntries(d.entries[d.offset:end])
	d.offset = end
	return entries, nil
}

// copyDirEntries returns a copy so callers cannot mutate the shared,
// immutable directory index (several callers, including http.FileServer,
// sort the returned slice in place).
func copyDirEntries(entries []fs.DirEntry) []fs.DirEntry {
	if len(entries) == 0 {
		return nil
	}
	out := make([]fs.DirEntry, len(entries))
	copy(out, entries)
	return out
}

// Open implements fs.FS.
func (a *archiveFS) Open(name string) (fs.File, error) {
	n, err := a.lookup(name, "open")
	if err != nil {
		return nil, err
	}

	if n.dir {
		return &dirFile{fi: n.fi, entries: n.dirents}, nil
	}
	if a.disk != nil {
		return a.disk.open(n)
	}
	return &archiveFile{fi: n.fi, r: bytes.NewReader(n.data)}, nil
}

// Stat implements fs.StatFS.
func (a *archiveFS) Stat(name string) (fs.FileInfo, error) {
	n, err := a.lookup(name, "stat")
	if err != nil {
		return nil, err
	}
	return n.fi, nil
}

// ReadDir implements fs.ReadDirFS. The returned entries are sorted by name,
// as required by the interface.
func (a *archiveFS) ReadDir(name string) ([]fs.DirEntry, error) {
	n, err := a.lookup(name, "readdir")
	if err != nil {
		return nil, err
	}
	if !n.dir {
		return nil, &fs.PathError{Op: "readdir", Path: name, Err: errNotDirectory}
	}
	return copyDirEntries(n.dirents), nil
}

func (a *archiveFS) lookup(name, op string) (*node, error) {
	name = normalizeFSPath(name)
	if !fs.ValidPath(name) {
		return nil, &fs.PathError{Op: op, Path: name, Err: fs.ErrInvalid}
	}
	n, ok := a.nodes[name]
	if !ok {
		return nil, &fs.PathError{Op: op, Path: name, Err: fs.ErrNotExist}
	}
	return n, nil
}

var (
	_ fs.File        = (*archiveFile)(nil)
	_ io.ReadSeeker  = (*archiveFile)(nil)
	_ fs.ReadDirFile = (*dirFile)(nil)
	_ fs.FS          = (*archiveFS)(nil)
	_ fs.StatFS      = (*archiveFS)(nil)
	_ fs.ReadDirFS   = (*archiveFS)(nil)
)
