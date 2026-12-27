# MSBOOST Clash 软路由 Fake-IP 整改计划

> 日期：2026-12-07
> 涉及：MSBOOST 启动器（`MSBOOST-Launcher.exe`、`msboostctl`、自编 `ProxyBridgeCore.dll` 补丁 P6）
> 代码基准：启动器 `8b283d5`（v1.2.1）；内嵌 mieru v3.39.0；分流核心 ProxyBridge v4.1.0（已有补丁 P1、P4、P5；文中 ProxyBridge 行号均按子模块原文 `third_party/ProxyBridge/Windows/src/` 计算，与 `.cache/core-src/` 已打补丁后的行号略有偏移）
> 状态：阶段一至三已实施（分支 `feat/clash-fakeip`，PR #13）；CI 的 MSVC 编译无警告；2026-12-07 三轮真机测试（Clash Fake-IP 两轮、无 Clash 一轮）通过，见第 9 节末；未测项见第 7 节

## 1. 问题背景与结论

当用户局域网部署 Clash / Mihomo 软路由（OpenClash、ShellCrash、Nikki 等）并启用 Fake-IP（默认 `198.18.0.1/16` 或 `198.18.0.0/15`，IPv6 一般在 `fc00::/7` ULA 段）时，启动器存在两个问题，目前必须要求用户在软路由手动配置 `fake-ip-filter` 才能使用：

1. **配置入口为域名时解析不到真实 IP**：`engine.Start` 和网络检测 `probe.ResolveRelay` 直接走系统 DNS，软路由返回 `198.18.x.x`（Fake-IP）。入口测速显示和连接的是假地址，内核建连也可能被软路由二次代理或中断。
2. **游戏被 Nexon 反作弊强制关闭（闪退）**：游戏和反作弊进程通过 Windows DNS Client（`svchost.exe`）向软路由查域名拿到 `198.18.x.x`。已确认 **Nexon 反作弊本身只要拿到 Fake-IP 就会强制关闭游戏**（仅靠代理层把 `198.18.x.x` 还原为域名转发无法解决反作弊校验失败）。

### 核心结论

不要求用户改动软路由 Clash 配置，不修改 Windows 网卡 DNS 或注册表（NRPT），不注入/Hook 任何游戏进程（零反作弊风险），由启动器本地透明解决：

- **问题 1（入口域名拿真实 IP）**：新增 `internal/dnsx` 包，实现 Fake-IP 感知的 **DoH（RFC 8484）解析器**，接入 `mieru` 客户端解析器与入口测速 `ResolveRelay`。系统 DNS 返回正常地址时沿用系统结果；返回 Fake-IP 或失败时自动走 DoH（主力阿里 `https://223.5.5.5/dns-query` 及 IPv6 `https://dns.alidns.com/dns-query` 直连 `[2400:3200::1]:443` → 备选 `https://doh.pub/dns-query` → 兜底 Cloudflare `https://1.1.1.1/dns-query` 及 IPv6 `https://cloudflare-dns.com/dns-query` 直连 `[2606:4700:4700::1111]:443`）。若 DoH 全部失败，退回系统 DNS 结果并告警提示，避免原本能经软路由连上的用户彻底不可用。同步升级 `probe.PublicLookup` 避免被软路由 53 端口劫持，并在 `CheckDNS` 中显式识别 Fake-IP。
- **问题 2（游戏与反作弊直拿真实 IP）**：在 ProxyBridge 新增补丁 **P6（游戏域名透明 DNS 接管）** + Go 侧本地 UDP DNS 解析服务。加速期间，WinDivert 顺手检查出站 UDP/53 查询的域名：
  - **命中内置 Nexon / 各地区 MapleStory 官服域名清单**（严格对齐上游 `mozziexwz/node` `installers/node/msboost.sh:906-921` 的全部 16 个官服域名，不含任何私服） → 拦截并转向 Go 本地 DNS 服务，**主路径走本地直连 DoH（30–70 ms）** 解析出真实公网 IP（全失败时降级经节点隧道 DoH，最终仍失败则原样转发给原 DNS 服务器，最坏情况不劣于现状），再伪装成原 DNS 服务器回包注回 Windows；**同时 P6 在还原回包时顺手调用 `snoop_dns_response()`** 记下 `真实 IP → 域名`，使现有 `SendDomainToProxy` 机制保持有效，远端节点照常按域名做就近解析；
  - **其余所有域名**（YouTube、Google、国内站点等）→ 原样放行给软路由 Clash，**完全不影响其他软件的 Fake-IP 和科学上网**。
  - 启动分流后与停止加速后均自动调用 `DnsFlushResolverCache` 清空系统 DNS 缓存；停止加速或进程异常退出时 WinDivert 自动关闭，系统零残留。

### 明确不采用的方案

| 方案 | 不采用原因 |
|---|---|
| 仅在代理层把 `198.18.x.x` 还原为域名发给节点 | 已确认 Nexon 反作弊本身收到 Fake-IP 就会强关游戏，必须让进程直接拿到真实 IP |
| 明文 UDP/53 直查 `223.5.5.5:53` / `119.29.29.29:53` | 软路由通常开启 53 端口透明劫持（DNS Hijack），发往外网 53 的 UDP 包仍会被重定向回 Clash 返回 `198.18.x.x` |
| DNSPod 纯 IP DoH（`1.12.12.12` / `120.53.53.53`） | 腾讯云 DNSPod 官方公告已“不再公开提供免费版纯 IP 接入（暂时不下线）”，缺乏调度保障且可能出现证书/连通异常，改用官方推荐域名 `https://doh.pub/dns-query` |
| DLL 注入 / Hook `getaddrinfo`、`DnsQuery` | BlackCipher / NGS 反作弊红线，极高概率触发闪退或封号 |
| 全局改写所有 `198.18.x.x` DNS 应答或改网卡 DNS | Windows DNS 均由 `svchost.exe` 代发，全局改写会破坏用户软路由 Clash 对其他软件的代理分流 |
| 修改注册表 NRPT 策略 | NRPT 走明文 53 端口仍会被软路由 DNS 劫持；写系统注册表在进程异常崩溃后会残留策略导致断网；且拦不住绕过系统服务直发 53 的包 |
| 放行 `198.18.x.x` 直连软路由 | 游戏流量退回软路由节点，失去 MSBOOST 专线加速并触发地区限制 |

---

## 2. 现状核对（基准 `8b283d5`）

