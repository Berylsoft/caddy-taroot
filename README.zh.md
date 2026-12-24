# caddy-taroot

[English](README.md) | **简体中文**

一个 [Caddy](https://caddyserver.com) 文件系统模块：把 tar 包的内容作为 `file_server` 的根目录。作为 wwwroot 的是归档内容，而不是宿主机文件系统。

- 启动时只读取一个归档。`mode memory`（默认）把选中的文件内容保存在内存中；`mode disk` 只保留索引，并按需从磁盘读取未压缩 tar 的文件内容。
- 内存模式按魔数（magic bytes）自动识别普通 tar、gzip 和 zstd，与文件扩展名无关；磁盘模式只接受未压缩 tar。
- 与标准 `file_server` 集成：`index`、`browse`、`hide`、`precompressed`、字节范围（Range）、`ETag`、`Last-Modified` 和条件请求都可正常工作。
- 跳过路径穿越和绝对路径条目，拒绝包含符号链接、硬链接或其他特殊条目的归档，并通过可配置的限制控制内存占用。
- 可选的 `subdir` 用于把归档内的某个目录作为根；可选的 `mode disk` 用于避免把大型归档的文件数据放进内存。

## 环境要求

使用 **Caddy v2.11.9** 和 Go 1.26 或更高版本构建并测试。模块使用 `caddy.fs` 命名空间、全局 `filesystem` 选项，以及 `file_server` 中按名字引用的 `fs` 配置；`go.mod` 要求 Caddy v2.11.9，因此当前构建不支持更旧的 Caddy 版本。

## 构建

```sh
xcaddy build v2.11.9 \
    --with github.com/Berylsoft/caddy-taroot
```

本地开发时从当前目录构建：

```sh
xcaddy build v2.11.9 \
    --with github.com/Berylsoft/caddy-taroot=.
```

## 用法

用全局 `filesystem` 选项为归档注册一个名字，然后让 `file_server` 引用这个名字：

```caddyfile
{
    filesystem www taroot /srv/www.tar.gz
}

example.com {
    fs www
    file_server
}
```

`fs` 指令会设置 `{http.vars.fs}`，并在 `file_server` 之前执行。也可以写成内联形式，这样就不依赖指令顺序：

```caddyfile
example.com {
    file_server {
        fs www
        browse
    }
}
```

使用自定义文件系统时，**不要**给 `file_server` 配置 `root`。归档根目录就是站点根目录；绝对路径的 `root` 会被拼接到查找路径前面，导致所有请求都找不到文件。

### 选择归档内的子目录

托管平台生成的归档经常带有一层顶层目录。此时用 `subdir` 代替 `root`：

```caddyfile
{
    filesystem www taroot /srv/www.tar.gz {
        subdir public
    }
}
```

设置 `subdir` 后，只有该目录下的条目会被包含，其余条目会被跳过。内存模式下这些内容会被加载到内存（gzip 和 zstd 是流式格式，仍需要顺序读取归档来定位选中的条目，但被跳过条目的数据不会被保留）；磁盘模式下只会为它们建立偏移索引。这样同一个归档就可以包含多个独立站点。

### 模块选项

以下选项写在全局 `filesystem` 选项中模块名的后面：

```caddyfile
taroot <archive> {
    archive   <path>     # 位置参数的替代写法
    mode      <mode>     # memory（默认）或 disk；disk 仅支持未压缩 tar
    subdir    <path>     # 归档内的目录，默认为归档根；只加载该子树
    max_size  <size>     # 内存模式保留的解压字节数上限，默认 256MiB
    max_files <count>    # 归档条目数上限，默认 100000
}
```

大小支持 `B`、`KB`、`MB`、`GB`、`TB`（十进制）和 `KiB`、`MiB`、`GiB`、`TiB`（二进制）；不带单位时单位为字节。

```caddyfile
taroot /srv/www.tar.zst {
    max_size 512MiB
    max_files 250000
}
```

### 大型归档的磁盘模式

默认的 `mode memory` 会把选中的文件内容全部保存在内存中。对于较大的未压缩 tar 归档，可以使用 `mode disk`：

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

磁盘模式下，内存中只保留目录树以及每个文件的字节偏移和大小，不保存文件内容。启动时会扫描 tar 头并用 seek 跳过文件数据，因此不会把归档内容读入内存。请求打开文件时，会重新打开归档，核对它是否仍是建立索引时的同一个文件，然后从磁盘读取请求的字节范围。`file_server` 的 Range、ETag、Last-Modified、index、browse 和 precompressed 功能仍可正常使用。

要求与注意事项：

- 仅支持未压缩的 tar 输入。gzip 和 zstd 归档会被拒绝并导致配置错误；请使用 `mode memory` 或先解压。
- `mode disk` 不能与 `max_size` 同时使用（文件数据不驻留内存）；`max_files` 仍限制处理的归档条目数。
- `subdir` 仍然有效，只会为选中的子树建立索引。
- Caddy 运行期间，归档必须保持在原路径且内容不变。每次请求都会校验打开的文件与建立索引时是同一个文件，并且大小和修改时间一致。归档被替换、修改或删除后，请求会失败，直到 Caddy 重新加载配置。替换归档后请使用 `caddy reload --force`。
- 每个请求都会打开一次归档，因此 Caddy 进程在配置生效期间必须对该文件有读权限。
- 只接受普通文件和目录的限制同样适用。

### JSON 配置

[用法](#用法) 一节中的单站点 Caddyfile 会适配为 `caddy.filesystems` app：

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

在 `file_system` 对象中加入 `"mode": "disk"`（并移除 `"max_size"`）即可启用磁盘模式。

### 为多个站点提供内容（同一归档或不同归档）

每个 `filesystem` 选项都会注册一个独立的、具名的文件系统，而 `subdir` 决定它暴露归档的哪一部分。因此同一个归档可以装下多个独立站点：

```caddyfile
{
    # www.tar.gz 中包含 a/、b/、c/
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

只有 `a/` 和 `b/` 会被加载到内存；由于没有任何 `filesystem` 条目选择 `c/`，它的文件内容不会被保留。内存模式下 gzip 和 zstd 是流式格式，所以每个条目仍会顺序读完归档以跳过不需要的数据；如果在意这部分启动 I/O，可以拆成多个归档。磁盘模式下归档必须是未压缩 tar，未选中的数据会通过 seek 跳过。

站点内的路径相对于选中的子目录：对 `site-a` 来说，`/index.html` 对应 `a/index.html`。

`mode`、`subdir`、`max_size`、`max_files` 等选项属于对应的 `filesystem` 条目，因此每个站点可以使用不同的限制。名字可以任意取，但在同一份配置内应保持唯一。

不同归档也一样，只需给每个条目不同的路径：

```caddyfile
{
    filesystem docs taroot /srv/docs.tar.gz
    filesystem blog taroot /srv/blog.tar.zst {
        subdir dist
    }
}
```

多个站点共用同一个归档时，注册一次并让所有站点引用同一个名字：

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

使用 JSON 配置时，在 `filesystems` 数组中为每个 `filesystem` 条目添加一个对象，并把各站点 `file_server` 的 `fs` 设为对应的名字。

## 行为

### 加载

每个 `filesystem` 条目会在配置生效（provision）时读取一次归档。日志会记录模式、格式、索引/保留的文件数、解压后大小、加载耗时，以及跳过/忽略的条目数；被 `subdir` 排除的条目计入 `ignored_entries`。磁盘模式下 `uncompressed_bytes` 表示索引文件的总大小，而不是内存占用。要让 Caddy 使用新的归档，需要重启或强制重载配置：

```sh
caddy reload --config /etc/caddy/Caddyfile --force
```

如果不加 `--force`，由于生成的 JSON 相同，Caddy 可能会跳过重载。

### 归档语义

- 内存模式下 gzip 和 zstd 流按魔数识别，而不是按扩展名；磁盘模式要求未压缩的 tar 归档。
- 目录条目是可选的；父目录会根据文件路径自动创建。
- 路径冲突的条目（例如 `a` 是文件，而 `a/b` 需要 `a` 是目录）属于致命配置错误。完全重复的路径遵循 tar 中的顺序：后面的条目覆盖前面的。
- 权限位和修改时间来自 tar 头；属主信息（UID/GID、用户名和组名）会被忽略。没有时间戳的目录会继承其下最新条目的时间。
- 只接受普通文件和目录。符号链接、硬链接、设备、FIFO、稀疏文件以及其他特殊条目都会导致致命的配置错误。

### 权限与用户信息

插件会读取 tar 头中的权限位，并通过 `fs.FileInfo.Mode()` 暴露 `rwx` 权限位。只保留 `mode.Perm()`：setuid、setgid 和 sticky 位会被丢弃。如果头部的 mode 为 0（包括显式的 `0000`），文件默认使用 `0644`，目录默认使用 `0755`。

插件不使用属主信息。Go 的 tar 读取器会在存在时填充头部的 `Uid`、`Gid`、`Uname`、`Gname` 字段（包括来自 PAX 记录的值），但本插件不会读取、保存或暴露它们；`FileInfo.Sys()` 返回 nil。

权限位只是元数据，不是访问控制。打开归档中的文件时不会检查其 tar mode，Caddy 的 `file_server` 也不会强制执行它，因此以 `0600` 或 `0000` 权限保存的文件仍会被正常提供。目录列表可能会显示 mode。插件不会把内容解压到磁盘，也不会执行 `chmod` 或 `chown`。要限制访问，请使用 Caddy 的认证、`hide`、请求匹配器或其他处理器。磁盘模式下唯一相关的操作系统权限是 Caddy 进程读取归档文件本身以及进入其所在父目录的权限。

### 安全

- 包含 `..` 的路径、绝对路径和含 NUL 字节的条目会被跳过。
- 归档中出现符号链接或硬链接会直接拒绝加载。检查覆盖整个归档，包括 `subdir` 之外的条目。
- 内存模式下 `max_size` 限制保留的数据量；两种模式下 `max_files` 都限制归档条目数。超过限制属于致命配置错误，不会部分加载。
- 磁盘模式下，每次请求都会重新打开归档并校验它仍与建立索引时是同一个文件；修改、替换或删除归档会导致请求失败，直到 Caddy 重新加载配置。
- tar 中的权限位和属主信息只是元数据，不会限制访问；见[权限与用户信息](#权限与用户信息)。

归档的可信程度等同于站点根目录。这些限制用于防御意外或恶意构造的超大归档；除上述路径检查外，它们并不是针对不可信内容的沙箱。

## 限制

- 仅支持普通 tar、gzip 和 zstd；不支持 `.tar.bz2` 和 `.tar.xz`。
- 内存模式下被选中的解压内容保存在内存中；使用 `subdir` 时，子树之外的数据不会被保留。
- 内存模式下 gzip 和 zstd 不支持随机访问；使用 `subdir` 时，每个 `filesystem` 条目仍会顺序读完归档，以跳过未选中的数据。
- 磁盘模式仅支持未压缩 tar，不能使用 `max_size`，并要求归档文件保持原路径且内容不变（见上文）。
- 同一个归档以多个名字注册时，会按注册次数重复读取和建立索引。
- 包含符号链接、硬链接或其他特殊条目的归档会被拒绝。
- 不会监听归档文件的变化；更新归档后需要重载 Caddy。
- `file_server` 的 `root` 和 `hide` 是基于路径的，与自定义文件系统一起使用时容易混淆；建议 `hide` 模式不要使用宿主机绝对路径。

## 测试

```sh
go test ./...
```
