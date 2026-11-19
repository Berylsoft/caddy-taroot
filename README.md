# caddy-taroot

**English** | [简体中文](README.zh-CN.md)

A [Caddy](https://caddyserver.com) file system module that serves the contents
of a tar archive as the root of `file_server`. The archive — not the host file
system — is the wwwroot.

- Reads exactly one file at startup and keeps the extracted site in memory.
  The plugin never opens a host path while serving requests.
- Detects plain tar, gzip and zstd by magic bytes; the file extension is
  irrelevant.
- Integrates with the regular `file_server`: `index`, `browse`, `hide`,
  `precompressed`, byte ranges, `ETag`, `Last-Modified` and conditional
  requests all work.
- Skips path traversal and absolute archive names, resolves file symlinks and
  hardlinks inside the archive, and bounds decompression with configurable
  limits.
- Optional `subdir` selects a directory inside the archive as the root and
  materializes only that subtree.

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

With `subdir`, only entries under that directory are loaded into memory;
everything else is skipped. gzip and zstd are streaming formats, so the archive
is still read through to find the selected entries, but skipped payloads are not
retained. This is what lets one archive contain several independent sites.

### Options

These are the module's options, written after the module name inside the
`filesystem` global option:

```caddyfile
taroot <archive> {
    archive   <path>     # alternative to the positional argument
    subdir    <path>     # directory inside the archive, default: root; only it is loaded
    max_size  <size>     # max uncompressed bytes retained, default: 256MiB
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
memory because no `filesystem` entry selects it. gzip and zstd are stream
formats, so each entry still reads through the archive to skip the data it does
not want; splitting the archive is the way to avoid that startup I/O.

Within each site, paths are relative to the selected subdirectory: `/index.html`
maps to `a/index.html` for `site-a`.

Options such as `subdir`, `max_size` and `max_files` belong to the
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
provisioned. A log line reports the format, retained file count, uncompressed
size, load time, and the number of skipped and ignored entries. Entries outside
a configured `subdir` are counted as ignored. Pointing Caddy at a new archive
requires a restart or a forced configuration reload:

```sh
caddy reload --config /etc/caddy/Caddyfile --force
```

Without `--force`, Caddy may skip the reload because the generated JSON is
identical.

### Archive semantics

- gzip and zstd streams are detected from their magic bytes, not the extension.
- Directory entries are optional; parent directories are created implicitly.
- Entries whose paths conflict (for example `a` and `a/b`, where one is a file
  and the other needs a directory) are a fatal configuration error. Exact
  duplicate paths follow tar order: the last entry wins.
- File permissions and modification times are taken from the tar headers.
  Directories without a timestamp inherit the newest timestamp below them.
- Files appear only once, regardless of how many entries refer to them; file
  symlinks and hardlinks inside the archive share the target's data.
- Character/block devices, FIFOs, sparse entries and other non-regular tar
  entries are skipped.

### Safety

- Names containing `..`, absolute names and NUL bytes are skipped.
- Symlinks and hardlinks that would escape the archive root, point at a
  directory, are broken, or form a cycle are skipped with a warning. Absolute
  symlink targets are interpreted relative to the archive root.
- `max_size` and `max_files` bound retained memory and the number of archive
  entries. Exceeding a limit is a fatal configuration error, not a partial
  load.
- With `subdir`, only the selected subtree is loaded. Symlinks and hardlinks
  that resolve outside it are skipped because their target data is not
  available.

The archive is trusted input in the same sense as a document root. The limits
protect against accidentally or maliciously oversized archives; they are not a
sandbox for untrusted content beyond the path checks above.

## Limitations

- Only plain tar, gzip and zstd are supported. `.tar.bz2` and `.tar.xz` are not.
- The selected uncompressed content is held in RAM; with `subdir`, data outside
  it is not retained.
- gzip and zstd are not seekable. With `subdir`, the archive is still read
  through once per `filesystem` entry so unselected entries can be skipped.
- Registering the same archive under several names reads and decompresses it
  once per registration.
- Symlinks to directories are skipped.
- The archive is not watched for changes; reload Caddy to pick up a new file.
- The `root` and `hide` mechanisms of `file_server` are path-based and can be
  confusing with a custom file system; prefer `hide` patterns without absolute
  host paths.

## Testing

```sh
go test ./...
```