| 模块 | 文件与行号 | 现状 |
|---|---|---|
| 核心入口解析 | `internal/engine/engine.go:61-62` | 向 `appctlcommon.NewClientMuxFromProfile` 传入空 `&net.Resolver{}`，解析入口 `domainName` 时命中软路由返回 `198.18.x.x` |
| 入口测速解析 | `internal/probe/entrance.go:79-112` | `ResolveRelay` 调用 `net.DefaultResolver.LookupIPAddr`，同样拿到 `198.18.x.x`，测到的是软路由本地假延迟 |
| 游戏 DNS 检测 | `internal/probe/dns.go:16,124-153` | `PublicLookup` 用明文 UDP/53 问 `223.5.5.5`/`119.29.29.29`，会被软路由 53 劫持；`CheckDNS` 未识别 `198.18.0.0/15`，把 Fake-IP 误判为“正常” |
| 进程与域名清单 | `internal/profiles/profiles.go:52-160` | 只有 `Processes` 白名单和 4 个检测用 `GameDomains`，没有用于 DNS 拦截的通配符域名清单 |
| ProxyBridge 刷新缓存 | `third_party/ProxyBridge/Windows/src/ProxyBridge.c:1167-1168` | 仅在 `if (g_has_domain_rules)` 时调用 `flush_dns_resolver_cache()`，而 MSBOOST 规则的域名字段是 `*`，缓存从未被刷新 |
| ProxyBridge 嗅探缓存 | `third_party/ProxyBridge/Windows/src/pb_internal.h:80` | `DNS_CACHE_TTL_MS = 300000`（5 分钟），仅用于未命中拦截清单时的 `SendDomainToProxy` 兜底 |
| ProxyBridge 现成工具函数 | `third_party/ProxyBridge/Windows/src/pb_dns.c:135`、`pb_rules.c:435` | 已有 `dns_parse_name()`（支持压缩指针）和 `match_domain_list()`（支持 `*.nexon.com` 同时匹配根域名与子域名），可直接复用 |
| ProxyBridge 可选导出约定 | `internal/redirector/core_windows.go:52-54` | `optionalExports` 用于兼容不含新补丁的 DLL（如 P4 `SetLocalhostProxyPorts`） |
| 补丁构建流程 | `scripts/prepare-core-src.ps1`、`scripts/build-core.ps1` | 自动复制上游源码到 `.cache/core-src`、转 LF、按序 `git apply` `third_party/patches/*.patch` 并反向校验，自动编译目录下全部 `*.c` |

---

## 3. 问题 1 详细设计：Fake-IP 感知的 DoH 解析器（`internal/dnsx`）

新增独立包 `internal/dnsx`（只依赖标准库与 `go.mod` 中已有的 `golang.org/x/net/dns/dnsmessage`，不引入任何新依赖，不依赖其他 `internal/*` 包）。

### 3.1 Fake-IP 判定（`internal/dnsx/fakeip.go`）

```go
// IsFakeIP reports whether ip falls in a known proxy Fake-IP pool:
//   - IPv4 198.18.0.0/15 (RFC 2544; Clash/Mihomo default 198.18.0.1/16, sing-box 198.18.0.0/15)
//   - IPv6 fc00::/7 (RFC 4193 ULA; covers default fc00::/18 and custom IPv6 fake-ip ranges;
//     public game servers and public entrances never use ULA)
// IPv4-mapped IPv6 addresses (::ffff:198.18.x.x) are unwrapped and checked as IPv4.
func IsFakeIP(ip net.IP) bool
func ContainsFakeIP(ips []net.IP) bool
func FilterFakeIP(ips []net.IP) []net.IP
```

另外提供 `IsNonPublicEntrance(ip net.IP) bool` 供入口域名解析校验：除 `IsFakeIP`（含 `198.18.0.0/15` 与 `fc00::/7`）外，还识别 `100.64.0.0/10`（CGNAT，部分定制 Fake-IP 配置会用）。

### 3.2 DoH 客户端（`internal/dnsx/doh.go`）

实现标准 **RFC 8484 Wire Format**（`POST <url>`，`Content-Type: application/dns-message`，`Accept: application/dns-message`）：

1. **端点定义与证书校验关键约束**：
   - 使用结构 `DoHEndpoint{URL string, DialAddr string}`：`DialAddr` 非空时，HTTP Transport 的 `DialContext` 直接拨号 `DialAddr`（不走 DNS 解析），而 HTTP `Host` 与 TLS `ServerName` / 证书校验沿用 `URL` 中的主机名。
   - **实测坑点（必须按此实现）**：阿里 IPv6 DoH `[2400:3200::1]` 的 TLS 证书只包含 `*.alidns.com` 和 IPv4 地址（`223.5.5.5`、`223.6.6.6` 等），**不含 `2400:3200::1` IP SAN**，直接请求 `https://[2400:3200::1]/dns-query` 必然触发 TLS 证书校验失败！必须将 URL 设为 `https://dns.alidns.com/dns-query`、拨号地址固定为 `[2400:3200::1]:443`。Cloudflare IPv6 同理，URL 设为 `https://cloudflare-dns.com/dns-query`、拨号地址固定为 `[2606:4700:4700::1111]:443`。
2. **HTTP Transport 约束**：
   - `Proxy: nil`（**严禁**走 `http.ProxyFromEnvironment` / 系统代理）；
   - 开启连接池复用（`MaxIdleConnsPerHost: 4`、`IdleConnTimeout: 60s`、`ForceAttemptHTTP2: true`）；
   - 限制响应体大小（如 `io.LimitReader(resp.Body, 64<<10)`），状态码必须为 `200`。
3. **默认本地直连 DoH 梯队（阶梯竞速）**：

   | 梯队 | 端点（URL / 固定拨号地址） | 触发时机 | 说明 |
   |---|---|---|---|
   | 第 1 梯队（主力，不走系统 DNS） | IPv4：`https://223.5.5.5/dns-query`（直连 `223.5.5.5:443`）；IPv6：`https://dns.alidns.com/dns-query`（固定拨号 `[2400:3200::1]:443`） | `t = 0`（IPv6 端点在本机具备 IPv6 时参与，或并发尝试） | 不经过系统 DNS，不产生 Fake-IP，在 Clash 下命中 `GEOIP,CN,DIRECT`，国内延迟 30–70 ms 且运营商就近解析最准；IPv4 端点同样支持查 `AAAA`（IPv6）记录，IPv6 端点兼容纯 IPv6 环境 |
   | 第 2 梯队（国内备选） | `https://doh.pub/dns-query` | 第 1 梯队全部失败，或等待 800 ms 仍无结果 | DNSPod 官方域名 DoH（替代不再公开推荐的 `1.12.12.12`）。即使软路由对 `doh.pub` 返回 Fake-IP，因启动器自身不被 ProxyBridge 拦截，软路由仍可正常连上腾讯 DoH 并拿回真实 IP |
   | 第 3 梯队（兜底） | IPv4：`https://1.1.1.1/dns-query`；IPv6：`https://cloudflare-dns.com/dns-query`（固定拨号 `[2606:4700:4700::1111]:443`） | 前两梯队全部失败，或等待 1600 ms 仍无结果 | 供海外网络或国内 DoH 均不可达时兜底 |

4. **对外接口**：
   - `Exchange(ctx context.Context, query []byte) ([]byte, error)`：发送原始 DNS 报文，返回原始 DNS 响应报文（供问题 2 本地 DNS 服务器直接透传使用，同时校验回复中的 ID 匹配与响应合法性）。
   - `LookupIP(ctx context.Context, network, host string) ([]net.IP, error)`：
     - `network == "ip4"` → 查 `TypeA`；
     - `network == "ip6"` → 查 `TypeAAAA`；
     - `network == ""` 或 `"ip"` → **并发查 `TypeA` 和 `TypeAAAA`**，合并去重；只要其中一种记录查到即算成功（兼容纯 IPv4 入口域名和纯 IPv6 入口域名）。
     - 自动过滤结果中的 `IsFakeIP` 和未指定地址（`0.0.0.0` / `::`）。
