# AkastrAgent 性能审计与提速分析（临时文档）

> **临时评审文档**：用于交由 Claude 交叉核对与评估优化方案；评审完成后请删除此文件，不作为仓库常驻文档保留。
> 审查基准：`AkastrAgent` 当前 `main` 分支源码（只读代码审计，未运行压测）。

---

## 0. 核心结论

AkastrAgent 是单 Go 进程守护程序，主要职责是受控执行、本机观测与状态收敛，大部分运行时间受限于外部网络 RTT、3x-ui 面板响应、第三方脚本和业务定时周期，因此**不存在“整体一键提速 100 倍”的方案**。

但从内部代码实现看，存在 **7 处高杠杆性能瓶颈**（集中在高频连接账本、磁盘 fsync、反复 `fork+exec` 外部进程、重复全扫 `/proc`、人为固定等待与重复 JSON 解析）。针对具体子系统优化，**单项可实现 10x～100x+ 提速**，同时显著降低低配 VPS（2 核 2 GB、`GOMEMLIMIT=256MiB`）上的 CPU、内存峰值与磁盘 IOPS 消耗，并把后台配置下发与新连接限速的生效延迟从秒级降到几十毫秒级。

下文按**工程性价比与复杂度**分为三档，并列出明确的正确性/安全边界和不可提速边界，供交叉评估。

---

## 1. 第一梯队：改动清晰、风险低、性价比最高（10x～100x）

这类改动不引入新外部依赖、不破坏跨仓库协议与 `AGENTS.md` 的简单可维护原则，适合优先落地。

### 1.1 连接账本与 `sockdiag`：过滤无关出站连接 + 复用 netlink + 按用户建索引（高频 CPU & 内存降 10x～50x）

- **涉及文件**：
  - `internal/xray/ledger/ledger.go:56,61,256-312,512-523,534-550,563-574`
  - `internal/sockdiag/sockdiag.go:44-64,69-107,109-154`
- **现状问题**：
  1. **记录并缓存全机所有出站连接**：`ledger` 只会按 Xray 入站端口（`accesslog.Conn{Port, Remote}`）绑定客户连接，但 `sockdiag.TCP()` 不带端口过滤，每 500ms 把全机所有活跃 TCP 连接（包括 Xray 连往上游/目标网站的大量出站连接）全量拉取。更严重的是 `sockdiag.Closed` 会收到全机所有 TCP 销毁通知，`ledger.close()`（L292-312）对未见过的连接一律调用 `l.add(c)` 塞进 `l.sockets` 和 `l.byConn`，并保留 `keepClosed = 30s`（L61）。在活跃代理节点上（例如每秒 200 条短出站连接），内存里会常驻数千上万条永远不会绑定到任何用户的废弃出站 socket。
  2. **每 500ms 重复全表扫描**：`take()`（L256、L279、L513）每 500ms 对 `l.sockets` 做 3 轮全表遍历；`ratelimit` 每 500ms 调用 `Flows()`（L534-550）持锁再全表扫一遍 `l.sockets` 和最多 65,536 条 `l.claims`；`Connections()`（L563-574）同样全表扫 `l.sockets`。
  3. **`sockdiag.TCP()` 每次重建 socket + 高频堆分配**：每 500ms 重新 `Socket` → `Bind` → `SetsockoptTimeval` → `Close`（L44-64）；`dumpFamily`（L109-154）对 IPv4/IPv6 每次各分配 64 KiB 缓冲（每秒 256 KiB 纯临时堆分配），并调用 `syscall.ParseNetlinkMessage` 逐消息切片分配。
- **优化方向**：
  1. 将 `accesslog` 已知的 Xray 入站端口集合同步给 `ledger`/`sockdiag`：在 `sockdiag.TCP()` 中用 `INET_DIAG_REQ_BYTECODE`（内核态按 `s_port` 过滤）或在解析/接收阶段立即丢弃非入站端口的连接（`Closed` 通知同样过滤）。*注意边界：当 3x-ui 动态新增入站时需随 `inbounds` 刷新过滤端口集合，未知时回退不过滤。*
  2. 复用持久 netlink dump fd 与接收缓冲，像 `firewall/conntrack.go:131` 一样原地遍历 netlink 消息（零切片分配）。
  3. 仅对已绑定 socket 维护 `byEmail` 索引，并将 UDP flow 与 TCP waiting claim 分开存放，使 `Flows()` / `Connections()` 从 `O(全机连接数 + 全量 claims)` 降为 `O(目标用户活跃连接数)`。

