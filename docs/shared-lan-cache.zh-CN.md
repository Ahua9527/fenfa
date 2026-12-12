# 两个办公室共用 Fenfa 下载缓存

公网 Fenfa 负责安装页、访问权限和 iOS 安装清单。安装包保存在私有 S3 兼容存储中。两个办公网共用 A 办公室的一台缓存电脑。A 或 B 的设备能访问缓存且所选版本已同步时，设备直接从缓存下载。其余请求使用 S3。

## 配置公网 Fenfa

1. 将原有数据库及安装包卷迁移到常开的 VPS。如果启用了服务端签名，同时迁移现有 `FENFA_SECRET_KEY` 和签名资料。使用原安装域名作为 Fenfa 的「主域名」，并让公网 DNS 指向 VPS。清空后台的「分发下载域名」和配置文件中的 `secondary_domains`，保证网页、安装清单和下载入口使用同一主域名。
2. 在 Fenfa 后台将存储类型设为 S3，填写 HTTPS API Endpoint、Bucket、Access Key 和 Secret Key，Public URL 可留空。AWS S3 使用 `FENFA_S3_REGION` 指定桶所在区域，R2 使用默认值 `auto`。私有分发使用 S3 API Endpoint 签发下载 URL，设备要能直接连接该 Endpoint。现有本地版本仍从 VPS 的文件卷提供，切换存储类型只影响新上传的版本。
3. 在现有 `config.json` 的 `server` 中合并以下字段。`office_networks` 填两个办公室的公网出口，示例地址需要换成实际地址。固定 IPv4 用 `/32`，稳定的 IPv6 出口可填对应前缀。Caddy 反代时，`trusted_proxies` 填 Fenfa 实际见到的 Caddy 来源地址或专用网段。Fenfa 直接接收客户端连接时用空数组。

```json
{
  "server": {
    "primary_domain": "https://ota.example.com",
    "secondary_domains": [],
    "private_s3": true,
    "lan_cache": {
      "origin": "https://ota-lan.example.com",
      "office_networks": ["192.0.2.10/32", "198.51.100.20/32"],
      "trusted_proxies": ["127.0.0.1"]
    }
  }
}
```

4. 用 `openssl rand -base64 32` 生成缓存密钥，在 VPS 和 A 的缓存服务中设置同一个 `FENFA_LAN_CACHE_KEY`。此密钥可授权读取缓存清单中的安装包，权限范围涵盖受保护产品，也能把局域网发布的版本上传到 S3。与任一可上传的令牌一起使用时，它还能取得该产品的签名资料，请按签名私钥的级别保管。公网代理需将 `/internal/lan-cache/` 开头的路径交给 Fenfa 校验缓存身份。保留 Caddy 的可信代理边界，访问日志应过滤 `a`、`lan`、`ticket` 等含授权信息的查询参数。

## 启动 A 办公室的缓存

让 `ota-lan.example.com` 解析到 A 的缓存电脑。用 Caddy DNS-01 为它提供客户端信任的 HTTPS 证书。确认 A、B 的员工 Wi-Fi 都能通过该域名访问 A 的 TCP 443。

使用与 VPS 相同版本的 `fenfa-server` 运行缓存模式。以下命令适用于缓存服务和 Caddy 都在宿主机运行的情况。

```sh
fenfa-server cache --origin https://ota.example.com --listen 127.0.0.1:8081 --dir /path/to/lan-cache
```

Caddy 将缓存域名的请求转发到 `127.0.0.1:8081`。如果两者都在 OrbStack 容器中，用一个独立的缓存容器，参数改为 `--listen 0.0.0.0:8081 --dir /data/lan-cache`。让 Caddy 与缓存容器加入同一个 Docker 网络，通过容器名回源。给缓存容器挂载独立的 `/data` 卷用来存放已下载文件。

缓存启动后向 VPS 获取最近发布的 100 个 S3 版本，在每轮结束后等待 1 分钟再同步。下载完成后校验大小和 SHA-256，再把文件开放给设备。新版 IPA 重签后会先写入新的 S3 对象，再更新 Fenfa 的版本记录。旧缓存的指纹与重签后的版本不同，设备会使用 S3，直到缓存拉到新的文件。缓存会清理同步清单之外的安装包，`--dir` 请指向缓存专用目录。保留数量可用 `--keep` 调整，范围 1–500，请按缓存盘的可用空间设置。

## 局域网优先发布

服务器存储为 S3 时，`fenfa` 命令行上传前会先探测缓存域名。能连上缓存时，安装包交给缓存处理：

1. 缓存向 VPS 取得该平台的签名资料，在本地解析和签名。iOS 需要更新 Ad Hoc 描述文件时，仍由 VPS 调用 App Store Connect。
2. 缓存保存签名后的文件，在 VPS 登记为「仅局域网」版本。办公室设备立即可以安装。
3. 缓存在后台把文件上传到 S3，失败时每分钟重试，直到成功或该版本被删除。上传完成后，公网设备才能下载。

上传完成前，公网安装页把这个版本标为「上传中」，公网下载返回 409。App 检查更新时，只有办公室出口 IP 能查到这个版本。

以下情况命令行改为直传 S3：缓存连不上，变体使用 `FENFA_SIGNING_DIR` 签名，或是 macOS 变体配置了签名策略。macOS 公证需要的 App Store Connect 密钥只留在 VPS。缓存已经开始接收文件后出错时，命令行直接报错、不再改走其他路径，因为缓存可能已经登记了这个版本，此时请先在后台确认，再重新上传。

在 Runner 上运行 `fenfa doctor` 可以检查能否连上缓存，结果见 `upload.lan_cache` 一行；连不上不算失败，上传会自动跳过缓存。经缓存发布的版本，`fenfa release upload` 和 `fenfa release publish` 的结果带 `lan_only: true`，命令行会提示"办公室已可安装，上传 S3 后公开"；`fenfa release list` 的 STATUS 列显示 `uploading (office only)`，上传完成后变为 `public`。需要绕过缓存时，给上传命令加 `--no-lan-cache`。MCP 的 `fenfa_inspect_product` 同样返回 `lan_only`。

缓存机需要与 VPS 相同的签名工具（zsign、OpenSSL、Java 和 apksigner），建议直接使用 Fenfa 的 Docker 镜像运行缓存模式。签名可能持续数分钟，Caddy 不要限制缓存域名的请求体大小，也不要缩短回源超时。缓存目录的 `.pending` 子目录记录尚未上传到 S3 的版本，迁移缓存时请一并保留。

## 验收分流

1. 用 A、B 的员工设备分别打开主域名的同一个安装链接，下载同一版本。确认 A 走本地网，B 经过两地互联链路访问 A 的缓存。公网安装页会向缓存发出一次最多等待 2 秒的 HTTPS 探测，部分浏览器会要求允许本地网络访问。
2. 切到蜂窝网络重试，或在测试环境中让 B 无法访问缓存域名。确认 B 会走 S3，A 的设备仍可用缓存。关闭测试缓存后，确认两个办公室的新下载都能走 S3。
3. 对受保护产品，用一台已登记的 iPhone 分别从内网和公网完整安装一次。若浏览器需要新的手势打开系统安装器，安装页会显示「继续安装」。探测成功后才断网的情况，可用安装页的「使用公网重新下载」重试。直接打开已有的 `/d/` 链接或从 API 下载时使用 S3，无需网页探测。

S3 下载地址有效期为 15 分钟，缓存地址有效期为 5 分钟。Fenfa 在签发前检查产品访问权限。已签发的地址在有效期内仍可能使用。