5. **支持自定义 Dialer 的 DoH 客户端构造**：
   - `NewDoHClient(tiers [][]DoHEndpoint, dialContext func(ctx context.Context, network, addr string) (net.Conn, error))`
   - `dialContext == nil` 时使用带 `DialAddr` 覆盖的标准 `net.Dialer` 直连；传入 SOCKS5 Dialer 时可复用同一套 DoH 代码作为问题 2 的隧道降级路径。

### 3.3 入口解析器 `EntranceResolver`（`internal/dnsx/entrance.go`）

实现 `mieru` 的 `apicommon.DNSResolver` 接口（`LookupIP(ctx context.Context, network, host string) ([]net.IP, error)`）：

1. 若 `host` 是 IP 字面量，直接返回。
2. 先用系统解析器（可注入以便单测，默认 `net.DefaultResolver`）查询。
3. 若系统解析成功且结果中**不含 `IsFakeIP`（且不含 CGNAT 等不可达假地址）**：直接返回系统结果，保持普通网络零行为变化（保留本地 `hosts` 和 ISP DNS）。
4. 若系统解析命中 Fake-IP 或返回错误：
   - 自动切换本地直连 DoH（3.2 梯队）解析；
   - DoH 成功时：触发一次去重回调/日志（例如：`入口域名 relay.example.com 系统 DNS 返回 Fake-IP（198.18.0.12），已改用 DoH 解析为 203.0.113.10`），返回 DoH 真实地址；
   - **降级保底（关键）**：若系统解析返回了 Fake-IP 而所有 DoH 均失败（例如受限网络屏蔽 DoH），**不要直接报错阻断连接**，而是**退回使用系统 DNS 返回的结果**，并在日志与网络检测页醒目提示“入口域名被解析为 Fake-IP，且通过 DoH 获取真实地址失败，已回退使用系统解析结果”（今天拿到假 IP 经软路由转发仍可连上，不能让原本可用的用户彻底断连）。若系统解析本身也失败且 DoH 也失败，再返回错误。
5. **双栈排序（适配 `mieru` 只拨第一个地址的行为）**：
   - DoH 返回的地址没有操作系统 RFC 6724 路由排序，而 `mieru` 内部 `apicommon.ResolveTCPAddr` / `ResolveUDPAddr` 只拨 `ips[0]`（`mieru/apis/common/dns.go:133,174`）。
   - `EntranceResolver` 接收可选的 `IPv6Reachable func(net.IP) bool`（接线时传 `func(ip net.IP) bool { return probe.IPv6Route(ip) == nil }`）：当 `network == "ip"` 同时返回 IPv4 与 IPv6 时，**把本机连不通的 IPv6 排到切片末尾**（IPv4 及可达 IPv6 在前；纯 IPv6 域名若全部不可达则原样保留，交由 `EntranceLatency` 照常识别为 `NoIPv6`）。

### 3.4 接入点改动

| 文件 | 改动内容 |
|---|---|
| `internal/engine/engine.go` | `Start`（或新增可选参数 `StartWithResolver`，保持兼容）不再传裸 `&net.Resolver{}`，改为传入 `dnsx.EntranceResolver`；并把绕过 Fake-IP 的日志写到启动器日志 |
| `internal/probe/entrance.go` | `ResolveRelay` 改为调用同一个 `dnsx.EntranceResolver`（通过包级可替换变量 `RelayLookup` 便于单元测试），保证网络检测测到的入口 IP 与 `mieru` 实际连接的入口 IP 一致 |
| `internal/probe/dns.go` | ① `PublicLookup` 改为先/直接走 `dnsx` 本地直连 DoH（避免软路由 53 端口劫持把“公共 DNS 对照”也污染成 `198.18.x.x`）；② `DNSResult` 增加 Fake-IP 检测方法（`FakeIPs() []DNSLookup` / `HasFakeIP() bool`），未加速时若系统 DNS 对游戏域名返回 `198.18.x.x`，不再误报为“正常”，而是明确提示检测到 Fake-IP、开始加速后将自动解析真实 IP；加速中再次检测则应显示真实公网 IP 与“正常” |

---

## 4. 问题 2 详细设计：WinDivert 内置游戏域名 DNS 透明接管

### 4.1 总体数据流

```text
任意进程（游戏 / 反作弊 / 登录器 / 浏览器）调用系统 DNS
        │
        ▼
svchost.exe（或进程自身）发出 UDP 53 查询包
        │
        ▼
WinDivert 主句柄（ProxyBridge 补丁 P6，在 udp_direct_cached 和规则匹配之前）
        ├── 非匹配域名（YouTube、Google、微信等） ──▶ 原样放行给软路由 Clash（零干扰）
        └── 命中内置官服域名清单（*.nexon.com 等 16 个）
                │
                ▼ 记录 (client_src_port, is_ipv6) -> (orig_dns_ip, 53, client_ip)
                ▼ 改写目标端口为 Go 本地 DNS 端口（非回环互换 IP 并转入站；回环改目的为 127.0.0.1/::1 保持出站）
                │
                ▼
Go 本地 DNS 服务（internal/dnsx/server.go，运行在 MSBOOST-Launcher.exe 进程内）
        ├── 1. 查本地缓存（按 qname/qtype/qclass，返回时按已过时间扣减 TTL，singleflight 去重）
        ├── 2. 主路径：本地直连 DoH（223.5.5.5 / dns.alidns.com@[2400:3200::1] → doh.pub → 1.1.1.1，30–70 ms）
        ├── 3. 备路径：本地直连 DoH 全部失败时，经 MSBOOST 节点 SOCKS5 隧道走 DoH（1.1.1.1 / 8.8.8.8）
        ├── 4. 最终保底：所有 DoH 均失败时，用新 UDP socket 把原查询原样转发给原 DNS 服务器（fromAddr.IP:53），最坏情况等于现状
        └── 5. 校验回复无 Fake-IP → 回复原始 UDP 报文
                │
                ▼
WinDivert 捕获 Go 发出的出站包（SrcPort == local_dns_port）
        ▼ 顺手调用 snoop_dns_response() 记录「真实 IP → 域名」（保住现有 SendDomainToProxy 机制！）
        ▼ 查映射表恢复 SrcAddr = orig_dns_ip, SrcPort = 53, DstAddr = client_ip
        ▼ 重新计算校验和并注回系统（非回环 Outbound=FALSE；回环 Outbound=TRUE）
        │
        ▼
Windows / 游戏 / Nexon 反作弊直接拿到「真实公网 IP」──▶ 反作弊正常，不闪退
        │
        ▼
游戏向该真实公网 IP 发起 TCP/UDP 连接 ──▶ ProxyBridge 按进程规则接管并按域名（ATYP_DOMAIN）交给节点 ──▶ 节点自行就近解析并加速
```

### 4.2 ProxyBridge 补丁 P6（`third_party/patches/0004-dns-intercept.patch`）

遵循既有补丁规范（参见 `third_party/patches/PATCHES.md`、P4、P5）：保持 `third_party/ProxyBridge` 子模块原样，新增补丁文件 `0004-dns-intercept.patch`（LF 换行），新增独立实现文件 `pb_dns_intercept.c` 并在 `ProxyBridge.h` / `pb_internal.h` / `ProxyBridge.c` / `pb_dns.c` 做最小接入。

#### 4.2.1 新增导出 API（`ProxyBridge.h`）

