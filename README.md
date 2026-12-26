<h1 align="center">Argus</h1>

<p align="center">
  轻量、安全优先的自托管服务器监控面板，可替代哪吒探针。<br>
  <a href="https://hub.docker.com/r/bytezen/argus"><img alt="Docker Pulls" src="https://img.shields.io/docker/pulls/bytezen/argus"></a>
  <a href="https://hub.docker.com/r/bytezen/argus"><img alt="Image Size" src="https://img.shields.io/docker/image-size/bytezen/argus/latest"></a>
  <a href="LICENSE"><img alt="License" src="https://img.shields.io/badge/license-Apache--2.0-blue"></a>
</p>

<p align="center"><a href="#english">English</a> · 中文</p>

![概览](docs/screenshots/home.png)

> 截图均来自 `ARGUS_DEMO=1` 演示模式，图中的机器、地区和账单都是虚构数据。

## 特性

- **可交互 3D 地球**：拖动旋转、滚轮缩放；有节点的国家/地区会点亮（港澳台单独计算），点击查看详情。
- **IP 自动定位**：按 agent 连接的公网 IP 用本地 IP 库定位，不调用任何在线接口；也可以逐台手动指定。
- **系统图标**：识别常见 Linux 发行版、群晖 DSM、威联通 QTS、TrueNAS、Unraid、OpenMediaVault、Proxmox VE 等。
- **实时指标**：CPU、内存、硬盘、网速、流量、负载、连接数，保留 24 小时历史曲线。
- **三网 + 国际延迟**：每台机器用 TCP ping 探测电信、联通、移动和 Deutsche Telekom，保留 48 小时延迟和丢包；目标可以自定义。
- **网站监控**：从各台机器分布式探测 HTTP(S)，检查状态码和关键字，显示 30 天可用率条和证书剩余天数。多数探测点失败才判定为故障。
- **账单与到期提醒**：记录价格、周期和到期日，支持自动续费推算。
- **月流量统计**：按账单日重置（免费机器为每月 1 号），重置日和计算方式（双向/仅出站/仅入站/取较大）可逐台设置，支持限额进度条。
- **Telegram 告警**：离线、CPU/内存/硬盘过高、丢包、网站故障、证书和账单即将到期、每日摘要、登录和终端通知。
- **网页安装命令**：后台一键生成带一次性令牌的安装命令，支持 amd64 和 arm64。
- **可选高可用**：多个面板节点 + 见证节点按多数租约选主，热备实时同步，主节点故障约 25 秒自动接管，可自动切换 Cloudflare DNS。
- **可选网页终端**：默认关闭，需要三层开关同时打开，详见下文。
- **命令行批量控制**：在面板所在主机上用 `argus-server exec all '命令'` 通过同一条终端通道在所有机器上执行命令，或用 `argus-server shell <机器>` 打开交互终端。只监听数据目录里的本地 unix socket（仅 root 可用），同样受三层开关约束并写入审计日志；Docker 部署用 `docker exec argus argus-server exec ...`。
- **小而省**：镜像约 27 MB，服务端常驻内存几十 MB；agent 是单个静态二进制。前端只用原生 JS，第三方库全部内嵌，不依赖任何 CDN。

| 机器详情 | 网站监控 |
| --- | --- |
| ![机器详情](docs/screenshots/server.png) | ![网站监控](docs/screenshots/sites.png) |

## 快速开始（Docker Compose + 自动 HTTPS）

Argus 必须运行在 HTTPS 之后：登录 Cookie 带 `Secure`，agent 也只连接 `https://`。下面的 compose 文件自带 Caddy，会自动申请证书。

1. 把一个域名（例如 `status.example.com`）解析到这台机器，并开放 80 和 443 端口。
2. 下载 compose 文件并启动：

   ```bash
   mkdir argus && cd argus
   curl -fsSLO https://raw.githubusercontent.com/despoty/argus/main/docker-compose.yml
   mkdir deploy && curl -fsSL -o deploy/Caddyfile https://raw.githubusercontent.com/despoty/argus/main/deploy/Caddyfile
   echo "DOMAIN=status.example.com" > .env
   docker compose up -d
   ```