### 1.2 连接记录磁盘队列：消除正常在线时“每 10 秒 6 次 fsync”的空转压缩（磁盘 I/O 降 3x～6x）

- **涉及文件**：
  - `internal/modules/connectionrecords/spool.go:187-219,261-282,307-316,381,387-408`
  - `internal/modules/connectionrecords/module.go:402-413`
  - `internal/state/json_file.go:51-95`
- **现状问题**：
  1. **每 10 秒必触发一次压缩 + 6 次 `fsync()`**：`compactable()`（`spool.go:381`）定义为 `s.saved.Head > s.queued()`。正常在线时，上一批刚发完并收到 `report.ack` 后，`Head == size` 且 `queued() == 0`，导致**几乎每次 `flush()` 都触发 `s.compact()`**。单次正常步进实际执行：
     - `compact()`（`n == 0`）：`Truncate(0)` → `file.Sync()`（#1）→ `s.save()`（`CreateTemp` + `temp.Sync()` #2 + `Rename` + `dir.Sync()` #3）
     - `append()`：`Statfs` + `WriteAt` + `file.Sync()`（#4）
     - `write()` 末尾更新 `LastLineAt`：再次 `s.save()`（`temp.Sync()` #5 + `dir.Sync()` #6）
     满 1000 条提前唤醒时，高并发节点甚至会每秒刷盘 6 次。
  2. **三遍冗余 JSON 扫描**：自己刚 `json.NewEncoder` 写出的行，在 `spool.read()`（L310）用 `json.Valid` 逐字节重验一次，`json.Marshal(batch)` 再扫一遍 `json.RawMessage`，`protocol.Encode` 封装 `Envelope` 时扫第三遍。
  3. **停等发送限制跨洋吞吐**：同时只允许 1 批（最多 1000 条）在途，且未满 1000 条的批次被 ack 后不会立即唤醒发送新积压（`module.go:409`）。
- **优化方向**：
  1. **给 `compactable()` 增加最小废弃空间阈值**（例如 `s.saved.Head >= 1<<20` 或 `4<<20`，除非 `!s.fits(need)` 强制腾空间）。*安全核对：不可为了省一次 save 而跳过 `n == 0` 压缩后、`append` 前把 `Head = 0` 落盘，否则新写入越过旧 `Head` 后崩溃恢复会误跳过新记录；提高压缩阈值既完全保留原崩溃安全证明，又直接消除 99% 的日常压缩和一半 `state.json` 重写。*
  2. 减少同一批 JSON 的重复验证/转义开销；评估离线积压追赶时引入小窗口流水线发送。

### 1.3 防火墙模块：合并 10 次 `nft` 调用、监听端口改走 netlink、一次 dump 清全部旧转发（提速 5x～100x）

- **涉及文件**：
  - `internal/modules/firewall/status.go:99-193,289-317,357-384`
  - `internal/modules/firewall/host.go:145-219`
  - `internal/modules/firewall/firewall.go:183-212,374-385,565-601`
  - `internal/modules/firewall/conntrack.go:72-104,171-205`
