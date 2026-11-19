# caddy-taroot

[English](README.md) | **简体中文**

一个 [Caddy](https://caddyserver.com) 文件系统模块：把 tar 包的内容作为 `file_server` 的根目录。作为 wwwroot 的是归档内容，而不是宿主机文件系统。

- 启动时只读取一个文件，并把解压后的站点保存在内存中。处理请求时插件不会打开任何宿主机路径。
- 按魔数（magic bytes）自动识别普通 tar、gzip 和 zstd，与文件扩展名无关。
- 与标准 `file_server` 集成：`index`、`browse`、`hide`、`precompressed`、字节范围（Range）、`ETag`、`Last-Modified` 和条件请求都可正常工作。
- 跳过路径穿越和绝对路径条目，解析归档内的文件符号链接/硬链接，并通过可配置的限制防御解压炸弹。
- 可选的 `subdir` 用于把归档内的某个目录作为根。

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

### 模块选项

以下选项写在全局 `filesystem` 选项中模块名的后面：

```caddyfile
taroot <archive> {
    archive   <path>     # 位置参数的替代写法
    subdir    <path>     # 归档内的目录，默认为归档根
    max_size  <size>     # 解压后总字节数上限，默认 256MiB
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

### 为多个站点使用不同的 tar 包

每个 `filesystem` 选项都会注册一个独立的、具名的文件系统。为每个 tar 包添加一条配置，并在对应站点中引用它的名字：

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

`subdir`、`max_size`、`max_files` 等选项属于对应的 `filesystem` 条目，因此每个归档都可以使用不同的限制。名字可以任意取，但在同一份配置内应保持唯一。每个归档都会在配置生效时加载一次并常驻内存。如果多个站点要共用同一个归档，只需注册一次，然后让所有站点引用同一个名字：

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

增加站点只需要再写一条 `filesystem` 和一处 `fs` 引用；不会向磁盘解压任何文件，也不需要给每个站点配置 `root`。每个站点的根目录就是其 `fs` 名字对应的归档。

使用 JSON 配置时，在 `filesystems` 数组中为每个归档添加一个对象，并把各站点 `file_server` 的 `fs` 设为对应的名字。

## 行为

### 加载

归档只在配置生效（provision）时读取一次。日志会记录格式、文件数、解压后大小和加载耗时。要让 Caddy 使用新的归档，需要重启或强制重载配置：

```sh
caddy reload --config /etc/caddy/Caddyfile --force
```

如果不加 `--force`，由于生成的 JSON 相同，Caddy 可能会跳过重载。

### 归档语义

- gzip 和 zstd 流按魔数识别，而不是按扩展名。
- 目录条目是可选的；父目录会根据文件路径自动创建。
- 路径冲突的条目（例如 `a` 是文件，而 `a/b` 需要 `a` 是目录）属于致命配置错误。完全重复的路径遵循 tar 中的顺序：后面的条目覆盖前面的。
- 文件权限和修改时间来自 tar 头。没有时间戳的目录会继承其下最新条目的时间。
- 无论有多少条目指向同一个文件，文件内容只保存一份；归档内的文件符号链接和硬链接共享目标数据。
- 字符/块设备、FIFO、稀疏文件以及其他非普通 tar 条目会被跳过。

### 安全

- 包含 `..` 的路径、绝对路径和含 NUL 字节的条目会被跳过。
- 会逃出归档根、指向目录、目标不存在或形成循环的符号链接/硬链接会被跳过并记录告警。绝对符号链接目标按归档根解释。
- `max_size` 和 `max_files` 用于限制解压炸弹。超过限制属于致命配置错误，不会部分加载。
- `subdir` 只是一个视图，不是安全边界：被选中的子目录下如果有符号链接解析到同一归档中的其他文件，该文件仍会被提供。

归档的可信程度等同于站点根目录。这些限制用于防御意外或恶意构造的超大归档；除上述路径检查外，它们并不是针对不可信内容的沙箱。

## 限制

- 仅支持普通 tar、gzip 和 zstd；不支持 `.tar.bz2` 和 `.tar.xz`。
- 解压后的整个站点都保存在内存中。
- 指向目录的符号链接会被跳过。
- 不会监听归档文件的变化；更新归档后需要重载 Caddy。
- `file_server` 的 `root` 和 `hide` 是基于路径的，与自定义文件系统一起使用时容易混淆；建议 `hide` 模式不要使用宿主机绝对路径。

## 测试

```sh
go test ./...
```