3. 绑定管理员：
   1. 打开 `https://status.example.com`，点击右上角「初始化管理员」。
   2. 按页面提示到 GitHub 新建一个 OAuth App，回调地址填 `https://status.example.com/auth/github/callback`。
   3. 用下面的命令读取一次性初始化码：

      ```bash
      docker exec argus argus-server setup-code
      ```

   4. 填入初始化码、Client ID 和 Client Secret，完成 GitHub 授权后，这个 GitHub 账号就是唯一的管理员。
4. 添加机器：进入「管理 → 机器」，添加一台机器，复制生成的安装命令，在目标机器上用 root 执行：

   ```bash
   curl -fsSL https://status.example.com/install.sh | sudo bash -s -- --token <一次性令牌>
   ```

   Unraid 没有 sudo 和 systemd：去掉 `sudo`，在 Unraid 终端里以 root 执行同一条命令。脚本会自动识别 Unraid，把 agent 和配置放在 U 盘 `/boot/config/argus`，并通过 `/boot/config/go` 开机自启（agent 以 root 运行）。

### 已有反向代理（nginx、Traefik 等）

```bash
docker run -d --name argus --restart unless-stopped \
  -p 127.0.0.1:8650:8650 \
  -e ARGUS_PUBLIC_URL=https://status.example.com \
  -e ARGUS_TRUSTED_PROXIES=172.16.0.0/12 \
  -v argus-data:/data \
  --read-only --cap-drop ALL --security-opt no-new-privileges \
  bytezen/argus:latest
```

反向代理需要做三件事：转发 WebSocket（`Upgrade` 头），设置 `X-Real-IP`，读超时不短于 1 小时。完整示例见 [`deploy/nginx.conf.example`](deploy/nginx.conf.example)。

> **注意**：端口只能绑定到 `127.0.0.1`。`ARGUS_TRUSTED_PROXIES` 内的来源可以自报客户端 IP，如果端口直接暴露在公网，限流和审计日志里的 IP 就可能被伪造。

### 先看看效果

```bash
docker run --rm -p 8650:8650 -e ARGUS_DEMO=1 bytezen/argus
```

打开 http://localhost:8650 即可看到演示面板，里面是虚构的机器和合成数据，不需要 HTTPS。演示模式不要用于生产环境。

## 配置

每个参数既可以用命令行指定，也可以用环境变量指定：

| 环境变量 | 参数 | 默认值（镜像内） | 说明 |
| --- | --- | --- | --- |
| `ARGUS_PUBLIC_URL` | `--public-url` | 必填 | 面板的公开 https 地址，用于安装脚本、OAuth 回调和 agent 连接 |
| `ARGUS_LISTEN` | `--listen` | `0.0.0.0:8650` | 监听地址；二进制部署时默认为 `127.0.0.1:8650` |
| `ARGUS_DATA` | `--data` | `/data` | 数据目录 |
| `ARGUS_DIST` | `--dist` | `/opt/argus/dist` | agent 二进制目录，镜像已内置 |
| `ARGUS_GEOIP` | `--geoip` | `auto` | IP 定位：`auto` 自动下载 DB-IP City Lite 到数据目录并每月更新（约 125 MB）；`off` 关闭；或填一个 `.mmdb` 城市库路径（DB-IP / GeoLite2-City） |
| `ARGUS_TRUSTED_PROXIES` | `--trusted-proxies` | `127.0.0.1/8,::1/128` | 信任哪些来源的 `X-Real-IP` 和 `X-Forwarded-For`，逗号分隔的 CIDR |
| `ARGUS_DEMO` | `--demo` | 关 | 设为 `1` 时填充虚构数据，仅用于预览 |
| `TZ` | | `UTC` | 时区，影响每日摘要的发送时间和账单日期 |

Telegram 告警、Ping 目标、网站监控和终端总开关都在网页后台配置。

### 数据与备份

所有数据都在 `/data` 卷中：

- `data.json`：配置，权限 0600。
- `history.json.gz`：历史数据，每 10 分钟及停止服务时保存。

备份时复制这两个文件即可。

### 命令行维护

在 Docker 中执行这些命令前要先停止容器，避免和正在运行的服务同时写入数据：

```bash
docker compose stop argus
docker compose run --rm argus reset-admin            # 解绑管理员；重启后会生成新的初始化码
docker compose run --rm argus install-token "机器名"  # 在命令行生成安装命令
docker compose start argus
```

在目标机器上卸载 agent：