- **现状问题**：
  1. **每分钟状态上报连起 10 次 `nft` 进程**：`status.read()`（`status.go:99-193`）依次调用 `tables()`（#1）、`installed()`（内部重复调用 `tables()` #2 + `list chains inet` #3 + `list chain nat_prerouting` #4）、`readHits()`（对 6 个 hit set 循环逐个执行 `nft -j -n list set` #5～#10）。
  2. **高连接数下读 `/proc/net/tcp*` 极重**：`readSockets()`（`status.go:289-317`）每分钟整文件读取 `/proc/net/{tcp,tcp6,udp,udp6}` 只为过滤出 `0A`（LISTEN）和 `07`（UDP UNCONN）；节点有上万条 ESTABLISHED 连接时内核格式化和 Go 按行切分浪费严重。同时 `sshPorts()`（L357-384）每分钟遍历整个 `/proc` 读每个进程的 `comm`。
  3. **5 分钟无变化巡检仍连起 7 次 `nft` 并重写全部集合**：`apply()`（`firewall.go:183-212`）调用 `installed()`（3 次 `nft`）+ `load(syncForwarding)`（2 次）+ `load(syncMembers)`（2 次），且 `load()`（`host.go:210-219`）每次都先 `nft -c -f -` 预演再 `nft -f -` 真正加载（nftables 本身是原子事务，`-c` 多花一倍进程开销），也不对比成员是否真的变化。
  4. **旧转发 conntrack 清理 $O(K \times N)$ + 大量 map 分配**：`forgetConnections()`（`firewall.go:374-385`）对**每个** stale forward 单独调一次 `forget()`（`conntrack.go:72-104`），每次打开新 netlink socket 把全机几十万条 IPv4 conntrack 表全量 dump 一遍；且 `parseTracked()`（L184-205）对每条 conntrack 记录分配 **6 个 `map[uint16][]byte`**。
  5. **多域名串行解析且全程持大锁**：`refresh()` / `resolveMissing()`（`firewall.go:565-601`）持有 `f.mu` 串行 DNS 查询（单域名超时 5s），阻塞 `firewall.status` 与 `Apply`。
- **优化方向**：
  1. `installed()` 直接单次 `nft -j list chain inet akastr_firewall nat_prerouting`；`status.read()` 合并为 `list tables` + 单次 `nft -j -n list table inet akastr_firewall`（从 10 次 exec 降为 1～2 次）。
  2. `load()` 去掉冗余 `-c` dry-run；缓存上次成功应用的 `forwarding` 与 `members` 渲染脚本，无变化时跳过 `nft` 加载。
  3. 监听端口改用 `sockdiag` netlink 仅请求 `TCP_LISTEN`（`1<<10`）和 UDP `TCP_CLOSE`（高连接数下快 **100x+**）。
  4. `forgetConnections` 改为单次 conntrack dump 匹配全部 stale targets，且 `parseTracked` 改为零 map 线性扫描 nlattr（多转发变更快 **20x～100x**，内存分配降 99%）。
  5. DNS 解析移出 `f.mu` 并发执行（限并发数），拿结果后再加锁更新状态。

### 1.4 配置下发收敛延迟 + 共享 Xray PID 缓存 + 消除空转拷贝（响应快 20x～40x）

- **涉及文件**：
  - `internal/desired/engine.go:22,189-199`
  - `internal/xray/process/process.go:27-57`
  - `internal/modules/xui/apply.go:218-241,302-306,341-384`
  - `internal/modules/xui/snapshot.go:34-40,107`
  - `internal/modules/metrics/read.go:131-155,377-434`
- **现状问题**：
  1. **`desired` 硬等 2 秒**：`settleDelay = 2s`（`engine.go:22`），每次后台下发变更即使只有 1 个 key 或 `state.keys` 已明确到达，也要固定干等 2 秒。
  2. **四处独立全扫 `/proc` 找 Xray**：`process.Find("/proc")`（`process.go:27-57`）对全机所有 PID 执行 `os.Readlink(exe)`；`xui/snapshot.go:34-40` 每分钟为查永不变的环境变量 `XRAY_BUF_SPLICE` 扫一次全 `/proc`；`routing.restart()` 每 500ms 扫一次。
  3. **`xui/apply.go` 不必要开销**：`plan()`（L341-356）对未变化的客户也无条件 `clone(current)` 并使用 `reflect.DeepEqual`；`targetHas`（L303、L361-368）为 $O(N^2)$ 线性查找；`reset()`（L218-241）在循环里每重置 1 个客户就调用一次 `state.setReset()` 触发 2 次 fsync。
  4. **`metrics` 重复读取静态系统信息**：每分钟重读 `/proc/cpuinfo`（全文扫描）、`/etc/os-release`、`boot_id`、`osrelease`、`uname()`、`cpu/online`，且 `memory()`（L131-155）把 `/proc/meminfo` 全量 50+ 行塞进 map 只为取 4 个字段。
