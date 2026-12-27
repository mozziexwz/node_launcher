# 对 ProxyBridge 的补丁

`scripts/prepare-core-src.ps1`（由 `scripts/build-core.ps1` 调用）按下面的步骤处理 ProxyBridge 源码，子模块本身始终保持上游原样：

1. 把 `third_party/ProxyBridge/Windows/src` 复制到 `.cache/core-src`；
2. 把换行统一成 LF，这样补丁的应用结果与 `core.autocrlf` 设置无关；
3. 在仓库根目录用 `git apply --directory=.cache/core-src` 按文件名顺序应用补丁；
4. 用反向检查确认每个补丁确实生效。

补丁文件按 LF 换行生成。当前基线为上游 [v4.4.0_Windows](https://github.com/InterceptSuite/ProxyBridge/releases/tag/v4.4.0_Windows)，固定在 `3e611b87a0aee2fcee79966b5c498d7b7c83fcc0`。

## 4.4.0 Windows 适配与验证

- 加载 DLL 时检查新版 GetFlows 导出。AddRule 和 EditRule 的最后一个参数控制每条规则的回环代理，启动器均传 FALSE。P4 只为指定的本机 TCP 代理端口放行。
- P1 在启动监听前验证防火墙规则。P5 沿用新版连接跟踪的 PID 和规则 ID。P6 在 UDP 流匹配前处理域名名单，把还原的应答写入域名缓存。
- P7 和 P8 迁移至 pb_udp.c。IPv4 绑定成功且关联线程启动后才报告就绪，关联由每个 UDP 套接字单独建立。端口独占设置失败与绑定失败均保留 Winsock 错误码。
- 已在 Windows x64 验证 6 份补丁完整逆序还原、重新应用、MSVC 编译和 UDP 端口冲突后连续 3 次重启。管理员隔离测试使用本机 Mieru 对端和模拟 DNS 上游，经真实 WinDivert 验证两种节点传输下的双 UDP 套接字、指定 TCP 端口、IPv4 和 IPv6 DNS 接管及回包还原，并确认代理对端收到了域名。
- 这次未在真实游戏、第三方重注入驱动或 Clash 软路由环境验证。下表中旧版实测记录仅适用于所列版本。

### v1.3.5 分流、监听与停止

在启动器自身 6 份补丁之后移植 GAMEBOOST v0.0.8 的 0009 至 0015。保留 P6 在 UDP 快速路径前接管游戏域名的顺序。未引入全局模式或严格策略。原 DLL 的 24 个导出序号不变，新增的可选接口 `ProxyBridge_GetRelayStatus` 使用序号 25，低四位分别对应 TCP4、TCP6、UDP4、UDP6。它只报告本地监听状态，节点可达性仍需单独探测。

- 先运行 `scripts/build-core.ps1`，再运行 `scripts/test-udp-relay.ps1`。后者通过回环监听检查双栈占用与重启，同时检查归属缓存、目标切换、路径匹配、会话计数和停止时取消握手，不启动驱动。
- 管理员隔离验收需分别选用 TCP 和 UDP 节点传输，以同一 UDP 套接字从代理目标切换到直连，再换目标端口，核对来源和迟到回包。确认系统代理接管、游戏 DNS 接管、Fake-IP 缓存与域名还原均正常。
- 未能识别进程时仍按原策略直连。不同进程同时共享同族同一 UDP 端口时，归属仍有歧义。会话计数按事件次数统计，不能据此推算连接数。

### UDP 首个套接字回归

启动后立即发包时，共享关联可能已创建而独立关联还在握手。此时首个套接字会一直使用共享关联，只能接收最后一个目标的回复。中继现在利用原有最多 2 秒的缓冲时间等待首个独立关联，启动接口仍只等待本地就绪。超时、代理握手失败或独立关联不足时保留原有降级行为。

回归时分别选择 TCP 和 UDP 节点传输。启动后立即用同一未连接的 UDP 套接字访问多个端点，检查公网映射，再用从未联系过的端点异步回包。首个和下一个套接字都需验证。在测试程序允许对应来源入站的条件下，两次均收到跨端口和跨地址回包。Windows 防火墙仍会独立过滤应用入站流量，不能据此推断所有游戏的 NAT 类型。

## 补丁清单

| 编号 | 文件 | 内容 | 状态 |
|---|---|---|---|
| P1 | `0001-firewall-rule-name.patch` | 使用 `MSBOOST relay <哈希>` 作为防火墙入站放行规则名。`ProxyBridge_Start` 在启动 TCP 和 UDP 中继前只检查和替换当前 EXE 的同名入站规则。放行规则须启用、覆盖所有配置文件和协议，且不能限制地址、端口、接口或服务。`MpsSvc` 已停止或未安装时跳过配置 | 已在 Public 网络验证冷启动的规则写入、DLL 直启和真实 TCP 中继握手 |
| P2 | — | 没有 UDP 规则时不截获 UDP | 由性能数据决定 |
| P3 | — | 导出中继端口的占用状态，或允许自定义端口 | 按需 |
| P4 | `0002-localhost-proxy-ports.patch` | 新增 `ProxyBridge_SetLocalhostProxyPorts`：列出的本机 TCP 端口不再一律直连，可以按规则代理。启动器把 Windows 系统代理（v2rayN、Clash 等）的端口传进来，游戏发往系统代理的连接就会转到启动器自己处理，而不是交给那些软件。UDP 和其他本机端口不受影响 | 已生效（v1.0.1） |
| P5 | `0003-impostor-bridge.patch` | 兼容会转发数据包的网络驱动（新文件 `pb_bridge.c`）。主句柄的过滤条件会跳过其他驱动注入的包（impostor），有的电脑上已建立连接的包都会被转发，转交因此失败。桥在主句柄下方（优先级 122）收取外发的 impostor TCP、UDP 包，从主句柄上方（124）重新注入，主句柄就照常按规则处理。同一个包如果带着更低的 TTL 又被收回来，桥自动关闭。另记转交过程的计数，停止时写两行汇总（`Hand-off summary`、`Bridge summary`）。转交的数据包计数只统计 IPv4，中转接收的统计包括 IPv6 | v1.1.1。测试版 dev-a634de4 已在出问题的电脑上验证（2026-10-25） |
| P6 | `0004-dns-intercept.patch` | 游戏域名透明 DNS 接管（新文件 `pb_dns_intercept.c`）。新增 `ProxyBridge_SetDNSIntercept(port4, port6, domains)`：外发 UDP/53 查询的域名命中启动器给的名单（`*.nexon.com` 等）时，改送启动器本地 DNS 服务（改端口、互换地址后按入站注入，回环保持出站），其回包再改回由原 DNS 服务器发出，并顺手记入 DNS 嗅探缓存，`SendDomainToProxy` 照常生效。IPv6 的拦截放在链路本地放行之前（路由器 DNS 常是 `fe80::1`），只跳过组播。启动器自己的兜底转发按实时 PID 放行（绕过 PID 缓存）；会话按（地址族、客户端端口、DNS ID）记录，15 秒过期；外部直接发往本地 DNS 端口的包在过滤条件里截下并丢弃，`FILTER_BUFFER_SIZE` 扩到 2048。另外：截获开始后若启用了拦截或 `send_domain_to_proxy` 就刷新一次 Windows DNS 缓存；嗅探到的 Fake-IP（`198.18.0.0/15`、`fc00::/7`）映射保留 24 小时。停止时写一行 `DNS intercept summary` | 2026-12-07 Clash 软路由 Fake-IP 实机通过（GMS 登录进频道，见 Fake-IP 整改计划第 9 节） |
| P7 | `0005-relay-startup.patch` | 打开 WinDivert 前等待 IPv4 TCP 监听成功和已启用的 IPv4 UDP 中继绑定成功。失败时清理线程并返回 FALSE，启动器通过 `ProxyBridge_GetRelayStartError` 读取端口和 Windows 错误码。IPv6 仍为可选，启动不等待远端 UDP ASSOCIATE。 | 已生效（v1.3.2） |
| P8 | `0006-exclusive-udp-relay.patch` | UDP 中继独占绑定 IPv4 和 IPv6 端口，防止共享绑定成功后数据包被其他进程接收。IPv4 失败沿用 P7 的启动回滚，IPv6 仍为可选。 | v1.3.3，Windows 回环测试通过 |
| P9 | `0007-udp-destination-recheck.patch` | UDP 目标变化时重查分流并保留代理迟到回包 | v1.3.5 |
| P10 | `0008-tcp-unknown-owner.patch` | TCP 未知 PID 的直连决定不写缓存 | v1.3.5 |
| P11 | `0009-udp-socket-owner.patch` | 按地址族和端口跟踪 UDP 归属，换进程时淘汰旧决定，不借用 TCP 归属 | v1.3.5 |
| P12 | `0010-process-image-path.patch` | 扩展进程路径缓冲区，保留进程名回退 | v1.3.5 |
| P13 | `0011-relay-readiness.patch` | 按协议报告中继状态，阻断需要故障 IPv6 中继的代理流量 | v1.3.5 |
| P14 | `0012-session-counters.patch` | 停止时汇总未知 PID、路径读取失败、IPv6 阻断和代理回退次数 | v1.3.5 |
| P15 | `0013-cancel-pending-handshakes.patch` | 中继握手等待响应时检查停止标志，独立代理测试仍使用原超时 | v1.3.5 |

规则名的哈希算法未改动。`internal/redirector.FirewallRuleNames` 能同时算出自编核心和官方核心的规则名。清理时仅删除名称与程序路径哈希匹配的入站放行规则。自编核心包括旧目录，官方核心只检查当前程序的规则名。

在 Windows 上依次运行 `./scripts/build-core.ps1` 和 `./scripts/test-udp-relay.ps1` 可验证 P8。测试使用 MSVC 编译的中继和本机回环地址，需要 UDP 34011 空闲。先模拟已有套接字允许端口复用，再验证中继独占端口和连续三次重启。测试不启动 WinDivert，不添加防火墙规则。
