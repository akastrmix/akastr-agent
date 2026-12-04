# 执行报告

> 按 [SPEC.md](SPEC.md) 执行。A 段推送后停下，B 段在 A 段发到测试版之后另开对话执行。执行者不发布、不转正。

## A 段（F4 → F3 → F2）

基准 `e06db3d`，三个提交：

| 项 | 提交 | 改动文件 |
|---|---|---|
| F4 | `9ce1d5c` refactor(ipwatch): the monitor is the reporter itself | ipwatch `module.go`、`monitor.go`、`monitor_test.go`，`app/modules.go`，`transport/connection_test.go` |
| F3 | `70ef1a2` refactor(accesslog): read whether an inbound takes TCP or UDP from the panel's own list | `xray/accesslog/accesslog.go`、`accesslog_test.go`，`xui/snapshot.go`，`app/modules.go`，`docs/ARCHITECTURE.md` |
| F2 | `1254902` refactor(firewall): one way back to no table for Cloud's off, module off and uninstall | firewall `firewall.go`、`leftovers.go`、`firewall_test.go`，`docs/ARCHITECTURE.md` |

不变量：`docs/PROTOCOL.md`、`docs/INSTALLATION.md`、`internal/protocol/testdata/`、节点上持久文件的路径与格式均未改动（`git diff e06db3d --stat` 只含上表文件）。

### F4

按 Spec 做：`Monitor` 直接满足 `module.Reporter`（编译期 `var _ module.Reporter = (*Monitor)(nil)`），`NotifyControlReady` 改名 `ControlReady`，`Reporter.UpdateSafe` 的内容移成 `Monitor.UpdateSafe`，删掉 `Reporter`；`modules.go` 登记 `monitor` 本身。

偏差（不改行为）：

- `reconciling()` 只有 `Reporter.UpdateSafe` 一个调用方，随之并进 `Monitor.UpdateSafe`。
- 除 `Run` 外，内部的 `runIPv4`、`runIPv6`、`stepIPv4`、`stepIPv6`、`publishReport` 也改用 `module.Publish`，使同一文件里的写法一致。

### F3

按 Spec 做：`accesslog.Inbounds` 改为返回 `[]panel.Inbound`，`index` 自己从 `Settings`、`StreamSettings` 取 `network` 后按原规则判断 tcp/udp；`accesslog.Inbound` 与 `xui.Panel.Inbounds` 删除，`xui` 不再引用 `accesslog`；接线改为 `accesslog.New(client.Inbounds)`，仍是 `xui`/`routing` 共用的那个面板客户端。ARCHITECTURE.md §4 `internal/panel` 一句补上访问日志。

偏差（不改行为）：

- `index` 先按标签与端口过滤、再解析设置，跳过的入站不再白解析一次；结果相同。
- 测试没有新增函数：`TestRunPassesLines` 的入站改为面板原样的设置字符串（VLESS/reality、Shadowsocks `"network": "tcp,udp"`、hysteria），并按 Spec 提到的 kcp 加了一个 kcp 入站及其一行。变异核对：分别删掉两处 `json.Unmarshal`，该测试都失败。

### F2

按 Spec 做：

1. `firewall.go` 里三个跑在 `host` 上的步骤：`removeTable`（已装时删表）、`forgetConnections`（清理一组转发的旧连接，返回没清掉的）、`closeOpenedForwarding`（只在 `ForwardingOpened == host.boot()` 时关转发开关，返回 error）；状态文件路径用 `stateFile`，`newFirewall` 与清理共用。
2. `apply` 无表分支：`removeTable` → `placed`（其中 `clean` 调 `forgetConnections`，`closeForwarding` 调 `closeOpenedForwarding`）。`Leftovers` 的 `cleanup`：`removeTable` → `forgetConnections` → `closeOpenedForwarding` → 删状态目录。**声明的行为差异**：`Leftovers` 原先先关开关再删表，现在与 `apply` 同序。
3. `cleanup(ctx, h host, missing func() bool, stateDir)`，生产传 `newSystem("")` 与 `toolMissing`。
4. 失败处理保持原样：缺 `nft` 时 `apply` 仍返回 `codeToolMissing`，`cleanup` 只跳过删表；关开关失败时 `apply` 记日志、保留 `ForwardingOpened`，`cleanup` 在删目录前返回错误（`state.json` 保留，30 秒后重试）；清旧连接失败时 `apply` 留在 `Stale`，`cleanup` 忽略返回值；状态文件缺失或损坏时 `cleanup` 仍删表、删目录。
5. 两个测试：`TestLeftoversTurnForwardingOffOnlyWhereTheAgentTurnedItOn`（原本开着转发时不碰开关；本 Agent 打开的会关；同时断言顺序为删表 → 关开关、旧连接已清、目录已删），`TestLeftoversWithoutNFTStillTurnForwardingOff`（缺 `nft` 时不调用 `nft`、仍关开关、删目录、返回成功）。变异核对：去掉缺 `nft` 判断、或让关开关不看记录，对应测试都失败。