- **优化方向**：
  1. `desired.Engine` 在收到 `Keys()`（或单 key 模块 `Put()`）后采用极短防抖（如 50ms），或仅对首批同步保留短 settle，将后台操作体感延迟从 2s 降至 ~50ms（**快 20x～40x**）。
  2. 为 `process.Find` 增加轻量 PID 缓存：先校验上次 PID 的 `exe`/`cmdline` 是否仍是同一 Xray 进程（1～2 次 syscall），失效再回退扫全 `/proc`（**快 50x～100x**）；`xui.spliced()` 按 PID 缓存结果。
  3. `xui.plan()` 用 map 替代 `targetHas`、先检测差异再 `clone`、用类型特化比较替代 `reflect.DeepEqual`；批量 `reset()` 后统一或分批落盘（注意权衡中途崩溃重复 reset 一次的语义，注释 L228 已明确接受该语义）。
  4. `metrics` 启动时缓存不变的系统元数据，`memory()` 读齐 4 个字段即提前退出（零 map 分配）。

### 1.5 Xray 访问日志：消除空转 syscall + 快速时间解析 + 事件通知（解析快 10x～15x，感知快 100x）

- **涉及文件**：
  - `internal/xray/accesslog/accesslog.go:33`
  - `internal/xray/accesslog/follow.go:52-82,212-219`
  - `internal/xray/accesslog/parse.go:39-79`
- **现状问题**：
  1. **空闲时每 250ms 实际做 4 次 syscall + 1 次堆分配**：尽管注释写 `"a read with nothing new costs one stat"`，但 `follow.go:52-82` 每次都执行 `os.Stat(f.path)` + `f.unchanged()`（`make([]byte, 64)` + `ReadAt`）+ `os.Stat(f.copy)` + `f.read()`（`ReadAt` 返回 EOF）。
  2. **逐行解析分配多且时间解析慢**：`parse.go:73` 对每行调用 `time.ParseInLocation(stampLayout, string(stamp), time.Local)`，且每行存在 7～10 次 `[]byte ↔ string` 堆分配。
- **优化方向**：
  1. 当 `info.Size() == f.off` 且 `info.ModTime()` 未变时，跳过 `ReadAt` 与 `copy` stat（仅保留低频校验防同秒覆写）；可选接入 Linux `inotify`（配合低频兜底 stat），将新行感知延迟从平均 125ms 降到 **< 1ms**。
  2. 对固定格式 `YYYY/MM/DD HH:MM:SS.ffffff` 手写定长字节解析（跳过 `time.ParseInLocation`），并复用例行常量字节分隔符减少临时 `string` 转换，单行解析吞吐可提升 **10x～15x**。

---

## 2. 第二梯队：真·50x～200x 提速，但会明显抬升复杂度（需权衡）

以下三项理论提速幅度最大，但涉及 `AGENTS.md` 中“少依赖、简单易维护”或既有 ADR 约定，建议评估实际节点瓶颈后再决定是否做深度重构，或先采用折中方案。

### 2.1 限速模块 `ratelimit`：消除每 500ms 轮询空转 + 批量化 / 改走 rtnetlink（单次下发快 50x～200x，生效快 20x～50x）

- **涉及文件**：
  - `internal/modules/ratelimit/ratelimit.go:38,152-225`
  - `internal/modules/ratelimit/rules.go:42-78,103-207`
  - `internal/modules/ratelimit/host.go:33-46,53-114`
- **现状问题**：
  1. **高频空转计算**：`syncInterval = 500ms`，每次不管连接是否变化都重读 `/proc/net/route` 和 `/proc/net/ipv6_route`、扫描全账本、克隆并排序所有 flow，再在 `converge()` 里再对最多 16,384 条规则排一次序。
  2. **逐条 `exec tc`**：`converge()` 开头对 `r.orphans`（`rules.go:104-108`）逐条循环启动 `tc actions del` 子进程；`cleanup()`（`host.go:53-114`）对宿主机**每一个网卡**（含 Docker/veth/lo）逐个启动 `tc qdisc show`，并对每个废弃 police action 逐个 `tc actions del`。
  3. **多级轮询叠加导致限速滞后**：`accesslog(250ms) + ledger(500ms) + ratelimit(500ms)` 导致新连接最慢 1.25 秒后才被限住。
  4. **每次规则变化都 `fork+exec /usr/sbin/tc -batch -`**（3～10ms/次）。