```bash
curl -fsSL https://status.example.com/install.sh | sudo bash -s -- --uninstall
```

## 高可用（可选）

面板默认单机运行。要避免单点故障，可以用两台或更多面板节点加若干见证节点组成集群：同一时刻只有一个主节点提供服务，其余面板节点热备，主节点故障时自动接管。

- **选主**：主节点每 3 秒向所有成员续一次租约（15 秒），必须拿到过半投票；续不上就立即退出，所以不会同时出现两个主。成员总数建议为奇数，或 2 面板 + 2 见证（4 票，需 3 票）。
- **同步**：主节点每次改配置立即推送 `data.json`，历史数据每 30 秒推送一次；备节点只接受当前租约持有者的推送。
- **接管**：主节点失联约 25 秒后，优先级最高的健康备节点接管；可选地通过 Cloudflare API 把面板域名的 A/AAAA 记录改到自己（TTL 60），并发送 Telegram 通知。
- **交还**：优先级更高的节点恢复并保持同步 10 分钟后，自动交还主节点。
- **计划内重启**：主节点收到 SIGTERM 时先推送数据并释放租约，备节点约 10 秒接管。
- **入口**：建议每个面板节点前的反向代理都把所有面板节点列为上游，并以 `/` 做健康检查（备节点返回 503），这样 DNS 未生效时请求也能到达当前主节点。

HA 接口（默认端口 8651）只应监听在内网（例如 Tailscale / WireGuard 地址），所有请求都需要共享密钥。

| 环境变量 | 说明 |
| --- | --- |
| `ARGUS_HA_NODE` | 本节点名称，必须出现在 `ARGUS_HA_PEERS` 中；设置后即启用 HA |
| `ARGUS_HA_PEERS` | 所有成员：`名称=http://内网地址:8651`，逗号分隔，各节点相同 |
| `ARGUS_HA_PANELS` | 面板节点，按优先级排序；不在其中的成员是见证节点 |
| `ARGUS_HA_LISTEN` | HA 接口监听地址，例如 `100.64.0.1:8651` |
| `ARGUS_HA_SECRET` | 共享密钥，至少 24 个字符，各节点相同 |
| `ARGUS_HA_DNS_TOKEN` / `ARGUS_HA_DNS_ZONE` / `ARGUS_HA_DNS_NAME` | 可选：Cloudflare 令牌（仅需该 zone 的 DNS 编辑权限）、zone 名和面板域名 |
| `ARGUS_HA_PUBLIC_IPV4` / `ARGUS_HA_PUBLIC_IPV6` | 可选：接管时写入 DNS 的本节点公网地址 |

见证节点只运行投票服务，几乎不占资源：

```bash
argus-server witness     # 见证节点（同样读取上面的 ARGUS_HA_* 变量）
argus-server ha          # 在任意成员上查看各节点角色、租约和同步情况
```

在任意成员上，`argus-server servers / exec / shell` 会自动找到当前主节点执行。

## 安全模型

**agent**

- 只主动向外连接 `wss://面板域名`，不监听任何端口。
- 注册令牌有效期 24 小时，只能使用一次；换取的长期密钥在服务端只保存 sha256。
- 安装脚本会校验 agent 二进制的 sha256。
- 标准安装以低权限用户 `argus-agent` 运行，并启用完整的 systemd 沙箱（`ProtectSystem=strict`、`NoNewPrivileges`、`MemoryDenyWriteExecute` 等），这种安装方式不能开启终端。

**网页终端**

必须同时满足下面五个条件才能打开：

1. 后台全局开关已开启。
2. 这台机器的开关已开启。
3. agent 使用 `--terminal` 安装（以 root 运行）。
4. 管理员已登录。
5. 请求通过同源校验。

每次打开都会写入审计日志并发送 Telegram 通知，30 分钟无操作自动断开。

**管理后台**

- 只支持 GitHub OAuth 登录，按 GitHub 数字 ID 绑定唯一管理员，没有密码可以被爆破。
- 会话 Cookie 设置了 `HttpOnly`、`Secure` 和 `SameSite=Strict`。所有写操作都要 CSRF 令牌，并校验同源。

**服务端防护**

- 按 IP 分级限流。
- 限制请求体和 WebSocket 帧的大小。
- 拒绝请求中的未知 JSON 字段。
- 严格的 CSP，禁止内联脚本。
- 访客接口有缓存，抗刷。