偏差：

- `apply` 的无表分支挪到读取表标记之前（`removeTable` 自己读），`nft` 调用次数不变。唯一可见差别是日志：Cloud 关闭时若读不到表标记，日志从“firewall table unreadable”变为“firewall table not removed”（附原错误），返回码仍是 `codeApplyFailed`。
- 清旧连接失败的日志合成一条 Error 级“old connections of a forward not cleaned”：`apply` 去掉了“; retrying with the next target”后缀（`clean` 的注释写明会重试），`Leftovers` 由 Warn 变为 Error。
- ARCHITECTURE.md §4 防火墙一段原写“下一个进程按记录关回转发开关、删表、清理旧连接……；卸载删表并关回转发开关”，顺序改后已失真，按 Spec §6.3 改为一句同序描述（卸载原本也跑同一个清理，一并写进去）。

### 验证

- 每个提交：所改包的 `go test` 全部通过（F4：ipwatch、transport、app；F3：xray/...、xui、app；F2：firewall、app、install）。
- A 段结束：`./scripts/verify-go.sh` 通过（退出码 0，约 50 秒；含 ipwatch/daemon/desired 各 20 轮、全量测试、vet、build）。
- 防火墙真内核测试 `TestRulesInARealKernel`、`TestForwardingInARealKernel` 在开发机上跳过（`nft_nat` 内核模块未加载，测试从不加载模块），未在真内核上验证。
- 未跑 Cloud 侧任何验证（纯 Agent 内部改动）。

### 交验收时值得看的

- TIME（没开防火墙）：每次启动都跑防火墙清理，确认没有清理报错与重试；访问日志与账本照常（Shadowsocks `tcp,udp` 入站的行仍按可能的 UDP 处理）。
- TEST（开着防火墙）：防火墙正常应用；Cloud 关闭防火墙时删表并只关回自己打开的转发开关。

## B 段（F1）

基准 `83397a8`（A 段已作为 v1.32.3 发到测试版），一个提交：

| 项 | 提交 | 改动文件 |
|---|---|---|
| F1 | `83112a7` refactor(connectionrecords): the spool keeps all of the queue's books | connectionrecords `module.go`、`spool.go`、`module_test.go` |

不变量：`git diff 83397a8 83112a7 --stat` 只含上表三个文件；`docs/`、`internal/protocol/testdata/`、queue.jsonl 与 state.json 的路径和字段均未改动。ARCHITECTURE.md 对连接记录只有模块级描述，未失真，不改。

### F1

按 Spec 第 4 节做：

1. **归属**：`spool` 拥有 state.json 的全部内容（起点、最后入队行时间、缺口及其合并）、在途批次占的字节与缺口条数（`sent`、`sentGaps`）、应用确认（`ack`）、读下一批（`next`）、丢最旧（`dropOldest`，作废在途批次并把缺口与新起点一起存盘）、腾地方（`makeRoom`）、压缩、上限与剩余空间（`limit`、`free`），以及一步的写盘顺序（`write`：收下新缺口 → 腾地方 → 追加 → 记最后入队行 → 有改动才存盘）。`Records` 只剩：行与连接结束变记录（含 `seen`/`checking`、`log_missed`）、内存缓冲（含 `maxBuffered` 丢弃）、还没交给 `spool` 的新缺口、待确认批次 `pending`、是否已确认 `acked`（布尔）与 `pendingFull`。缺口合并规则是一个函数 `appendGap`，`Records` 与 `spool` 共用。`Records` 不再有 `saved`、`pendingSize`、字节 `acked`、`pendingGaps`、`gapsChanged`、`limit`、`free`，也不再改 `spool` 保存的内容。
2. **确认的交接**：`Acknowledge` 只在 `r.mu` 下清掉 `pending`、置 `acked`。`Run` 协程在写盘前（`flush`）和读下一批前（`send`）各调一次 `settle`：在同一把锁下取走确认、并看还有没有批次在等，再让 `spool` 应用确认。两件事放在同一把锁下取，是因为若分两次取，在两次之间到达的确认会让 `send` 从旧起点读下一批，再把这个迟到的确认算到新批次头上（实现时自查发现并改掉，原代码同样是一次取）。
3. **丢最旧时作废在途批次**：`Records.cancel` 作为回调传给 `spool.write`。丢之前它在 `r.mu` 下一次取走迟到的确认并清掉 `pending`；确认已到就先让该批离开，否则批次作废，它带的缺口留在列表里，随下一批再发。与原 `dropOldest` 相同。
4. **声明的行为差异**：`makeRoom` 失败时这一步的记录不追加，按写入失败记成 `backlog_full` 缺口（`spool.write`）。
5. **New 只读**：`New` 只读 state.json 的 `last_line_at` 来初始化 `seen`/`checking`；完整状态由 `openSpool` 读，“state unreadable”的告警也移到那里。
6. 删掉 `.queue.jsonl.new` 的清理代码。
7. **测试**：
   - `TestDyingAfterADropKeepsItsGap`、`TestDyingAfterAWriteIntoAnEmptiedQueueSkipsNothing` 改为直接测 `spool`：在临时目录的真文件上，于 `spool` 各步之间取文件快照，再从快照重新打开 `spool` 读下一批，断言与原测试相同（1005–1009 加同一个缺口；从 1030 起 20 条）。丢最旧的测试在 `dropOldest` 之后、`compact` 之后各取一次快照（原测试只在压缩之后、追加之前取一次），两份快照的结果相同。
   - `TestAcknowledgementsArrivingWhileAStepWrites` 保留，改为在 `flush` 与 `send` 之间调 `Acknowledge`，来触发“写盘期间到达”。
   - 其余测试只做两处改动：`newRecords(t, dir)` 先打开 `spool` 并给足空间；`TestFullBatchFitsOneMessage` 把 100 个缺口直接放进 `spool` 的列表（放进 `Records` 的新缺口交接时会按合并规则并掉）。断言不变。没有新增测试函数。
