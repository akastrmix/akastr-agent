# AkastrAgent 架构审查结论（2026-12）

> **目录生命周期**：临时草稿；四项实施并发布后删除整个目录，不采纳清单随 Git 历史保留。
>
> **状态：Claude 审查结论，待 agy 复核。** 主人看过报告，打算四项都做；具体做法尚未逐项确认，未批准实施。本文只有结论与依据，不含接口设计。

- 基准代码：`7ce4e33`（代码与 `a5acd6d` 相同）。下文行号按此版本。
- 方法：按近两个月各文件的提交次数找热点（`internal/app/modules.go` 22 次、`internal/xray/ledger/ledger.go` 15 次、`xui`、`ratelimit`、`routing`、`connectionrecords` 等），上次整理（`fd4b86c:docs/drafts/architecture-refactor-2026-11/SPEC.md`）之后的新工作加权；由一个只读子代理走读代码，Claude 逐条回到代码核实后保留四项，其余列入第 3 节。
- 筛选规矩：`AGENTS.md`（模块互不引用、接线只在 `internal/app/modules.go`、不加无必要抽象与兼容层、只写行为测试）、`docs/ARCHITECTURE.md` §4，以及上次 SPEC §4 的不采纳清单。丢掉了只按行数拆文件、只有一个适配器的接缝、只为方便测试加的层。
- 四项都不改协议（`docs/PROTOCOL.md`、`internal/protocol/testdata/agent-protocol-v12.json`），不改节点上任何持久文件的路径与格式，不涉及 Cloud，无新增界面术语、存储名或协议名，按现有理解不触发 Cloud ADR 0024。

## 1. 结论

### F1 连接记录的磁盘队列自己管起点、在途批次与写盘顺序（强烈建议，首选）

文件：`internal/modules/connectionrecords/module.go`、`spool.go`、`module_test.go`

现状：

- `spool`（spool.go:42-66）的注释说它保证“崩溃时文件要么是之前、要么是之后”，但 `Records` 直接改它保存的内容：`s.saved.Head += acked`（module.go:350）、`s.saved.Head += late`（:413）、`s.saved.LastLineAt`（:374-376）、`s.saved.Gaps`（:377-379、:420）。
- “先把丢弃的缺口和新起点一起存盘，再压缩”这条顺序由 `Records.dropOldest`（:407-423）与 `makeRoom`（:391-402）安排，`spool.compact`（spool.go:259-280）只负责“复制前先存”。
- 队列里的字节位置越过接缝：`Records.pendingSize`、`Records.acked`（module.go:169-172）按 queue.jsonl 的字节数记账，在 `send`（:434、:442）与 `Acknowledge`（:475）里使用。
- `Records.limit`、`Records.free`（:150-151）只是为了交给 `openSpool`（:323）。
- 测试越过接口：直接设置 `r.spool.limit`、`size`、`free`（module_test.go:277、282、300、340、342、381），读 `s.queued()` 与 `r.pending`（:512），并把 `free` 回调当作中途注入确认或崩溃的时间钩子（:342、:381、:467）。

依据：`0f1369f`、`077441e`、`b78037e`（2026-11-28 至 12-01，修 A1–A6）每次都同时改 module.go、spool.go 与 module_test.go。`077441e` 修的正是这条接缝：确认到达时 `Records.acked` 与 `spool.saved.Head` 不一致，下一批从旧起点读，重复发送已确认的记录，随后起点越过未发送的记录甚至文件末尾，之后每次写都失败。

删除测试：删掉现在的 `spool`，文件读写回到 `Records`，但顺序知识本来就在 `Records`，不会消失；`spool` 是浅的。

做法（不新建包，只挪接缝）：`spool` 拥有 queue.jsonl 与 state.json 的全部内容——起点、最后入队行的时间、落盘的缺口、在途批次的范围、应用确认、丢最旧、压缩与写盘顺序；`New` 仍只读不写（候选版本接管前先建运行时）。`Records` 只保留：日志行与连接结束变成记录（含 `seen`/`checking` 与 `log_missed`）、内存里新攒的缺口、待发批次的 report_id；在步骤边界把“这一批已确认”交给 `spool`。

收益：崩溃与字节位置的不变量挨着写文件的代码；崩溃顺序直接对 `spool` 测（临时目录里的真文件，各步骤之间取文件快照）；`Records` 的测试只看产生哪些记录与缺口、确认 ID 怎样处理；把 `free` 当时间钩子的测试可以删掉。

