# AkastrAgent 架构审查后的整理方案（Spec）

> **目录生命周期**：临时草稿；四项实施并发布后删除整个目录，不采纳清单随 Git 历史保留。
>
> **状态**：Claude 按 [FINDINGS.md](FINDINGS.md) 与 agy 的 [REVIEW.md](REVIEW.md) 写成；主人 2026-12-04 在对话中确认了其中的结论（四项照做、第 5 节不采纳清单）。按本 Spec 执行不需再次确认；超出范围或要改不变量时停下问主人。

- 基准代码：`00f367d`（代码与 `7ce4e33` 相同）。协议 `2026-11-01.v12`，节点配置 `schema_version = 5`。
- 性质：纯 Agent 内部整理。不改协议与共享夹具、不改节点上持久文件的路径与格式、不改 Cloud，无新增界面术语、存储名或协议名，不触发 Cloud ADR 0024。代码标识由执行者按现有约定命名。

## 1. 不变量（执行全程守住）

1. `docs/PROTOCOL.md` 的消息、字段、`kind`、上报周期、重发与 `report_id` 语义不变；`internal/protocol/testdata/agent-protocol-v12.json` 不改。
2. `StateDir/connection_records/queue.jsonl`、`StateDir/connection_records/state.json`（字段 `head`、`last_line_at`、`gaps`）、`StateDir/firewall/state.json` 的路径与格式不变：新版本读得懂旧版本写的文件，旧版本也读得懂新版本写的。
3. 连接记录语义不变（Cloud ADR 0098）：记录至少送达一次；丢掉的记录都成为缺口，不允许无缺口的跳过；`Acknowledge` 只认当前待确认批次的 `report_id`；`New(dir)` 只读不写（候选版本在旧进程运行时就会构建运行时）；队列只由 `Run` 所在的协程读写。
4. 防火墙 `apply` 的规则渲染、摘要、改表前后探测与回退、`Started()` 先于控制连接的顺序不动；Cloud ADR 0110 的“转发开关只在 `ForwardingOpened == boot()` 时关”不变。
5. `xray/ledger` 的认领与计数算法不动。
6. 只搬代码不改行为；唯一声明的行为差异见 F1 第 4 点。

## 2. 执行分两段

Agent 发布按远端 main 构建，所以 F1 要和其他三项分开发布：

- **A 段**：F4 → F3 → F2，每项一个提交，推送后停下，写 REPORT.md 的 A 段。Claude 验收后发测试版（TIME 跑关模块后的防火墙清理和访问日志，TEST 跑防火墙）。
- **B 段**：A 段发到测试版之后才开始，执行 F1，一个提交，推送后停下，写 REPORT.md 的 B 段。Claude 验收后单独发测试版，在 TIME（开着连接记录、有真实客户）上验收。

两段各开一个新对话。转正由主人在验收后决定，执行者不发布、不转正。

## 3. A 段

### F4 去掉只转手的 `ipwatch.Reporter`

`Monitor` 直接满足 `module.Reporter`：`NotifyControlReady` 改名为 `ControlReady`，`Reporter.UpdateSafe` 的内容移成 `Monitor.UpdateSafe`，`Run` 的参数改用 `module.Publish`。删掉 `Reporter`。随之修改 `internal/app/modules.go`（登记 `monitor` 本身）、`internal/modules/ipwatch/monitor_test.go`（:145、:184、:205）与 `internal/transport/connection_test.go`。

### F3 访问日志自己从面板入站判断 TCP / UDP

- `internal/xray/accesslog` 直接收面板的入站列表（`internal/panel` 的 `Inbound`），自己从 `Settings`、`StreamSettings` 里取 `network`，再按现有规则判断 tcp/udp（`index`，accesslog.go:113-127，判断规则不变）。`accesslog.Inbound` 不再对外。
- 删掉 `xui.Panel.Inbounds`（snapshot.go:165-183）；`xui` 不再引用 `accesslog`。接线处改为把共用面板客户端的 `Inbounds` 交给 `accesslog.New`（modules.go:192），仍是 `xui`/`routing` 共用的那个登录。
- `internal/xray/accesslog` 因此引用 `internal/panel`：两者都是无业务底层包，不是模块。
- 测试：accesslog 的入站用例改成喂面板原样的设置字符串（例如 Shadowsocks `{"network":"tcp,udp"}`、hysteria、kcp），覆盖“取字段 + 判断”整条路径。它防的是我们自己改代码时两半对不上；3x-ui 上游改字段由固定版本与升级时的实机验收负责。
- 文档：ARCHITECTURE.md §4 `internal/panel` 一句的“`xui` 与 `routing` 模块共用一个登录”补上访问日志。

### F2 防火墙“回到无表”的步骤只写一份

