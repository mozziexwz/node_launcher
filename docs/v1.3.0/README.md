# v1.3.0：Clash 软路由 Fake-IP 兼容

## 1. 为什么做

家里用 Clash / Mihomo / OpenClash 软路由并开启 Fake-IP 时，有两个问题：

1. 入口是域名的节点配置被解析成 `198.18.x.x`，入口测速测的是到软路由的延迟，核心也连向假地址。
2. 游戏拿到官服域名的 Fake-IP，Nexon 反作弊看到后会强制关闭游戏。

以前只能让用户在软路由里加 `fake-ip-filter`。完整方案、实施时的调整和三轮真机测试见 [Clash 软路由 Fake-IP 整改计划](../MSBOOST-Clash软路由FakeIP整改计划.md)，本文只做摘要。

## 2. 改了什么

- **入口域名**（`internal/dnsx`）：核心和网络检测都经 `dnsx.Entrance` 解析。本机 DNS 返回 Fake-IP（`198.18.0.0/15`、`fc00::/7`）、CGNAT 地址或解析失败时，改用 DoH：阿里 DNS → doh.pub → Cloudflare，按 800 ms 阶梯启动，IPv6 服务器用证书域名加固定拨号地址。DoH 也失败时回退系统结果并在检测里提示。
- **游戏域名：ProxyBridge 补丁 P6**（`third_party/patches/0004-dns-intercept.patch`）：加速期间，外发 UDP/53 查询的域名命中 16 个官服域名时，改送启动器的本地 DNS 服务，回包再改回由原 DNS 服务器发出，并记入 DNS 嗅探缓存。IPv6 在链路本地放行之前拦截，只跳过组播。细节见 `third_party/patches/PATCHES.md`。
- **本地 DNS 服务**（`internal/dnsx/server.go`）：依次尝试直连 DoH、经节点隧道的 DoH（Cloudflare、Google）、原 DNS 服务器，都失败才回 SERVFAIL。结果缓存并扣减 TTL，同一查询并发时只问一次上游，答复遵守客户端的 EDNS0 大小，名单外的域名回 REFUSED。加速开始后和停止后各刷新一次 Windows DNS 缓存。旧 DLL 没有 P6 时记日志、照常加速。
- **检测与诊断**：网络检测标出 Fake-IP，并按状态给建议（未加速、已接管但仍是 Fake-IP、分流核心不支持）；首页也会提示。诊断日志只标记官服进程（`profiles.IsOfficialProcess`）连到 Fake-IP 的连接，私服客户端和 Discord / Steam 加速项不告警；启动器自己的隧道 DoH 不计入游戏连接。
- **使用指南**：新增“家里用 Clash / OpenClash 软路由？”一节和一条常见问题。

## 3. 没有改的

- **接管范围**：只接管 16 个官服域名，私服、加速项和其他软件的 DNS 照常交给软路由。
- **只拦 UDP/53**：本机开启 Windows 加密 DNS（DoH）或查询改走 TCP/53 时不会被接管；官服答复很小，正常不会触发 TCP 重查。
- **游戏流量的走向**：和 v1.2.1 一样经节点，`SendDomainToProxy` 照常把域名交给节点解析。

## 4. 测试

| 测试 | 结果 |
|---|---|
| `go vet ./...`、`go test ./...`（`internal/dnsx` 另跑 `-race`）、前端 `tsc --noEmit` | 通过 |
| `prepare-core-src.ps1` 应用 0001–0004 并反向检查；CI 中 MSVC 编译 DLL | 通过，无警告 |
| 真机：Clash Fake-IP，软路由残留 Nexon 过滤规则（`dev-4a57865`） | 入口和游戏连接全是真实地址，接管 36 次查询失败 0 |
| 真机：Clash Fake-IP，已移除全部过滤规则（`dev-4a57865`） | 同上，接管 24 次查询失败 0，没有被反作弊关闭，停止后 DNS 恢复 |
| 真机：关闭 Clash 的普通网络（`dev-84f7969`） | 路由器 DNS 解析不了只有 IPv6 的入口域名，DoH 接手；加速 31 分钟、换频道约 10 次一直在线，接管 112 次查询失败 0 |

**还没测的**：IPv4 域名入口、软路由开启 DNS 劫持、强杀进程后的恢复、Fake-IP 下的 Discord 语音（UDP）、本机 Clash TUN 模式。