约束：queue.jsonl 与 state.json 的字段（`head`、`last_line_at`、`gaps`）逐字不变；行为按 Cloud ADR 0098 与 2026-11-28 的加固批准保持不变。该模块 2026-12-01 刚随 v1.31.1 稳定发布：先原样移过崩溃测试，再挪代码。

### F2 防火墙“回到无表”只写一份：Cloud 关闭、关模块、卸载共用（值得探讨）

文件：`internal/modules/firewall/leftovers.go`、`firewall.go`、`firewall_test.go`

现状：

- Cloud ADR 0110 的“转发开关只在本 Agent 这次开机打开时才关”写了两遍：`closeForwarding`（firewall.go:292-304）与 `cleanup`（leftovers.go:31-35）。清理旧转发连接（firewall.go:346-367 对 leftovers.go:47-56）、状态文件路径（firewall.go:102 对 leftovers.go:28）、缺 nft 的判断（`f.missing` 对 `toolMissing()`，leftovers.go:36）也各一份。
- 两份已不一致：
  - 顺序：`cleanup` 先关转发开关再删表；`apply` 关闭时先删表，再经 `placed` 清旧连接、关开关（firewall.go:172-185、310-343）。
  - 失败：`cleanup` 返回错误、每 30 秒重试；`apply` 记日志、等下一份目标。
  - 清旧连接失败：`cleanup` 尽力而为；`apply` 留在 `Stale` 下次再清。
  - 缺 nft：`cleanup` 仍关转发开关；`apply` 直接返回 `codeToolMissing`（:163-165）。
- `cleanup` 收具体的 `*system`（leftovers.go:26），`fakeHost` 与内核测试的 `nsHost` 都接不进来；`Leftovers`/`cleanup` 没有任何测试。Docker 规则只在 Cloud 关闭这条路上有测试（`TestForwardingIsTurnedOffOnlyWhereTheAgentTurnedItOn`，firewall_test.go:411），没测的那份恰好是关模块和每次卸载（Cloud ADR 0118）都跑的。

删除测试：删掉 `cleanup`，它的步骤在 `Firewall` 里都已存在，不会有新的复杂度出现；它是重复，不是独立概念。

做法：把“删表 → 清旧转发连接 → 只关本 Agent 这次开机打开的转发开关”做成 `Firewall` 的一个方法，跑在已有的 `host` 上；Cloud 关闭与 `Leftovers` 都调它。`Leftovers` 用 `newSystem("")` 建 `Firewall`、读状态但不走 `start()`（机器重启后那会把表装回），做完再删状态目录。顺序与失败处理统一成一种。

收益：ADR 0110 的规则只有一处；现有用 `fakeHost` 的 Docker 与清旧连接测试同时覆盖关模块与卸载。

约束：节点上的结果不变（表删掉、自己开的开关关回、目录删掉）；`firewall/state.json` 格式不变；涉及 Cloud ADR 0109、0110、0118。与上次不采纳的“`firewall.Status` 与 `Firewall` 共用宿主对象”不同：那条只为方便写内存测试，这条是一条 ADR 规则写了两份且已走样。

### F3 “3x-ui 入站收 TCP 还是 UDP”：读面板与下判断放在一处（值得探讨，改动小）

文件：`internal/modules/xui/snapshot.go`、`internal/xray/accesslog/accesslog.go`、`internal/app/modules.go`

现状：

- `xui.Panel.Inbounds`（snapshot.go:165-183）从面板入站的原始 `Settings`/`StreamSettings` 字符串里挑出两个 `network` 字段，填成 `accesslog.Inbound`（accesslog.go:93-99）；`accesslog.index`（:113-127）再据此判断 tcp/udp。接线在 modules.go:192（`accesslog.New(panel.Inbounds)`）。
- `xui.Panel.Inbounds` 不用 xui 的锁与状态（注释 :165-166），放在 xui 只因 xui 同时认识 `panel` 与 `accesslog` 两边的类型。
- 挑字段这半边没有测试；accesslog 的测试喂的是挑好的 `Inbound{Network: "tcp,udp"}`（accesslog_test.go:324）。

后果：若 3x-ui 挪动 `network` 字段，Shadowsocks 的 tcp,udp 入站会被当成只收 TCP（`Network == ""` 得 tcp=true、udp=false），账本就不再跳过它的旧行（ledger.go:323），也不把它的行当可能的 UDP 流——即 ledger.go 开头所说把连接算到别的用户头上（一级）。

删除测试：删掉 `xui.Panel.Inbounds`，十来行挪到 `index` 旁边，什么都不丢；它是浅的适配器。