1. 在 `firewall` 包里把三步做成跑在 `host` 接口上的共用函数或方法：删掉本模块的表（已装时）、清理一组转发的旧连接、在 `ForwardingOpened == host.boot()` 时关转发开关（返回 error）。状态文件路径用一个辅助函数，`newFirewall` 与清理共用。
2. Cloud 关闭（`apply` 无表分支）照旧按 **删表 → 清旧转发连接 → 关转发开关**；`Leftovers` 照旧按 **关转发开关 → 删表 → 清旧转发连接**，最后删状态目录。（初稿要求两处同序；Codex 审查指出 `Leftovers` 先删表时，关开关失败会留下“转发开着、拦截过路包的表已删”，且 PROTOCOL.md 写明关模块先关开关，2026-12-04 改回原顺序。）
3. `Leftovers` 的 `cleanup` 改为接收 `host` 接口和缺 `nft` 的判断（现在收具体的 `*system`，leftovers.go:26），生产仍传 `newSystem("")` 与 `toolMissing`。
4. 两条路径的失败处理保持原样，不统一（REVIEW.md F2 第 1–3 点）：
   - 缺 `nft`：`apply` 返回 `codeToolMissing`；`Leftovers` 只跳过删表，照样关自己打开的转发开关并删目录。没开防火墙的节点每次启动、所有节点卸载都跑 `Leftovers`，它们多数没装 nftables。
   - 关开关失败：`apply` 记日志、保留 `ForwardingOpened` 等下一份目标；`Leftovers` 返回错误、保留 `state.json`，30 秒后重试。
   - 清旧连接失败：`apply` 留在 `Stale` 下次再清；`Leftovers` 尽力而为，不写盘。状态文件缺失或损坏时 `Leftovers` 仍删表、删目录。
5. 测试（用 `fakeHost` 驱动 `Leftovers` 的清理）只加两个：
   - 转发开关原本就开着（例如 Docker）时 `Leftovers` 不关，本 Agent 这次开机打开的才关：卸载与关模块时防止关掉别人在用的转发。
   - 缺 `nft` 时 `Leftovers` 仍关自己打开的转发开关、删目录并返回成功：防止没装 nftables 的节点每 30 秒报错、卸载失败。

## 4. B 段：F1 连接记录的磁盘队列自己管全部记账

文件：`internal/modules/connectionrecords/module.go`、`spool.go`、`module_test.go`。

1. **归属**：`spool` 拥有 queue.jsonl 与 state.json 的全部内容和规则：起点、最后入队行的时间、缺口列表及其合并规则（`addGap` 现行逻辑）、在途批次占的字节与缺口条数、应用确认、满了丢最旧、压缩、写盘顺序、上限与剩余空间检查。`Records` 只保留：把日志行和连接结束变成记录（含 `seen`/`checking` 与 `log_missed`）、内存缓冲（含队列打不开时的 `maxBuffered` 丢弃）、还没交给 `spool` 的新缺口（用与 `spool` 同一个合并函数保持有界：队列长期打不开时也不无限增长）、待确认批次的 `report_id` 与是否已确认、批次是否满。`Records` 不再按字节记账（`pendingSize`、`acked` 消失），也不再直接改 `spool` 的保存内容；`limit`、`free` 只在 `spool`（测试照样能替换）。
2. **确认的交接**：`Acknowledge` 在别的协程上到达，只在 `r.mu` 下标记当前批次已确认；`spool` 只在 `Run` 协程里应用确认。在途批次最多一个，所以“写盘期间到达的确认”和“一步内两次确认”都由“读下一批前先应用已到的确认”覆盖。
3. **丢最旧时作废在途批次**：`spool` 需要丢最旧记录时，必须先在 `r.mu` 下一次性取走迟到的确认并清掉待确认批次（保持现行 `dropOldest` module.go:409-412 的同步关系，例如由 `Records` 传一个小回调），否则并发的 `Acknowledge` 可能把已丢的批次记成已确认，或让它留在待确认里重发。
4. **行为差异：腾地方失败就不写**。现在 `flush` 在 `makeRoom` 失败后只记日志、照样追加（module.go:357-362）；若 `compact` 截断后保存 `head=0` 失败，state.json 里仍是旧起点，之后的追加加上一次崩溃可能让重启后无缺口地跳过一段记录（REVIEW.md F1）。改后：腾地方失败时这一步的记录不追加，按写入失败处理记成 `backlog_full` 缺口。只此一条规则，不加重试或新标记，不为它单独加测试。
5. **New 只读**：`New(dir)` 只读 state.json 里初始化 `seen`/`checking` 所需的内容；完整状态由 `spool` 打开时自己读。
6. **删到期兼容代码**：删掉 spool.go:76-80 对 `.queue.jsonl.new` 的清理（注释写明“所有开着连接记录的节点跑过 v1.31.1 后删除”）。依据：2026-12-04 生产查询，开着 `connection_records` 的 16 台活动节点都报 v1.32.2。
7. **测试**：崩溃顺序测试（`TestDyingAfterADropKeepsItsGap`、`TestDyingAfterAWriteIntoAnEmptiedQueueSkipsNothing`）改为直接对 `spool` 测：临时目录里的真文件，在其各步之间取文件快照，不再借 `free` 当时间钩子。`TestAcknowledgementsArrivingWhileAStepWrites` 所防的回归（`077441e`：写盘期间到达的确认与一步内两次确认，下一批仍从全部已确认记录之后开始，不跳过、不重复计）必须保留，换成不借 `free` 的触发方式。其余测试只改到能通过新的接缝设置上限与空间，断言不变。不新增其他测试。
8. **先测后搬**：先把上面的崩溃与并发确认测试改到新形态并在旧实现上跑通，再挪代码。

