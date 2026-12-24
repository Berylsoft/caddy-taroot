# caddy-taroot

**English** | [简体中文](README.zh.md)

A [Caddy](https://caddyserver.com) file system module that serves the contents
of a tar archive as the root of `file_server`. The archive — not the host file
system — is the wwwroot.

- Reads exactly one archive at startup. `mode memory` (the default) keeps the
  selected file contents in memory; `mode disk` keeps only an index and reads
  file bytes from an uncompressed tar on demand.
- In memory mode, detects plain tar, gzip and zstd by magic bytes; the file
  extension is irrelevant. Disk mode accepts only uncompressed tar.
- Integrates with the regular `file_server`: `index`, `browse`, `hide`,
  `precompressed`, byte ranges, `ETag`, `Last-Modified` and conditional
  requests all work.
- Skips path traversal and absolute archive names, rejects archives containing
  symlinks, hardlinks or other special entries, and bounds retained memory with
  configurable limits.
- Optional `subdir` selects a directory inside the archive as the root.
  Optional `mode disk` avoids keeping file data in memory for large archives.

## Requirements

Built and tested against **Caddy v2.11.9** with Go 1.26 or newer. The module
uses the `caddy.fs` namespace, the `filesystem` global option and the named `fs`
reference of `file_server`; `go.mod` requires Caddy v2.11.9, so older Caddy
versions are not supported by this build.

## Build

```sh
xcaddy build v2.11.9 \
    --with github.com/Berylsoft/caddy-taroot
```

For local development, build from this checkout:

```sh
xcaddy build v2.11.9 \
    --with github.com/Berylsoft/caddy-taroot=.
```

## Usage

Register the archive under a name with the global `filesystem` option, then
point `file_server` at that name:

```caddyfile
{
    filesystem www taroot /srv/www.tar.gz
}

example.com {
    fs www
    file_server
}
```

The `fs` directive sets `{http.vars.fs}` and is ordered before `file_server`.
The same configuration can be written inline, which avoids relying on directive
order:

```caddyfile
example.com {
    file_server {
        fs www
        browse
    }
}
```

`file_server` must **not** be given a `root` when a custom file system is used.
The archive root is already the site root; an absolute root would be prepended
to the lookup path and make every request miss.

### Selecting a directory inside the archive

Archives produced by hosting providers often contain one top-level directory.
Use `subdir` instead of `root`:

```caddyfile
{
    filesystem www taroot /srv/www.tar.gz {
        subdir public
    }
}
```

With `subdir`, only entries under that directory are included; everything else
is skipped. In memory mode their contents are loaded into memory (gzip and zstd
are streaming formats, so the archive is still read through to find the selected
entries, but skipped payloads are not retained). In disk mode only their offsets
are indexed. This is what lets one archive contain several independent sites.

### Options

These are the module's options, written after the module name inside the
`filesystem` global option:

```caddyfile
taroot <archive> {
    archive   <path>     # alternative to the positional argument
    mode      <mode>     # memory (default) or disk; disk needs an uncompressed tar
    subdir    <path>     # directory inside the archive, default: root; only it is loaded
    max_size  <size>     # max uncompressed bytes retained (memory mode), default: 256MiB
    max_files <count>    # max archive entries, default: 100000
}
```

Sizes accept `B`, `KB`, `MB`, `GB`, `TB` (decimal) and `KiB`, `MiB`, `GiB`,
`TiB` (binary); a bare number is bytes.

```caddyfile
taroot /srv/www.tar.zst {
    max_size 512MiB
    max_files 250000
}
```

### Disk mode for large archives

The default `mode memory` keeps every selected file's contents in memory. For
large uncompressed tar archives, use `mode disk`:

```caddyfile
{
    filesystem big taroot /srv/big.tar {
        mode disk
    }
}

files.example.com {
    fs big
    file_server
}
```

In disk mode the directory tree and each file's byte offset and size are kept in
memory; the file contents are not. At startup the tar headers are scanned and
file payloads are skipped with seeks, so the archive's data is not loaded. When
a request opens a file, the archive is opened, checked against the file that was
indexed, and the requested range is read from disk. `file_server`'s Range, ETag,
Last-Modified, index, browse and precompressed features continue to work.

Requirements and caveats:

- Only uncompressed tar input is supported. gzip and zstd archives are rejected
  with a configuration error; use `mode memory` or unpack the archive first.
- `max_size` cannot be combined with `mode disk` (file data is not retained);
  `max_files` still limits the number of archive entries processed.
- `subdir` works, and only the selected subtree is indexed.
- The archive must stay at the same path and remain unchanged while Caddy is
  serving it. Each request verifies that the opened file is the same file that
  was indexed and that its size and modification time match. If the archive is
  replaced, modified or removed, requests fail until Caddy reloads the
  configuration. Replace the archive and run `caddy reload --force`.
- Each request opens the archive, so the Caddy process needs read permission to
  it for the lifetime of the configuration.
- The same regular-files-and-directories-only rule applies.

### JSON configuration

The single-site Caddyfile from [Usage](#usage) adapts to the
`caddy.filesystems` app:

```json
{
  "apps": {
    "caddy.filesystems": {
      "filesystems": [
        {
          "name": "www",
          "file_system": {
            "backend": "taroot",
            "archive": "/srv/www.tar.gz",
            "subdir": "public",
            "max_size": 268435456,
            "max_files": 100000
          }
        }
      ]
    },
    "http": {
      "servers": {
        "srv0": {
          "listen": [":8080"],
          "routes": [
            {
              "handle": [
                {
                  "handler": "file_server",
                  "fs": "www"
                }
              ]
            }
          ]
        }
      }
    }
  }
}
```

To use disk mode, add `"mode": "disk"` inside the `file_system` object and
remove `"max_size"` (file data is not retained).

### Serving multiple sites from one or more archives

Every `filesystem` option registers an independent, named file system, and
`subdir` decides which part of an archive it exposes. A single archive can
therefore hold several independent sites:

```caddyfile
{
    # www.tar.gz contains a/, b/ and c/
    filesystem site-a taroot /srv/www.tar.gz {
        subdir a
        max_size 64MiB
    }
    filesystem site-b taroot /srv/www.tar.gz {
        subdir b
        max_size 64MiB
    }
}

a.example.com {
    fs site-a
    file_server
}

b.example.com {
    fs site-b
    file_server
}
```

Only `a/` and `b/` are materialized. The payload of `c/` is never retained in
memory because no `filesystem` entry selects it. In memory mode, gzip and zstd
are stream formats, so each entry still reads through the archive to skip the
data it does not want; splitting the archive is the way to avoid that startup
I/O. In disk mode the archive must be an uncompressed tar, and unselected
payloads are skipped by seeking.

Within each site, paths are relative to the selected subdirectory: `/index.html`
maps to `a/index.html` for `site-a`.

Options such as `mode`, `subdir`, `max_size` and `max_files` belong to the
`filesystem` entry, so each site can have its own limits. Names are arbitrary
and must be unique within the configuration.

Separate archives work the same way; give each entry a different path:

```caddyfile
{
    filesystem docs taroot /srv/docs.tar.gz
    filesystem blog taroot /srv/blog.tar.zst {
        subdir dist
    }
}
```

To share one archive between several sites, register it once and reference the
same name everywhere:

```caddyfile
{
    filesystem shared taroot /srv/shared.tar.gz
}

www.example.com {
    fs shared
    file_server
}

static.example.com {
    fs shared
    file_server
}
```

With JSON configuration, add one object per `filesystem` entry to the
`filesystems` array and set each site's `file_server.fs` to the corresponding
name.

## Behaviour

### Loading

Each `filesystem` entry reads its archive once, when the configuration is
provisioned. A log line reports the mode, format, indexed/retained file count,
uncompressed size, load time, and the number of skipped and ignored entries.
Entries outside a configured `subdir` are counted as ignored. In disk mode
`uncompressed_bytes` is the total size of the indexed files, not memory use.
Pointing Caddy at a new archive requires a restart or a forced configuration
reload:

```sh
caddy reload --config /etc/caddy/Caddyfile --force
```

Without `--force`, Caddy may skip the reload because the generated JSON is
identical.

### Archive semantics

- In memory mode, gzip and zstd streams are detected from their magic bytes,
  not the extension; disk mode requires a plain tar archive.
- Directory entries are optional; parent directories are created implicitly.
- Entries whose paths conflict (for example `a` and `a/b`, where one is a file
  and the other needs a directory) are a fatal configuration error. Exact
  duplicate paths follow tar order: the last entry wins.
- Permission bits and modification times are read from the tar headers.
  Ownership fields (UID/GID, user and group names) are ignored. Directories
  without a timestamp inherit the newest timestamp below them.
- Only regular files and directories are accepted. Symbolic links, hard links,
  devices, FIFOs, sparse entries and other special entries are fatal
  configuration errors.

### Permissions and ownership

The module reads the tar header's permission bits and exposes the `rwx` bits
through `fs.FileInfo.Mode()`. Only `mode.Perm()` is retained: setuid, setgid and
sticky bits are discarded. If a header's mode is 0 (including an explicit
`0000`), files default to `0644` and directories to `0755`.

Ownership information is not used. Go's tar reader fills the header's `Uid`,
`Gid`, `Uname` and `Gname` fields when they are present (including from PAX
records), but this module never reads, stores or exposes them; `FileInfo.Sys()`
returns nil.

Permission bits are metadata, not access control. Opening a file does not check
its tar mode, and Caddy's `file_server` does not enforce it, so a file stored
with mode `0600` or `0000` is served normally. Directory listings may display
the mode. Nothing is extracted to disk, and no `chmod` or `chown` is performed.
To restrict access, use Caddy authentication, `hide`, request matchers or another
handler. In disk mode the only OS permission that matters is the Caddy process's
permission to read the archive file itself and traverse its parent directories.

### Safety

- Names containing `..`, absolute names and NUL bytes are skipped.
- Archives containing symbolic links or hard links are rejected. The check
  applies to the whole archive, including entries outside `subdir`.
- In memory mode, `max_size` bounds retained content; `max_files` bounds the
  number of archive entries in both modes. Exceeding a limit is a fatal
  configuration error, not a partial load.
- In disk mode, the archive is reopened per request and checked against the
  indexed file; changing, replacing or removing it makes requests fail until
  Caddy reloads the configuration.
- Tar permission bits and ownership are metadata only and never restrict
  access; see [Permissions and ownership](#permissions-and-ownership).

The archive is trusted input in the same sense as a document root. The limits
protect against accidentally or maliciously oversized archives; they are not a
sandbox for untrusted content beyond the path checks above.

## Limitations

- Only plain tar, gzip and zstd are supported. `.tar.bz2` and `.tar.xz` are not.
- In memory mode the selected uncompressed content is held in RAM; with
  `subdir`, data outside it is not retained.
- In memory mode gzip and zstd are not seekable. With `subdir`, the archive is
  still read through once per `filesystem` entry so unselected entries can be
  skipped.
- Disk mode supports only uncompressed tar, does not accept `max_size`, and
  requires the archive file to remain at the same path and stay unchanged (see
  above).
- Registering the same archive under several names indexes it once per
  registration.
- Archives containing symlinks, hardlinks or other special entries are
  rejected.
- The archive is not watched for changes; reload Caddy to pick up a new file.
- The `root` and `hide` mechanisms of `file_server` are path-based and can be
  confusing with a custom file system; prefer `hide` patterns without absolute
  host paths.

## Testing

```sh
go test ./...
```