- **两档方案**：
  - **低复杂度折中（推荐先做，快 5x～20x）**：`ledger` 新增变更版本号/事件通道唤醒 `ratelimit`（无变化直接跳过轮询），将 `orphans` 删除并入 `tc -batch`，`cleanup()` 优先用 `tc -j qdisc show` 一次性列出全机所有 qdisc 只清理挂了 `clsact` 的网卡。
  - **彻底重构（快 50x～200x）**：直接用 Go 发 Linux rtnetlink 消息操作 `clsact` / `flower` / `police`（类似 `sockdiag` 与 `conntrack`），单次变更从 3～10ms 降至 <0.1ms。代价是 rtnetlink `flower`/`police` 属性编码复杂度明显高于 `sockdiag`。

### 2.2 路由热更新 `routing`：跳过无变化重刷 / 直连 Xray gRPC API（单次快 50x～100x）

- **涉及文件**：
  - `internal/modules/routing/routing.go:219-312,316-337`
  - `internal/modules/routing/xray.go:105-167`
- **现状问题**：
  - 每次 `Apply()`（含每 5 分钟无变化巡检）都会执行 `xray api lso` 和 `xray api adrules stdin:`（`routing.go:218` 注释写明每次必整表替换）。每次调用都要启动一个 30MB+ 的完整 Xray Go 进程，低配机耗时数百毫秒且产生数十 MB 瞬时内存峰值。
  - `restart()` 等待新 Xray 就绪时每 500ms 全扫 `/proc` 并启动一次 `xray api lsrules`。
- **两档方案**：
  - **低复杂度折中（推荐先做）**：记录上次成功应用时的 `(xray_pid, target_digest)`，结合 `lsrules` 或直接跳过同 PID 同目标的无变化 `adrules` 重建，将每 5 分钟空转开销归零。
  - **彻底重构（快 50x～100x）**：Agent 直接通过本机 loopback HTTP/2 + protobuf（或极简手写 gRPC frame）调用 Xray `HandlerService` / `RoutingService`，省去启动 30MB Xray 进程，单次热更新从数百 ms 降至 1～5ms。需权衡协议随 Xray 版本演进的维护成本。

### 2.3 路由出站健康检测 `routing.Health`：单次临时 Xray 并发探测（快 20x～50x）

- **涉及文件**：
  - `internal/modules/routing/health.go:105-138`
  - `internal/panel/panel.go:34-36,244-251`
- **现状问题**：通过 3x-ui 的 `panel/xray/testOutbound` 逐个串行测所有 `ak-o-` 出站；面板每次测试都要起停一个临时 Xray 进程（最长等 3s 启动 + 2×10s 请求），10～20 个出站串行耗时 30s～数分钟。
- **优化方向 & 权衡**：若改由 Agent 临时启动 1 个共享 Xray 实例（为每个出站绑定独立本地 inbound 或按路由标签分流）并并发探测，10～20 个出站可压缩到 1～3 秒。**注意**：这会偏离 Cloud ADR 0106“复用面板自带出站测试”的设计边界，且需注意 Agent systemd 沙盒权限，属于需先确认方案的高影响改动。

---

## 3. 第三梯队：小改动顺手提速（体验与内存优化）

1. **诊断沙盒固定起步耗时砍掉 80%**（`internal/modules/diagnostics/module.go:64,231-239`）：
   - 现状：每次运行前 `timeout 1` 硬等 1 秒确认本地端口被 BPF 拦截，跑完后 `reached(probe)` 又等 100ms 才超时返回，任何短命令起步耗时 >1.2s。
   - 建议：本机回环放行时连接耗时 <1ms，探针超时缩短至 `0.2s` 足够证明拦截生效；脚本运行期间后台 goroutine 监听 `probe.Accept()` 设原子标志，结束后直接读标志（省掉 100ms 等待）。短命令整体快 **~5x**。