**容器**

- 基于 distroless/static，以非 root 用户 65532 运行，镜像内没有 shell。
- 支持只读根文件系统和 `cap_drop: ALL`。

发现安全问题请通过 GitHub 的 [Private vulnerability reporting](../../security/advisories/new) 私下报告，不要公开提 issue。

## 从源码构建

需要 Go 1.27 及以上版本：

```bash
go test ./...                                    # 含端到端测试（真实 agent + TLS）
CGO_ENABLED=0 go build -trimpath -ldflags='-s -w' -o bin/argus-server ./cmd/argus-server
for a in amd64 arm64; do
  CGO_ENABLED=0 GOARCH=$a go build -trimpath -ldflags='-s -w' -o dist/argus-agent-linux-$a ./cmd/argus-agent
done
./bin/argus-server --public-url https://status.example.com --dist ./dist --data ./data
```

也可以直接构建镜像：`docker build -t argus .`。

### 目录结构

```
cmd/argus-server   面板 + agent 中心（HTTP API、WebSocket、告警、演示模式）
cmd/argus-agent    采集端（指标、TCP ping、HTTP 探测、可选终端）
internal/proto     agent 与服务端之间的消息定义
web/               前端（原生 JS，构建时嵌入二进制）
deploy/            Caddy 与 nginx 配置示例
```

## 第三方组件

前端内嵌了以下库，各自保留原许可证：

- [xterm.js](https://github.com/xtermjs/xterm.js)（MIT）
- [d3-geo / d3-array](https://github.com/d3/d3)（ISC）
- [topojson-client](https://github.com/topojson/topojson-client)（ISC）
- [world-atlas](https://github.com/topojson/world-atlas)（ISC，数据来自 Natural Earth）
- [Simple Icons](https://github.com/simple-icons/simple-icons)（CC0，系统图标；商标归各自所有者）

IP 定位数据：[IP Geolocation by DB-IP](https://db-ip.com)（CC BY 4.0），运行时下载，不包含在仓库和镜像中。

Go 依赖：

- [coder/websocket](https://github.com/coder/websocket)（ISC）
- [creack/pty](https://github.com/creack/pty)（MIT）
- [oschwald/maxminddb-golang](https://github.com/oschwald/maxminddb-golang)（ISC）

## 许可证

[Apache-2.0](LICENSE)

---

<a id="english"></a>

## English

Argus is a lightweight, security-first, self-hosted server monitoring dashboard (a hardened alternative to Nezha). The UI is currently in Chinese.

**High availability (optional).** Run two or more panel nodes plus witnesses (`argus-server witness`). Only the node holding a lease from a majority of members serves; it re-checks every 3 s and exits if it cannot renew, so leaders never overlap. The leader replicates `data.json` on every change and history every 30 s; a standby takes over about 25 s after the leader fails, can repoint a Cloudflare DNS record and notifies Telegram, and hands back to a higher-priority node once it has been healthy and in sync for 10 minutes. Configure with the `ARGUS_HA_*` variables above; keep the HA port on a private network.

- **Monitoring:** interactive 3D globe; real-time CPU, memory, disk, network and load; 24 h history.
- **Latency:** TCP-ping latency and loss to configurable targets, kept for 48 h.
- **Website checks:** distributed HTTP(S) checks run from every agent, with uptime bars and certificate expiry.
- **Billing and alerts:** billing and renewal reminders; Telegram alerts.
- **Install:** one-time install commands generated in the web UI.
- **Terminal:** an optional web terminal, off by default and gated three ways.

**Try the demo** (fictional data):

```bash
docker run --rm -p 8650:8650 -e ARGUS_DEMO=1 bytezen/argus
```

**Production:** use `docker-compose.yml`, which bundles Caddy for automatic HTTPS:

1. Set `DOMAIN` in `.env` and run `docker compose up -d`.
2. Open the site and click 「初始化管理员」 (Set up admin).
3. Create a GitHub OAuth App with callback `https://<domain>/auth/github/callback`.
4. Get the one-time setup code with `docker exec argus argus-server setup-code`.

Agents only make outbound `wss://` connections and run as an unprivileged, sandboxed systemd service. Admin login is GitHub OAuth only, bound to a single GitHub user ID. See the configuration table above for the environment variables.