```c
// MSBOOST patch P6: transparently redirect outbound UDP/53 queries whose QNAME
// matches `domains` (semicolon-separated wildcard list, e.g. "*.nexon.com;*.nexon.io")
// to the launcher's local UDP DNS server on `local_port_v4` / `local_port_v6`.
// Pass port 0 or NULL/"" domains to disable. Must be called before ProxyBridge_Start
// so the WinDivert filter covers the local ports; while running, calling again with
// the same ports updates the domain list in place without restarting WinDivert.
PROXYBRIDGE_API BOOL ProxyBridge_SetDNSIntercept(UINT16 local_port_v4, UINT16 local_port_v6, const char* domains);
```

- Go 侧把 `SetDNSIntercept` 加入 `internal/redirector/core_windows.go` 的 `optionalExports`（与 P4 `SetLocalhostProxyPorts` 同模式），旧 DLL 缺此导出时优雅降级并记日志。

#### 4.2.2 C 层数据结构与线程安全（`pb_dns_intercept.c`）

1. **配置状态**（由独立 `SRWLOCK g_dns_ic_lock` 保护，不与 `lock` 或 `g_rules_lock` 争抢）：
   - `volatile LONG g_dns_ic_port4`、`volatile LONG g_dns_ic_port6`（`0` 表示该地址族未启用）；
   - `char *g_dns_ic_domains`（堆拷贝，动态更新时替换并释放旧串，读路径持共享锁或拷贝到栈上 2 KB 缓冲匹配）。
2. **会话映射表（零 `malloc` 固定容量哈希/槽表）**：
   - 固定大小 512 槽位（按 `client_src_port` 哈希 + 线性探测，超满时淘汰最旧条目），记录：
     - `BOOL used, is_ipv6`
     - `UINT16 client_port`
     - `UINT32 client_ip4, orig_dns_ip4`（或 `UINT8 client_ip6[16], orig_dns_ip6[16]`）
     - `ULONGLONG expire_tick`（TTL 15 秒，足以覆盖慢速上游重试，防旧条目污染端口复用）
   - `ProxyBridge_Stop()` 时清空表并打印一行汇总日志（类似 P5 的 summary：`DNS intercept summary: N matched (v4/v6), M replies restored, K external dropped`），方便诊断包排错。
3. **DNS Query 解析**：
   - 复用 `pb_dns.c:135` 的 `dns_parse_name()`。
   - 提取函数 `dns_extract_query_name(const UINT8 *payload, int len, char *out, size_t out_size)`：
     - 检查 `len >= 12`；
     - `flags = (payload[2] << 8) | payload[3]`：必须 `!(flags & 0x8000)`（QR=0，仅拦查询，不拦响应）且 `((flags >> 11) & 0x0F) == 0`（标准查询 OPCODE=0）；
     - `qdcount = (payload[4] << 8) | payload[5]`：必须 `>= 1`；
     - 从 `offset = 12` 解析 `qname`，去掉末尾 `.`（若有）；
     - 复用 `pb_rules.c:435` 的 `match_domain_list()` 匹配 `g_dns_ic_domains`。
   - **防环路保护（关键，供最终兜底转发原 DNS 使用）**：仅在 QNAME 命中名单后，校验一次源端口对应 PID 不是 `g_current_process_id`（未命中名单的 99% DNS 包不做 PID 查询，零额外开销）。**注意**：IPv4 查询 PID 前必须先调用 `remove_cached_pid(src_ip, sp, TRUE)`（或直接绕过 30 秒 `pid_cache` 查 `owner_table_fetch`），避免 Go 兜底转发新建的临时 UDP 端口恰好复用了 30 秒内 `svchost.exe` 用过的端口而命中陈旧 PID 缓存导致环路。

#### 4.2.3 接入 `ProxyBridge.c` 的精确位置（行号按子模块原文 `third_party/ProxyBridge/Windows/src/ProxyBridge.c`）

1. **WinDivert 过滤表达式（`ProxyBridge.c:1221`）**：
   - 在现有 filter 中，当 `g_dns_ic_port4 != 0` 时，于 IPv4 UDP 条件追加 `or udp.DstPort == <port4>`；当 `g_dns_ic_port6 != 0` 时，于 IPv6 UDP 条件追加 `or udp.DstPort == <port6>`。
   - 目的：捕获外部主机试图直接发往本地 `0.0.0.0:<port4>` / `[::]:<port6>` 的非 impostor 入站 UDP 包，并在入站分支直接丢弃（安全边界，防止局域网其他机器把启动器当开放 DNS 转发器）。
   - 注意：`ProxyBridge_Start()` 内部原本 `filter[FILTER_BUFFER_SIZE]` 为 1024 字节，需核对拼接后长度，必要时将 `FILTER_BUFFER_SIZE` 扩到 1536 或 2048 防止截断。
2. **IPv4 UDP 出站路径（`ProxyBridge.c:570` 处，紧接 `LOCAL_UDP_RELAY_PORT` 判断 `:572` 之后、早于 `udp_flow_validate` 和 `udp_direct_cached`）**：
   - **分支 A（Go 本地 DNS 的回包）**：`if (g_dns_ic_port4 && sp == g_dns_ic_port4)`
     - 按 `dp`（即 `client_port`）查会话表；查不到则丢弃；
     - **顺手调用 `snoop_dns_response(udp_payload, udp_payload_len)`**（校验长度不越界）：因为 P6 注回的包带 `impostor` 标志不会再进入入站 UDP/53 嗅探分支，必须在这里记下 `真实 IP → 域名`，才能保住 `SendDomainToProxy`（节点侧继续按域名做海外就近解析）！
     - 恢复 `ip_header->SrcAddr = orig_dns_ip4`、`ip_header->DstAddr = client_ip4`、`udp_header->SrcPort = htons(53)`；
     - 若 `client_ip4` 首字节不是 `127`（非回环），设 `addr.Outbound = FALSE`；回环保持 `addr.Outbound = TRUE`；
     - 跳到校验和重算 + `WinDivertSend`。
   - **分支 B（外部/系统发往 53 的 DNS 查询）**：`if (g_dns_ic_port4 && dp == 53)`
     - 解析 UDP payload（校验 `udp_payload_len <= packet_len - ip_hdr_len - 8` 防止畸形包越界）；
     - 命中 `dns_intercept_match_query(...)` 且不是本进程（绕过 `pid_cache` 查实时 PID）时：
       - 存入会话表 `(sp, FALSE, src_ip, dst_ip)`；
       - 改 `udp_header->DstPort = htons(g_dns_ic_port4)`；
       - 若 `src_ip` 首字节为 `127`（如本机 Clash `127.0.0.1:53`）：改 `ip_header->DstAddr = htonl(INADDR_LOOPBACK)`，保持 `addr.Outbound = TRUE`；
       - 否则（如软路由 `192.168.x.1:53` 或公网 DNS）：互换 `SrcAddr` 与 `DstAddr`，设 `addr.Outbound = FALSE`；
       - 跳到校验和重算 + `WinDivertSend`。
     - 未命中则原样落入后续逻辑（放行给软路由 Clash）。
3. **IPv4 UDP 入站路径（`ProxyBridge.c:757` 处）**：
   - `if (g_dns_ic_port4 && udp_header->DstPort == htons(g_dns_ic_port4))` → 计数并 `continue;`（丢弃外部直连包；本机注入的合法转向包带 `impostor` 标志不会进此分支）。