## 5. 不采纳清单（防止执行或复核时再加回来）

FINDINGS.md 第 3 节看过但丢掉的 17 项全部维持（第 7 项的 `Desired` 模块数更正为 4 个）。另外：

| 提议（来源） | 不采纳理由 |
|---|---|
| 关模块类 `Leftovers` 等新版本被 Cloud 接受（`committed`）后再清理（REVIEW.md 第 2 节） | 主人 2026-12-04 决定不改。候选版本 45 秒内未被接受会自动退回旧 slot，这点属实；但只在“关掉 `connection_records` 或 `firewall` 的那次更新恰好失败”时命中，被提前清掉的正是主人要关掉的东西；修它要把 `committed` 从 `daemon` 穿过 `app` 传进清理任务，动核心启动流程，与上次不采纳的“`Runtime` 调度残留清理”同类 |
| F2 统一失败处理（FINDINGS.md F2 原写法） | 见第 3 节 F2 第 4 点：缺 `nft`、关开关失败、清旧连接失败三处是两种生命周期的本质差异 |
| F2 给 `Leftovers` 补 6 个测试（REVIEW.md F2） | 只留第 3 节 F2 第 5 点的两个；“关开关失败保留状态文件”“状态文件损坏”“开机编号变化”后果轻或已被那两个覆盖 |
| `firewall/conntrack.go` 的 netlink 读取跳过 `EINTR`（REVIEW.md 第 3 节） | `apply` 留在 `Stale` 重试、`Leftovers` 尽力而为，影响极小，agy 也认为可忽略 |
| 连接记录的 state.json 保存失败后，下一次追加或截短前先补存、补存失败就不写（CODEX-REVIEW.md 第 1 条） | 要 state.json 连续两三次写失败、而同目录的队列文件照常能写（如 inode 耗尽或句柄泄漏），再赶上崩溃；从未出现过。持续写失败时补存也一样失败，记录照样变成缺口，只多挡住一个短暂失败后又崩溃的窗口；按 AGENTS.md 不为说不清会不会发生的情况加代码 |
| 打开队列时再读 state.json 出错就走重试，不当空状态（CODEX-REVIEW.md 第 3 条） | 要本机小文件在启动时短暂读失败（句柄耗尽、I/O 错误）；整理前 `New` 那一次读取也有同样的情况。分辨“暂时读不了”和“文件坏了”要加判断，坏文件又必须照旧从头重发，不能卡住队列 |
| 访问日志识别 Shadowsocks 数组写法 `["tcp","udp"]` 与传输名 `mkcp`（CODEX-REVIEW.md 第 4 条） | 整理前就有。2026-12-04 生产查询：83 个入站没有一个用这两种写法，22 个 Shadowsocks 全是 `"tcp,udp"`；3x-ui 界面也只写这两种标准形式 |
| 迟到回执后重新判断空间，少丢一条（CODEX-REVIEW.md 第 5 条） | 整理前就有。要队列已满（Cloud 断开数天）且回执正好落在同一步的毫秒窗口里；多丢的一条如实记成缺口 |
| 没有 nft 却有防火墙记录时不删状态、报告重试（CODEX-REVIEW.md 第 6 条） | 整理前就有，PROTOCOL.md 写明“没有 nft 时跳过删表”。要用过防火墙后手动卸掉 nftables；内核里的表重启即消失 |
| REVIEW.md 给出的 F1 具体写法（如 `batchAcked`） | 代码细节由执行者定，守住第 4 节第 2、3 点的约束即可 |

## 6. 验证与报告

1. 开工前在 `/root/AkastrAgent` 执行 `git pull --ff-only`。
2. 串行验证（2 核 2 GB，不与 Cloud 重型测试并行）：每个提交跑所改包的 `go test`；每段结束跑一次 `./scripts/verify-go.sh`。防火墙真内核测试在开发机上会跳过，如实写明。
3. 文档只做现行描述的最小同步：F3 的 ARCHITECTURE.md §4 一句；F1、F2、F4 不改文档，除非 ARCHITECTURE.md 现有描述因此失真。PROTOCOL.md、INSTALLATION.md 不改。
4. 在本目录写 `REPORT.md`：每项的提交、与本 Spec 的偏差及原因、验证结果；推送后停下，交 Claude 验收。不发布。
