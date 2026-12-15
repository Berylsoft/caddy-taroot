package taroot

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
)

var errArchiveChanged = errors.New("tar archive changed since it was indexed; reload Caddy")

// diskSource identifies the file that was indexed. File contents are read from
// this path on demand because disk mode keeps only offsets in memory.
type diskSource struct {
	path string
	info os.FileInfo
}

// open opens the archive for one request. The file is checked against the file
// that was indexed so that replacing or modifying the archive cannot make stale
// offsets serve unrelated bytes.
func (d *diskSource) open(n *node) (fs.File, error) {
	f, err := os.Open(d.path)
	if err != nil {
		return nil, fmt.Errorf("opening tar archive %s: %v", d.path, err)
	}

	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("stating tar archive %s: %v", d.path, err)
	}

	if !info.Mode().IsRegular() || !os.SameFile(d.info, info) ||
		info.Size() != d.info.Size() || !info.ModTime().Equal(d.info.ModTime()) {
		_ = f.Close()
		return nil, &fs.PathError{Op: "open", Path: d.path, Err: errArchiveChanged}
	}

	return &diskFile{
		fi: n.fi,
		f:  f,
		sr: io.NewSectionReader(f, n.offset, n.size),
	}, nil
}

// diskFile is an opened file inside the archive. Reads and seeks are bounded to
// the file's byte range inside the archive.
type diskFile struct {
	fi *fileInfo
	f  *os.File
	sr *io.SectionReader
}

func (f *diskFile) Stat() (fs.FileInfo, error) { return f.fi, nil }
func (f *diskFile) Read(p []byte) (int, error) { return f.sr.Read(p) }
func (f *diskFile) Seek(offset int64, whence int) (int64, error) {
	return f.sr.Seek(offset, whence)
}
func (f *diskFile) Close() error { return f.f.Close() }

var (
	_ fs.File       = (*diskFile)(nil)
	_ io.ReadSeeker = (*diskFile)(nil)
)