4. **IPv6 UDP 路径（`ProxyBridge.c:205` 与 `:347` 处）**：
   - 与 IPv4 完全对称（分支 A 同样调用 `snoop_dns_response()` 记录 IPv6 `AAAA` 映射）！
   - **关键注意点**：分支 B（`dp == 53`）必须放在 **`ProxyBridge.c:245` 的 `is_ipv6_multicast_or_linklocal` 检查之前**！因为很多 OpenWrt 软路由通过 RDNSS 下发的 IPv6 DNS 服务器地址正是链路本地单播地址 `fe80::1`；只需跳过组播地址（`dst[0] == 0xFF`），不能跳过 `fe80::` 单播！
   - Go 侧 IPv6 socket 使用 `ReadFromUDP` 读取时会自动带上 `Zone`（scope ID），原样 `WriteToUDP(resp, fromAddr)` 即可正确回发给链路本地地址。
5. **顺带修复现有 ProxyBridge DNS 嗅探的两处缺陷（作为兜底）**：
   - `ProxyBridge.c:1167`：将 `if (g_has_domain_rules) flush_dns_resolver_cache();` 扩展为同时检查是否有启用 `send_domain_to_proxy` 的配置或启用了 DNS 拦截（注意见 4.5：Go 侧也会在 `red.Start()` 成功后主动调一次 `winsys.FlushDNSCache()`，确保在 WinDivert 句柄已打开后刷新）。
   - `pb_dns.c`：对 `dns_cache_store` 中落入 `198.18.0.0/15`（及 `fc00::/7`）的 Fake-IP 映射，TTL 改为长效（如 24 小时，或在 `dns_cache_lookup` 命中时续期），避免未在核心拦截名单内的第三方 WebView 域名在 5 分钟后因嗅探缓存过期断连。

### 4.3 Go 侧本地 DNS 解析服务（`internal/dnsx/server.go`）

1. **监听与绑定**：
   - IPv4：`net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4zero, Port: 0})` → 得到 `port4`；
   - IPv6：`net.ListenUDP("udp6", &net.UDPAddr{IP: net.IPv6unspecified, Port: 0})`（Windows 上 Go 默认设置 `IPV6_V6ONLY=1`）→ 得到 `port6`（若本机禁用了 IPv6，`port6 = 0`，仅启用 IPv4 不报错）。
   - 因为 ProxyBridge 对非回环流量互换源/目的 IP 后以入站包送到本机网卡地址，所以必须绑定 `0.0.0.0` / `[::]`，与 ProxyBridge 自身的 `udp_relay_socket` 一致；外部访问已由 4.2.3 的 WinDivert 入站丢弃阻断，且 MSBOOST 现有防火墙规则 `MSBOOST relay <hash>` 已按可执行文件路径放行全部网络配置文件的入站流量。
2. **上游解析顺序（三层容灾：快优先、断网保底）**：
   - **第 1 层（主路径：本地直连 DoH）**：
     - 直接复用 3.2 的本地直连 DoH 梯队（`223.5.5.5` / `dns.alidns.com@[2400:3200::1]` → `doh.pub` → `1.1.1.1` / `cloudflare-dns.com@[2606:4700:4700::1111]`）；
     - 优势：国内延迟 30–70 ms（远快于 Windows DNS Client 1 秒重传阈值），不依赖隧道冷启动；因 P6 会在回包时调用 `snoop_dns_response()`，游戏拿到真实 IP 不触发反作弊，远端节点依然按 `ATYP_DOMAIN` 自行就近解析；同时对 `*.sdo.com` 等国内站点也拿到就近国内 IP，不绕远。
   - **第 2 层（备用：经 MSBOOST 节点隧道 DoH）**：
     - 仅在第 1 层本地直连 DoH 全部失败时触发（例如用户网络封锁了本地直连 DoH，但 MSBOOST 节点可连通）；
     - 复用 3.2 的 DoH 客户端，经本地 SOCKS5（`eng.Addr()` + 会话凭据）请求 `https://1.1.1.1/dns-query`（备选 `https://8.8.8.8/dns-query`），443 端口复用连接。
   - **第 3 层（最终保底：原样转发给原 DNS 服务器）**：
     - 当第 1、2 层所有 DoH 均失败时，**绝不直接返回 `SERVFAIL`**，而是新建一个**独立的临时 UDP socket**（**严禁**复用 `local_port` 监听 socket，以免源端口命中 P6 分支 A），把原查询原样发往 `fromAddr.IP:53`（IPv6 保留 `fromAddr.Zone`），收到回复后经监听 socket 返回给 Windows。因该临时 socket 属启动器进程，P6 的本进程放行判断会直接放行给原 DNS 服务器，保证最坏情况下退回至今天的行为、绝不把普通用户搞断网。
     - 仅当原 DNS 服务器转发也超时/失败时，再返回标准 `SERVFAIL`（RCODE=2）。
   - **缓存、TTL 扣减与报文大小**：
     - 按 `(lowercase(qname), qtype, qclass)` 缓存完整 DNS 响应报文与存入时间戳；缓存上限取响应内最小 Answer TTL 并钳位到 `[30s, 300s]`（负缓存 NXDOMAIN 最多 15s）；
     - **TTL 扣减**：命中缓存回包时，复制报文、替换头 2 字节为当前请求的 Transaction ID，并**把所有 Answer/Authority/Additional RR 的 TTL 减去已经过的秒数（下限 1 秒）**，防止 Windows 重复缓存整轮；
     - **UDP 响应长度 / EDNS0 处理**：检查请求中的 EDNS0 OPT 声明的最大 UDP 载荷（未声明时按 512 字节）；若响应超过该长度，按 RFC 1035 截断并置 `TC=1`（补齐单元测试验证）；
     - 同一 `(qname, qtype, qclass)` 的并发查询用 singleflight 合并，避免游戏启动瞬间发出数十条重复上游查询。
   - **安全检查与日志**：
     - 对 DoH 上游（第 1、2 层）返回的 A/AAAA 记录校验不含 `IsFakeIP`，若意外命中则丢弃并继续下一层（第 3 层原 DNS 保底转发原样透传不做丢弃）；
     - 首次拦截并成功解析某个域名时写一条去重日志（`游戏域名 DNS 接管：x-csauth.ngs.nexon.com → 52.32.x.x（直连 DoH）`），上限 200 条，会话结束打印汇总（总请求数、缓存命中、直连 DoH 数、隧道 DoH 数、回退原 DNS 数、失败数）。
3. **并发控制**：
   - 读包循环异步派发 goroutine 处理，限制最大并发数（如 64）与单次查询超时（4s），`Close()` 时关闭 UDP socket 并等待所有处理结束。

### 4.4 内置拦截域名清单（`internal/profiles/profiles.go`）