做法：`accesslog` 直接收面板的入站列表，自己挑字段、自己判断；接线改为把面板客户端的 `Inbounds` 交给它；删掉 `xui.Panel.Inbounds`。`internal/xray/accesslog` 因此引用 `internal/panel`：两者都是无业务底层包，不违反“模块互不引用”，也没有循环。

收益：一个有测试的函数把真实 3x-ui JSON 变成 tcp/udp 判断，测试喂原样设置（`"tcp,udp"`、hysteria、kcp）。

约束：不涉及协议、文件或 ADR。近期改动少（只有 `34eccad`），理由主要是一级风险那半边没测试；3x-ui 版本固定，只有主动升级时才可能触发。

### F4 去掉只转手的 `ipwatch.Reporter`（推测，顺手做）

文件：`internal/modules/ipwatch/module.go`、`monitor.go`、`internal/app/modules.go`、`internal/transport/connection_test.go`

现状：`ipwatch.Reporter`（module.go:53-74）的四个方法只转给 `Monitor.Run`、`NotifyControlReady`、`Acknowledge` 与 `reconciling`。删除测试：删掉它复杂度直接消失，是浅的。

做法：`Monitor` 直接满足 `module.Reporter`（`NotifyControlReady` 改名 `ControlReady`，加 `UpdateSafe`，`Run` 参数改用 `module.Publish`）；modules.go:242 与 connection_test.go 跟着改。

收益：删约 20 行转手代码，杠杆小。

## 2. 实施顺序（初步）

F1 单独一次改动、单独走 beta；F2、F3、F4 互不相干，可各一个提交。具体做法在复核后与主人逐项确认，再写成 SPEC。

## 3. 看过但丢掉的

| 候选 | 理由 |
|---|---|
| 读运行中 Xray 配置写了两遍（`accesslog/proc.go:23-48`、`routing/xray.go:49-69`） | 两处、每处约 5 行，杠杆太小。附带：`accesslog/proc.go:20-22` 注释说出站只靠重启改变，而 routing 会热加 `ak-o-` 出站；目前 Cloud 不下发黑洞型受管出站，无影响，属注释问题 |
| 连接记录“丢弃记录的缺口时间”写了两份（`lost()` 与 `spool.drop()`） | 时间规则只在 `times.gapTime` 一处，重复的只是两三行构造 |
| 面板入站设置被解析 7 次，改由 panel 统一解码 | xui 写回面板需要原始字符串，统一解码扩大改动面，不随 F3 一起做 |
| `internal/app/modules.go` 改动最多（22 次） | 按设计是唯一接线处；上次整理后的改动都是残留清单，`dccf4e3` 已合成一份 |
| 各模块找自己状态目录的写法不同 | 上次整理已判为外观问题 |
| `sharedLog` 分发（modules.go:265-276） | 12 行真实接线，放接线处正合适，挪进账本会藏起先后顺序 |
| `Desired` 模块各自解码、各自处理空目标 | 各模块键的含义不同；改 `module.Desired` 要动目标状态引擎（上次 SPEC 不变量 3）与 5 个模块，从未出过问题 |
| 上次已不采纳的：`UpdateBlocker`、出站检测并入 `Latest`、拆 `firewall.go`、防火墙状态共用宿主对象、procfs 包 | 理由见 `fd4b86c` SPEC §4 |
| 两处列套接字（防火墙读 `/proc/net/tcp`，`sockdiag` 用 netlink） | 需要不同（监听端口 vs 已建立连接），与不采纳的 subproc 同理 |
| xui 的 `ak-` 前缀与 `xray.Owned` 正则 | 上次 R1.1 有意保留，合并会改变哪些客户端被清理或计流量 |
| ChangeIP 分散在 changeip、ipwatch、operation 与接线闭包 | 上次 R1 与 ARCHITECTURE §6 的决定，一级风险代码，近期无摩擦 |
| 3x-ui 适配分散在 panel、xui、routing、accesslog、process | 每块挨着唯一用它的地方；升级检查清单属文档问题 |
| “提交部署 = `Activate` + `ForgetAttempts`”出现两次（daemon/run.go、install.go） | 只有两处调用，抽出来省不了什么 |
| 诊断清理的 `sweeper.Done()`（modules.go） | 3 行真实的先后顺序 |
| 残留清理在候选版本被接受前就运行，而 Runner 旧脚本在提交后才删 | 有理由（缺脚本会让旧 slot 起不来）；只在主人恰好那几分钟内回退时提前生效 |
| 账本测试直接驱动 `claim`/`poll`/`close` | 账本自己测试用的内部接缝；账本本身是深模块 |
| `script.Config` 总用固定常量填 | `pin.go` 的写法被校验脚本按格式读取（上次 SPEC 不变量 5），且不是热点 |
