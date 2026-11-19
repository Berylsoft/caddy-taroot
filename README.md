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
- Optional `subdir` selects a directory inside the archive as the root.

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

### Options

These are the module's options, written after the module name inside the
`filesystem` global option:

```caddyfile
taroot <archive> {
    archive   <path>     # alternative to the positional argument
    subdir    <path>     # directory inside the archive, default: root
    max_size  <size>     # max total uncompressed bytes, default: 256MiB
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

### Serving multiple sites from different archives

Every `filesystem` option registers an independent, named file system. Add one
entry per archive and reference it from the matching site:

```caddyfile
{
    filesystem docs taroot /srv/docs.tar.gz
    filesystem blog taroot /srv/blog.tar.zst {
        subdir dist
        max_size 512MiB
    }
    filesystem shop taroot /srv/shop.tar.gz
}

docs.example.com {
    fs docs
    file_server
}

blog.example.com {
    file_server {
        fs blog
    }
}

shop.example.com {
    fs shop
    file_server {
        browse
    }
}
```

Options such as `subdir`, `max_size` and `max_files` belong to the
`filesystem` entry, so each archive can have its own limits. The names are
arbitrary and must be unique within the configuration. Each archive is loaded
once when the configuration is provisioned and kept in memory. To share one
archive between several sites, register it once and use the same name
everywhere:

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

Adding a site only requires one more `filesystem` entry and one `fs` reference;
nothing is extracted to disk, and no per-site `root` is needed. Each site's root
is the archive registered under its `fs` name.

With JSON configuration, add one object per archive to the `filesystems` array
and set each site's `file_server.fs` to the corresponding name.

## Behaviour

### Loading

The archive is read once, when the configuration is provisioned. A log line
reports its format, file count, uncompressed size and load time. Pointing Caddy
at a new archive requires a restart or a forced configuration reload:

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
- `max_size` and `max_files` bound decompression bombs. Exceeding a limit is a
  fatal configuration error, not a partial load.
- `subdir` is a view, not a security boundary: a symlink under the selected
  subdirectory that resolves to another file in the same archive is still
  served.

The archive is trusted input in the same sense as a document root. The limits
protect against accidentally or maliciously oversized archives; they are not a
sandbox for untrusted content beyond the path checks above.

## Limitations

- Only plain tar, gzip and zstd are supported. `.tar.bz2` and `.tar.xz` are not.
- The whole uncompressed site is held in RAM.
- Symlinks to directories are skipped.
- The archive is not watched for changes; reload Caddy to pick up a new file.
- The `root` and `hide` mechanisms of `file_server` are path-based and can be
  confusing with a custom file system; prefer `hide` patterns without absolute
  host paths.

## Testing

```sh
go test ./...
```