1. **`Game` 结构体新增 `DNSDomains []string` 与 `DNSDomainList() string`**：
   - `DefaultMapleStory().DNSDomains` **严格 1:1 对齐上游 `mozziexwz/node`（`installers/node/msboost.sh:906-921`）的 Nexon 及各地区 MapleStory 官服段（共 16 个域名）**（`match_domain_pattern` 对 `*.example.com` 自动同时匹配根域名 `example.com`）：
     - Nexon 与直营服（GMS / KMS / JMS / M / MSW）：`*.nexon.com`、`*.nexon.net`、`*.nexon.io`、`*.nexon.co.jp`、`*.nexon.co.kr`、`*.nexoncdn.co.kr`、`*.nexongames.co.kr`、`*.nexonstatic.com`、`*.maplestory.com`
     - 其他地区官服（SEA / 台服 / 国服）：`*.maplesea.com`、`*.asiasoftsea.com`、`*.playpark.com`、`*.playpark.net`、`*.beanfun.com`、`*.gamania.com`、`*.sdo.com`（因主路径已改为国内直连 DoH，`sdo.com` 等国内站点仍解析为就近国内 IP，不会绕海外变慢；当前启动器只有一个统一的 `DefaultMapleStory` 配置，全覆盖各官服区）
   - **明确不纳入**：
     - 任何私服域名（不纳入上游 879–902 行的 GTop100 / 私服段）；
     - 公共基础平台与第三方服务（`*.amazonaws.com`、`*.cloudfront.net`、`*.akamai.net`、`*.google.com`、`www.gstatic.com`、`recaptcha.net` 等），以及 Discord / Steam 可选加速项域名（避免干扰浏览器软路由分流；如后续确有需要再单独按上游规则对齐）。
2. 校验规则：参考 `ValidateProcessName`，增加 `ValidateDomainPattern` 拒绝空串、含分号/空格、纯 `*` 通配符（防止误把全局域名全拦下来）。

### 4.5 生命周期编排与刷新时机（`internal/app/controller.go`、`internal/winsys`）

1. **新增 `internal/winsys/dns_windows.go`**：
   - 动态加载 `dnsapi.dll` 调用 `DnsFlushResolverCache()`，暴露 `winsys.FlushDNSCache() error`，并接入 `app.System` 接口（便于测试 mock）。
2. **`startSession` 精确启动顺序**：
   1. 启动 `eng`（`mieru` 核心，已使用问题 1 的 `EntranceResolver`）；
   2. 启动 Go 本地 DNS 服务 `dnsServer`（绑定 `port4`/`port6`，主路径本地直连 DoH + 备用 `eng` SOCKS5 隧道 DoH + 最终兜底原 DNS 服务器转发），注册 `undo` 关闭；
   3. 在 `red.Start()` **之前**，调用 `red.SetDNSIntercept(port4, port6, game.DNSDomainList())`（注册 `undo` 调 `red.SetDNSIntercept(0, 0, "")`）；
      - 若加载的是旧 DLL 返回 `ErrNoDNSIntercept`：记日志并继续（平滑降级，与 P4 `SetLocalhostProxyPorts` 一致）；
   4. 调用 `red.Start()` 打开 WinDivert 句柄；
   5. **`red.Start()` 成功之后**，立即调用 `sys.FlushDNSCache()` 清除加速前残留在 Windows `Dnscache` 里的 `198.18.x.x` 缓存（不能在 `red.Start()` 之前刷，否则在驱动就绪前的 500 ms 窗口内可能重新写入 Fake-IP）；
   6. 若此前已有游戏进程运行，保留并强化现有提醒（告知已运行进程内部缓存的旧 IP 需重启游戏生效）。
3. **`Stop()` 停止顺序**：
   - 先 `red.Stop()`（此时 WinDivert 已关闭，不再产生任何转发包）→ `red.SetDNSIntercept(0, 0, "")` → `sess.dnsServer.Close()` → 调用 `sys.FlushDNSCache()`（确保停止加速后系统 DNS 立即切回原状态，不残留加速期缓存）→ 写 DNS 接管汇总日志 → 正常关闭 `eng`。

### 4.6 诊断与可观测性增强（`internal/app/diag.go`、`internal/probe/dns.go`、`dto.go`、前端）

1. **漏网 Fake-IP 自动抓捕（`internal/app/diag.go`）**：
   - 在 `connDiag.decision` 和 `connDiag.request` 中检查目标 IP 是否命中 `dnsx.IsFakeIP`：
     - 日志行末尾标注 `（Fake-IP，域名可能未在拦截名单）`；
     - `connStats` 增加 `fakeIPTargets` 计数，停止加速汇总行一并输出。
   - 一旦未来 Nexon 新增未知根域名，客服从用户诊断包一眼就能发现并补齐清单。
2. **网络检测与诊断包（`internal/probe/dns.go`、`dto.go`、`frontend/src/pages/Check.tsx`、`Home.tsx`）**：
   - `CheckDNS` 对 `GameDomains()` 的检测结果区分为三类：
     - **正常**：返回真实 IPv4；
     - **检测到 Fake-IP**（本机返回 `198.18.x.x`，公共 DoH 返回真实 IP）：
       - 诊断包 `system.txt` 清晰列出本机 `198.18.x.x（Fake-IP）` 与公共 DoH 真实 IP；
       - 未加速时界面不报红错吓用户，也不误写“正常”，改为显示如 `检测到 Fake-IP（开始加速后自动处理）`（并给出一句温和说明：如加速前已打开登录器或游戏，开始加速后请重启游戏）；
       - 加速中再点“网络检测”时，因游戏域名已被 MSBOOST 接管，本机解析直接返回真实公网 IP，界面显示 `正常`，直观证明接管生效。
     - **解析失败**：维持原有 v1.1.2 的报错和建议逻辑（由于 `PublicLookup` 已改走 DoH，软路由 53 劫持不再误导对照结果）。
3. **状态栏说明**：无需新增复杂开关；加速页已有状态提示区（`Home.tsx:135-139`），保持界面简洁。

---

## 5. 文件改动清单

### 新增文件
- `internal/dnsx/fakeip.go`、`internal/dnsx/fakeip_test.go`：Fake-IP 网段判断与过滤
- `internal/dnsx/doh.go`、`internal/dnsx/doh_test.go`：RFC 8484 DoH 客户端、阶梯竞速、双栈 A/AAAA 查询
- `internal/dnsx/entrance.go`、`internal/dnsx/entrance_test.go`：入口解析器（实现 `apicommon.DNSResolver`）
- `internal/dnsx/server.go`、`internal/dnsx/server_test.go`：本地 UDP DNS 服务器（主路径直连 DoH + 备用隧道 DoH + 兜底原 DNS 转发 + 缓存/TTL 扣减 + singleflight + EDNS0/截断）
- `internal/winsys/dns_windows.go`、`internal/winsys/dns_windows_test.go`：`FlushDNSCache` 封装
- `third_party/patches/0004-dns-intercept.patch`：ProxyBridge 补丁 P6（新增 `pb_dns_intercept.c`，修改 `ProxyBridge.h`、`pb_internal.h`、`ProxyBridge.c`、`pb_dns.c`）