2. **消除同一份 JSON 被反序列化 2～6 遍**（`internal/protocol/protocol.go:149-175`、`internal/modules/firewall/target.go:117-189`、`internal/desired/engine.go:91,244`）：
   - 现状：`DecodeStrict` 先 `Unmarshal` 成 `map[string]json.RawMessage` 再用 `NewDecoder` 重解一遍；`firewall.decodeTarget` 额外对嵌套对象逐个重解；且 `desired.Put()` 调 `Validate()` 解完就扔，随后 `Apply()` 又把同一份 `json.RawMessage` 重解一遍。
   - 建议：在 `desired` 层缓存 `Validate` 阶段产出的已解析对象（或让模块自行按原始字节缓存），单遍解析校验，提速 **4x～8x**。
3. **公网 IP 观测异常对冲加速**（`internal/modules/ipwatch/observer.go:71-89`）：
   - 现状：首选 `api.ipify.org` 异常时必须干等满 `sourceTimeout = 10s` 才会切到 Cloudflare。
   - 建议：引入 hedged request（首选 1.5s 无返回即并发发起备用源，取先返回的有效结果），异常切换快 **5x～6x**。
4. **自更新流式校验 + 减少内存峰值**（`internal/update/download.go:103-114`、`internal/update/updater.go:184-189`）：
   - 现状：下载完最大 32MB 二进制后，用 `os.ReadFile` 整块读进内存算 SHA-256，再整块写入 inactive slot（峰值多占 32MB 内存且全盘多写一遍）。
   - 建议：流式读取/边下载边算摘要，校验通过后直接 `os.Rename`（同文件系统）或流式复制到目标 slot，更贴合 `GOMEMLIMIT=256MiB`。

---

## 4. 明确边界：哪些地方不可能快 100 倍

- **物理网络延迟**：跨洋 WSS 往返、换 IP 后等运营商重新拨号、外部 IP 观测站响应。
- **3x-ui 面板与 Xray 自身耗时**：面板写 SQLite、Shadowsocks 2022 改动强制重启 Xray、Xray 启动加载 geo 文件。
- **IPQuality 第三方脚本**：固定 commit 的官方 Bash 脚本（`internal/modules/ipqualityrunner/script/pin.go`）需依次请求几十个外网检测接口，本身耗时数分钟。
- **业务定时周期**：每分钟快照/监控、每 5 分钟版本与健康巡检是控制主控负载和生成时序曲线的业务设计，并非程序性能慢。

---

## 5. 建议的评审与落地顺序（供 Claude 核对）

1. **优先核对与落地**：`1.1 (ledger/sockdiag)` → `1.2 (connectionrecords spool)` → `1.3 (firewall status/conntrack/apply)` → `1.4 (desired settle / PID cache / xui / metrics)` → `1.5 (accesslog)`。
2. **次优先（折中版）**：`2.1 (ratelimit 事件驱动 + batch 清理，暂不上 rtnetlink)`、`2.2 (routing 无变化跳过重刷，暂不上 gRPC)`、`3 (diagnostics / JSON 去重 / ipwatch / update)`。
3. **暂缓或单独立项**：`rtnetlink` 替代 `tc`、直连 Xray gRPC、重写 `routing.Health` 并发探测（均需结合生产实测 pprof 数据与维护成本决定，不建议盲目提前复杂度升级）。

---

## 6. Claude 交叉核对结论（2026-12-07，待 agy 复核、主人决定）

**结论：各项均不采纳。** 代码层面的描述大部分属实，但生产实测显示 Agent 不是任何节点的 CPU、内存或可感知延迟瓶颈；文中“10x～100x”是单个函数内部的倍数，换算到整机资源和用户体感接近于零，而多数改动落在连接记录、防火墙、诊断沙盒这类出错代价高的位置。

### 6.1 核对方法

- 逐条对照 `main` 源码（c8b627f）。
- 生产实测：Cloud `node_metric_minutes` 近 7 天全部 19 台节点的汇总；最忙节点经 `diagnostics` 只读采样进程内存与 CPU。

### 6.2 生产实测

- 19 台节点 7 天平均 CPU 0.6%～15.5%，p99 最高 46%；除 1 台外 TCP 连接峰值均低于 3000。
- 最忙节点（单核、2 GB、TCP 峰值 7352）：Agent RSS 35 MiB（峰值 39 MiB），进程启动以来平均 CPU 1.9%；Xray 1163 MiB（峰值 1298 MiB）；x-ui 58 MiB。
- 该节点内存紧张来自 Xray（amd64 上默认每请求 512 KB 缓冲，且 Go 回收的内存不立即归还系统），与 Agent 无关；已加 swap 兜底，未改 Xray 配置。