8. **先测后搬**：先把上述三个测试改成不借 `free` 的形态，在旧实现上跑通，并在旧实现上做变异核对（`send` 改回从已存起点读，即 `077441e` 之前的写法；压缩空队列后不存起点；丢最旧后不存缺口），对应测试都失败；然后才挪代码。

偏差：

- `TestAcknowledgementsArrivingWhileAStepWrites` 多一条断言：同一条记录不出现在两个 report_id 不同的批次里。原因：新结构下，“读下一批前没应用已到的确认”这类回归不再把起点推到文件尾外（原断言靠这一点发现问题），而是把已确认的记录再发一遍，所以只用原断言抓不到。这条断言直接检查测试注释里写的“下一批从全部已确认记录之后开始”，并已在旧实现上确认通过。
- 不改行为的写法差异：
  - state.json 只在内容有变化时才保存（`spool.unsaved`）。原来一步只写了结束记录、最后入队行没变时也会把同样内容再存一遍。
  - 写盘期间到达的确认，现在在同一步的 `send` 里就应用到 `spool` 的内存起点；原来先记成字节偏移，到下一步 `flush` 才应用。两种写法发出的下一批相同，新起点都在下一次写盘时存进 state.json。
  - `spool` 在打开时才读 state.json（原来用 `New` 时读到的那份）。生产上两者是同一时刻；如果队列一开始打不开，现在读到的是打开那一刻的文件。
  - `scan`/`read` 去掉了 `skip` 参数：在途批次总在起点，不再需要。

### 验证

- 每次改动后跑 connectionrecords 的 `go test` 均通过；另外连跑 20 次也通过。开发机没有 cgo，`-race` 跑不了。
- 新实现上的变异核对，下面每种改法都有测试失败：`send` 前不应用确认、丢最旧时不作废在途批次、丢最旧后不存缺口、压缩空队列后不存起点、确认后不去掉已发的缺口、`flush` 前不应用确认。只有“确认后不标记待存盘”没有测试失败：它的后果只是崩溃后重发 Cloud 已有的记录，不属于一级风险，所以不加测试。
- B 段结束：`./scripts/verify-go.sh` 通过（退出码 0，约 46 秒）。
- 未跑 Cloud 侧验证（纯 Agent 内部改动）。

### 留意（报告，未改）

第 4 点之后还剩一个更窄的窗口：压缩后保存 `head=0` 失败，同一步末尾重存又失败，下一步照常追加；如果在下一次存盘成功之前崩溃，重启时仍可能按旧起点跳过记录。要堵住，就得在每次追加前先存一次 state.json，忙的节点每一步会多一次落盘。Spec 规定只加第 4 点这一条规则，所以没有做。遇到它需要 state.json 连续两次保存失败（多半是磁盘出了问题）。

### 交验收时值得看的

- TIME（开着连接记录，有真实客户）：换上新版本后，连接记录照常每约 10 秒成批上报，Cloud 侧没有新增缺口；`/var/lib/akastr-agent/connection_records/state.json` 的 `head` 随确认前进，`queue.jsonl` 确认后会压缩回小文件。
- Agent 日志里没有 “connection records queue not compacted”、“not written”、“state unreadable”。