### 修改文件
- `third_party/patches/PATCHES.md`：登记补丁 P6 说明
- `internal/engine/engine.go`、`internal/engine/engine_test.go`：接入 `dnsx.EntranceResolver`
- `internal/probe/entrance.go`、`internal/probe/entrance_test.go`：`ResolveRelay` 接入入口解析器
- `internal/probe/dns.go`、`internal/probe/dns_test.go`：`PublicLookup` 改走 DoH；`DNSResult` 支持 Fake-IP 识别与文案
- `internal/profiles/profiles.go`、`internal/profiles/profiles_test.go`：新增 `DNSDomains`（16 个上游 Nexon 及各地区 MapleStory 官服域名）与校验
- `internal/redirector/core_windows.go`、`internal/redirector/core_windows_test.go`：增加可选导出 `SetDNSIntercept` 与 `ErrNoDNSIntercept`
- `internal/app/controller.go`、`internal/app/controller_test.go`：编排本地 DNS 服务、P6 拦截配置、`FlushDNSCache` 与回滚
- `internal/app/windows.go`：绑定 `coreAdapter.SetDNSIntercept` 与 `windowsSystem.FlushDNSCache`
- `internal/app/diag.go`、`internal/app/diag_test.go`：记录和汇总漏网 Fake-IP 目标
- `dto.go`、`frontend/src/api.ts`、`frontend/src/pages/Check.tsx`、`frontend/src/pages/Home.tsx`：适配 `CheckDNS` 的 Fake-IP 展示状态（避免未加速时误报正常或误报解析失败）
- `docs/guide/MSBOOST启动器使用指南.html`：补充软路由 Clash Fake-IP 兼容说明（说明无需手动配置 `fake-ip-filter`，但需先开加速再开游戏/登录器）

---

## 6. 实施顺序建议

1. **阶段一（纯 Go，解决入口域名与检测）**：完成 `internal/dnsx`（`fakeip`、`doh`、`entrance`），接入 `engine.go`、`probe/entrance.go`、`probe/dns.go` 并补齐单测。此阶段即可独立验证问题 1。
2. **阶段二（ProxyBridge 补丁 P6）**：编写 `0004-dns-intercept.patch`（`pb_dns_intercept.c` + `ProxyBridge.c`/`ProxyBridge.h`/`pb_internal.h`/`pb_dns.c`），运行 `scripts/prepare-core-src.ps1` 与 `scripts/build-core.ps1` 验证补丁反向检查与 MSVC x64 `/W4` 编译通过。
3. **阶段三（Go 本地 DNS 服务与控制器编排）**：完成 `internal/dnsx/server.go`、`internal/winsys/dns_windows.go`、`profiles.go`、`redirector/core_windows.go`、`app/controller.go`、`app/windows.go`、`app/diag.go` 与前端展示，运行全套 `go test ./...`。
4. **阶段四（真机验收）**：按第 7 节清单在真实 Clash 软路由 Fake-IP 环境及普通网络环境下完成验证。

---

## 7. 验收清单

### 单元测试与构建（CI 可执行）
- [x] `go test ./...` 全部通过（覆盖 Fake-IP 识别 `198.18.0.0/15` 与 `fc00::/7`、DoH 阶梯回退与 IPv6 固定拨号、A/AAAA 双栈与不可达 IPv6 排序、入口解析 Fake-IP 切换与 DoH 全失败回退、本地 UDP DNS 缓存/TTL 扣减/singleflight/EDNS0 截断/回退原 DNS、控制器启停/双端刷缓存/回滚/旧 DLL 降级、漏网 Fake-IP 诊断统计）
- [x] `scripts/prepare-core-src.ps1` 补丁正反向检查通过
- [x] `scripts/build-core.ps1` 编译 `ProxyBridgeCore.dll` 无警告无错误（PR #13 的 CI：MSVC 应用 0001–0004 后全部源文件无警告）

### 真机验收（Clash 软路由 Fake-IP 环境，不加任何 `fake-ip-filter`）
- [ ] **问题 1 — 域名入口（IPv4）**：导入入口为域名的配置，不开启加速点“网络检测”，“到中转服务器延迟”显示真实公网 IPv4 而非 `198.18.x.x`；日志记录已通过 DoH 绕过 Fake-IP；开始加速成功建立隧道
- [x] **问题 1 — 域名入口（IPv6）**：导入入口为 IPv6 域名的配置，通过 IPv4 DoH（`223.5.5.5`）及 IPv6 DoH 均能解析出真实 IPv6 入口，入口测速和加速正常（实测：`relay-ipv6.example.com` 本机 DNS 给 `198.18.27.186`，DoH 得到真实 IPv6，入口 155 ms，加速正常；未分别验证 IPv4 与 IPv6 两类 DoH 服务器）
- [ ] **问题 1 — 软路由 53 端口劫持验证**：软路由开启 DNS 劫持时，网络检测的“公共 DNS 对照”与入口解析均不受劫持影响，返回真实 IP
- [ ] **问题 2 — 加速中域名解析验证**：未加速时 `nslookup x-csauth.ngs.nexon.com` 返回 `198.18.x.x`；点击“开始加速”后，再查 `us-sso.nexon.io`、`x-csauth.ngs.nexon.com`、`config.na.nexon.com` 均直接返回真实公网 IP（且“网络检测”本机 DNS 一项显示正常）
- [x] **问题 2 — 非游戏流量零干扰验证**：加速期间，电脑浏览器查 `youtube.com` / `google.com` 仍从软路由拿到 `198.18.x.x`，科学上网与国内直连完全正常（由日志确认：加速期间名单外的 `ml.netcat.be` 仍从软路由拿到 `198.18.6.134`；未专门用浏览器测）
- [x] **问题 2 — MapleStory 实机验证**：先开 MSBOOST 加速，再打开 Nexon Launcher / Steam 与 MapleStory，登录、选服、进图、换频道、挂机 30 分钟以上不触发反作弊强退；诊断包日志中无游戏进程访问 `198.18.x.x` 记录（若有则核对漏网域名）（实测：Clash Fake-IP 下登录、进频道，游戏连接全是真实地址、无强退；无 Clash 下加速 31 分钟、换频道约 10 次，游戏一直在线。两种网络下游戏域名都由接管答复，路由器不参与）
- [ ] **停止与异常退出验证**：停止加速或强杀进程后，Windows DNS 解析立刻恢复原状，无端口/规则/注册表残留（部分：停止加速后本机 DNS 立即恢复为软路由的 Fake-IP；强杀进程和残留检查未测）
- [x] **无 Clash 普通网络回归**：在不使用软路由/代理的普通家庭网络下，入口解析沿用系统 DNS，游戏登录与延迟表现与 v1.2.1 一致（实测：路由器 DNS 对只有 IPv6 的入口域名回 no such host，自动改用 DoH 解析成功；接管 112 次查询失败 0；到中转 155 ms、到游戏 196 ms，与 Clash 下相当；本机没有 v1.2.1 在普通网络下的延迟记录可直接对比）

## 8. 风险与边界说明