### 6.3 逐条结论

| 条目 | 核对 | 结论与理由 |
|---|---|---|
| 1.1 账本 / sockdiag | 属实：全机 TCP（含 Xray 出站）都进账本，已关闭的保留 30 s | 不做。最忙节点 Agent 仅 35 MiB、1.9% CPU；按入站端口过滤要让账本依赖入站列表并处理其变化，复杂度换不来可见收益。某节点实测 Agent 资源异常时再议。 |
| 1.2 连接记录队列 | 属实：队列全部确认后每步都压缩，约 6 次 fsync / 10 s | 不做。每 10 s 几次小文件 fsync 对节点无感；该队列是投诉查询依赖的连接记录，不为此改动崩溃安全的写入顺序。 |
| 1.3 防火墙 | 属实：状态每分钟约 10 次 `nft`，巡检约 7 次 | 不做。每分钟几十毫秒；去掉 `-c` 预检、加“无变化跳过”是在防火墙上换几乎为零的收益；conntrack 清理只在转发变更时运行，且“几十万条”与生产规模不符；DNS 持锁只推迟状态上报，无后果。 |
| 1.4 settle / PID / xui / metrics | settle 2 s 属实，是有意设计（`engine.go`：Cloud 成批下发，攒齐再应用，避免对 3x-ui 与 Xray 连改两次） | 不做，除非主人反映后台保存后节点生效慢。`/proc` 扫描在百余进程的节点上耗时不到毫秒，PID 缓存反而要处理 PID 复用；xui 与 metrics 的数据量为单节点客户数级别，无感。 |
| 1.5 访问日志 | 属实；另 `accesslog.go:33` 注释“a read with nothing new costs one stat”与实现不符 | 不做优化；注释待下次改到该文件时顺带改正。 |
| 2.1 限速 | 属实：新连接最迟约 1 s 后被限速 | 不做。手动限速晚 1 s 无后果；用 rtnetlink 编码 flower/police 复杂度高。 |
| 2.2 路由 | 属实：每次 Apply 整表替换，是有意设计（`routing.go`：每轮全做一遍），用于纠正漂移 | 不做。跳过会失去纠偏；直连 gRPC 绑定 Xray 内部协议，每次升级 Xray 都要回归。 |
| 2.3 出站健康 | 属实 | 不做。后台检测无人等待；偏离 Cloud ADR 0106。 |
| 3.1 诊断沙盒 | 属实：起步约 1.1 s | **不应做。** 这 1 s 是沙盒的安全前置检查：探针在 1 s 内连上本机端口才拒绝运行。缩到 0.2 s 后，节点繁忙时“没拦住但连得慢”会被当成“已拦住”，脚本在本机端口未隔离时先运行，事后 `reached()` 只能扣下输出，撤不回已发生的访问。 |
| 3.2 JSON 重复解析 | 属实 | 不做。目标 JSON 小且下发不频繁。 |
| 3.3 ipwatch 对冲请求 | 属实 | 不做。只在首选源故障时晚 10 s 得到 IP，无后果。 |
| 3.4 更新流式校验 | 属实 | 不做。更新数周一次，短时多占一个程序大小的内存可接受；先校验再写入同一份字节也更简单。 |

### 6.4 事实更正

- `GOMEMLIMIT=256MiB` 只设在开发机脚本 `scripts/build-release.sh`、`scripts/verify-go.sh` 中，不是节点上 Agent 的运行限制。
- “全机几十万条 conntrack”与生产规模不符：最忙节点 TCP 峰值 7352 条。
- 文首“新连接限速生效从秒级降到几十毫秒级”“后台下发快 20x～40x”在业务上没有可感知的意义：限速晚 1 s 无后果；下发全程还包括跨洋往返和 3x-ui 调用，2 s settle 是有意设计。

### 6.5 请复核者回答

- 如认为某项在生产上有实际后果，请给出实测数据或可复现场景（哪台节点、哪个操作、慢多少或多占多少）；仅凭代码推断的，按 `AGENTS.md`“说不清后果就不加”处理。