| 风险 | 说明 | 应对 |
|---|---|---|
| Nexon 未来新增未知根域名 | 若新域名不在 `DNSDomains` 清单中，会回落到软路由拿到 Fake-IP | `diag.go` 自动标记并汇总命中 Fake-IP 的连接，客服通过诊断包即可定位补齐；同时 P6 顺带修复了 DNS 嗅探缓存过短问题，非反作弊的普通 HTTPS 域名仍可由 `SendDomainToProxy` 兜底 |
| 加速前游戏/登录器已启动 | `FlushDNSCache` 只能清 Windows 系统缓存，无法清空游戏/登录器已在进程内存中缓存的 `198.18.x.x` | 现有启动检测已提示重启已运行的游戏进程，使用指南补充说明“先开加速再开登录器和游戏” |
| 浏览器访问同名游戏域名 | 加速期间浏览器访问 `nexon.com` 等也会拿到真实 IP（与用户在 Clash 手配 `fake-ip-filter` 效果等价） | Clash 软路由对海外真实 IP 通常走 SNI 嗅探或 `MATCH,PROXY`，正常可访问；停止加速后立即恢复 |
| 本地网络屏蔽所有 DoH 端点 | 直连 DoH 全部超时或被阻断 | 问题 1（入口解析）退回系统 DNS 结果并告警；问题 2（游戏域名）先降级经节点隧道 DoH，仍失败则用独立 UDP socket 原样转发给原 DNS 服务器，最坏情况退回今天的行为，绝不把普通用户搞断网 |
| 回包超长触发截断（`TC=1`）回退 TCP 53 | P6 仅拦截 UDP/53，若触发 TCP 53 重查仍会走软路由拿到 Fake-IP | Nexon/官服应答体积很小（通常 60–200 字节），遵循客户端 EDNS0 声明的载荷上限并补充单测覆盖 |
| 软路由使用 IPv6 链路本地 DNS（`fe80::1`） | ProxyBridge 原代码在 IPv6 路径会提前放行所有 link-local 包 | 补丁 P6 明确把 IPv6 DNS 拦截放在 `is_ipv6_multicast_or_linklocal` 之前（仅跳过组播 `ff00::/8`），并由 Go UDP6 socket 保留 `Zone` 回发 |
| 加速前用户本机开启了 Windows 11 系统 DoH | 系统不发 UDP/53 包，WinDivert 无法按 UDP/53 拦截 | 软路由 Clash 环境下网卡 DNS 为局域网 IP（`192.168.x.1`），Windows 默认不会对局域网 IP 启用系统 DoH；如用户手动配了公网 DoH，则本身已不走软路由 Clash，不会拿到 Fake-IP |

## 9. 实施记录（与计划的差异）

实施时在计划基础上做了以下调整，行为与计划一致或更稳妥：

- **会话表的键**：P6 按（地址族、客户端端口、DNS 事务 ID）记录会话，而不只是客户端端口。Windows 可能从同一端口同时向两个 DNS 服务器发同一查询，按 ID 区分后两份回包各自还原到正确的服务器地址；同一查询的重复回包找不到会话直接丢弃。
- **域名清单的匹配**：C 侧把清单解析成固定数组（最多 64 条、每条 127 字节），逐条调用 `match_domain_pattern`，不复用 `match_domain_list`：后者把空清单和 `*` 当作“全部匹配”，用在拦截上会接管所有 DNS。只由 `*` 和 `.` 组成的条目被拒绝；Go 侧 `ValidateDomainPattern` 同样拒绝。
- **运行中改端口**：`ProxyBridge_SetDNSIntercept` 在运行中只允许改域名清单或关闭拦截；换端口返回 FALSE 并记日志（过滤条件只在启动时生成）。
- **刷新 DNS 缓存**：C 侧不改原有的启动前刷新，而是在截获开始后（启用拦截或存在 `send_domain_to_proxy` 配置时）再刷新一次；Go 侧照计划在 `red.Start()` 成功后和停止后各刷新一次。
- **过滤条件长度**：加上拦截子句后最长约 750 字节，仍在 1024 以内；`FILTER_BUFFER_SIZE` 照计划扩到 2048 留余量。
- **本地 DNS 服务**：名单外的域名回 `REFUSED`；直连与隧道 DoH 都连不上时记 30 秒“DoH 不可用”，期间游戏域名直接转发原 DNS 服务器，避免每次查询都先等 DoH 超时（DoH 能连上但答复不可用，例如含 Fake-IP 或 SERVFAIL，不算不可用）。原 DNS 服务器的答复原样转发、不缓存。超长答复先去掉授权段和附加段，仍超长才只留问题段并置 `TC`。
- **防环路**：除 P6 按实时 PID 放行启动器自己的转发外，Go 侧还记着转发所用的本地端口，万一转发被送回本地 DNS 服务就直接丢弃并计数。
- **诊断日志**：启动器经节点发出的隧道 DoH（`1.1.1.1:443`、`8.8.8.8:443`）不计入游戏连接，汇总时单独说明条数。
- **DoH 客户端**：每个服务器的 HTTP 传输各用一份 `tls.Config` 副本（`net/http` 配置 HTTP/2 时会改写它，共用一份在竞态检测下会报数据竞争）。
- **验证情况**：`go vet ./...`、`go test ./...`（`internal/dnsx` 另跑了 `-race`）、前端 `tsc --noEmit` 通过；补丁经 `prepare-core-src.ps1` 应用与反向检查通过；PR #13 的 CI 中 MSVC 编译无警告。
- **只对官服进程告警 Fake-IP**：诊断日志只在官服进程（游戏进程名单中去掉私服客户端，见 `profiles.IsOfficialProcess`）连到 Fake-IP 时标记并汇总“可能被反作弊关闭”。私服客户端（`MapleRoyals.exe`、`mr.dll`、`MapleLegends.exe`、`DreamMS.exe`）和加速项（Discord、Steam）的域名本来就不在接管名单内，也不受 Nexon 反作弊监控，不再误报；节点请求只有地址、没有进程名，某个 Fake-IP 若只被这些程序连过，同样不计入。

### 真机测试（2026-12-07）

环境：网卡 DNS 为路由器 `192.168.11.1`（前两轮开着 Clash Fake-IP，第三轮关闭 Clash），本机另开系统代理 `127.0.0.1:7897`；节点 `example-ipv6-relay`，入口为 IPv6 域名；游戏为 GMS（Nexon Launcher）。

| 轮次 | 软路由 | 结果 |
| --- | --- | --- |
| 09:50（UDP，`dev-4a57865`） | 仍残留 Nexon 的 `fake-ip-filter` | 入口 `198.18.0.68` → DoH 真实 IPv6；接管 36 次查询（直连 DoH 30、缓存 5、合并 1，失败 0）；游戏登录、进频道，连接全为真实地址，用户自行关闭游戏。`MapleLegends.exe` 连私服 `ml.netcat.be` 得到 Fake-IP，触发了本不该有的反作弊告警（已修） |
| 10:17（TCP，`dev-4a57865`） | 已移除全部 Nexon 过滤规则；未加速时检测显示 4 个游戏域名全是 Fake-IP | 入口 `198.18.27.186` → DoH 真实 IPv6；接管 24 次查询（直连 DoH 23、缓存 1，失败 0）；登录服 `login-mscw`、反作弊 `x-csauth`、`us-sso`、`ccu-edge` 和频道服务器均为真实地址，无 Fake-IP 记录，无强退；停止加速后本机 DNS 立即恢复为软路由的 Fake-IP |
| 11:27（TCP，`dev-84f7969`） | 关闭 Clash，普通网络 | 路由器 DNS 对只有 IPv6 的入口域名回 no such host，自动改用 DoH 得到真实 IPv6，到中转 155 ms；接管 112 次查询（直连 DoH 100、缓存 5、合并 7，失败 0）；加速 31 分钟，登录后换频道约 10 次，游戏一直在线，到导出诊断包时仍在运行；没有误报 |

未覆盖：IPv4 域名入口、软路由 DNS 劫持、强杀进程后的恢复、Fake-IP 下的 Discord 语音（UDP）、本机 Clash TUN 模式。

附带收获：v1.2.1 入口只用系统 DNS，在第三轮的网络里这条 IPv6 线路的入口会解析失败；现在系统 DNS 失败时改用 DoH，同样能连上。
