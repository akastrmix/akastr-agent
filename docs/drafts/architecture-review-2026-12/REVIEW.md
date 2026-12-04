# 架构审查结论（8107296）复核意见

> **复核对象**：同目录 [FINDINGS.md](FINDINGS.md)（提交 `8107296`，基准代码 `7ce4e33`）
>
> **说明**：本文对照 `AkastrAgent` 现行全部实现代码逐条核实，供主人与 Claude 写 SPEC 前确认边界；未修改任何代码或 `FINDINGS.md`，本文任何内容均不构成实施授权。

## 总体结论

1. **F1–F4 的问题判断全部成立，四项都值得做**；均不改协议（`docs/PROTOCOL.md`、共享夹具）、不改节点持久文件路径与格式、不涉及 Cloud，不触发 Cloud ADR 0024。按“F1 单独改动、单独进 beta，F2/F3/F4 各自独立提交”的节奏合理。
2. **写 SPEC 前有两处关键边界必须修正或补齐**：
   - **F1**：核实代码时顺带发现一处现行漏洞（`flush()` 忽略 `makeRoom()` 失败仍继续 `s.append()`，若 `compact()` 截断后保存 `head=0` 失败，新写入数据可能被旧 `head` 静默跳过），应随 F1 一并封堵；此外接缝挪动时须写清 `Acknowledge` 并发到达、丢弃前原子作废 `pending` 的约束，且不能删掉 `TestAcknowledgementsArrivingWhileAStepWrites` 所覆盖的并发确认行为。
   - **F2**：`FINDINGS.md` 建议“顺序与失败处理统一成一种”有陷阱——`apply` 与 `Leftovers` 的 4 处差异里**只有执行顺序应该统一**，其余 3 处（缺 `nft`、`setForwarding(false)` 失败、`forget` 失败与状态写盘）是两种生命周期的本质差异。直接照 `apply` 统一会弄坏没装 `nftables` 节点的启动/卸载，或吞掉关转发失败后删掉 `state.json`。建议照 `ratelimit` 复用 `cleanup(ctx, runner, devs)` 的方式，只共享跑在 `host` 上的原子步骤，保留两处各自的失败与落盘策略。
3. **第 3 节（看过但丢掉的）**：17 项中 **16 项同意丢掉**；**唯一判断依据不准确、值得重新权衡的是第 15 项（“残留清理在候选版本被接受前就运行”）**——候选回退不是手动操作，而是 45 秒未收到 `hello.accepted` 时自动回退旧 slot，配置改动关闭 `connection_records` 或 `firewall` 时会在提交前删掉磁盘队列或防火墙表与 `state.json`。该窗口很窄但改动很小，建议主人明确决定顺手纳入还是接受。
4. **全仓扫描**：逐包复查全部非测试代码后，**没有发现比 F1–F4 更值得优先做的架构项**。

---

## 1. 逐项复核 F1–F4

### F1 连接记录的磁盘队列自管起点、在途批次与写盘顺序（成立，强烈建议，首选）

**现状核实**：`FINDINGS.md` 所列行号与问题全部属实——`Records` 直接改 `s.saved.Head/LastLineAt/Gaps`（`module.go:350, 374-379, 413, 420`），`dropOldest`/`makeRoom` 在外层安排“先存缺口与新起点、再压缩”的顺序（`module.go:391-423`），字节位置（`pendingSize`/`acked`）跨接缝记账（`module.go:169-172`），测试多处直接改 `r.spool` 字段并借 `free` 注入时序（`module_test.go:277-381, 467`）。

**核实中发现的现行漏洞（强化 F1 依据，建议在 F1 内顺带封堵）**：

- `module.go:357-362` 中，`r.makeRoom()` 失败只打一行日志就继续调用 `s.append(data.Bytes())`。
- 看 `spool.compact()`（`spool.go:259-280`）：第 272 行 `s.file.Truncate(n)` 截断队列并将内存设为 `s.size = n, s.saved.Head = 0`，第 279 行再 `s.save()` 把 `head=0` 写进 `state.json`。若第 279 行保存失败，磁盘 `state.json` 仍留着旧 `head > 0`；外层忽略错误继续 `s.append()` 让文件再次超过旧 `head`，若此时在下次保存前崩溃，重启 `recover()` 见 `oldHead <= end` 且恰好落在换行后（`lineStart` 为真），就会**无缺口静默跳过新旧记录**（正是 `spool.go:95-96` 注释点名要防的情形）。
- F1 将 `makeRoom` + `append` + `save` 收归 `spool` 后，应明确守住不变量：**`compact` 截断后的 `head=0` 未成功落盘前，禁止 `append` 追加新字节**（先补存 `state.json`，仍失败则拒绝本次追加并按写入失败转入 `backlog_full` 缺口，宁可记缺口也不静默丢数据）。

**做法合理性与 SPEC 必须写清的 3 处边界**：

1. **单协程所有权与 `Acknowledge` 并发交接**：`spool` 仍仅由 `Run` 协程访问（不加锁）。`Records` 去掉 `pendingSize`/`acked` 字节账后，只需保 `pending`（含 `ReportID`）与一个 `batchAcked bool`——因同一时刻最多一个在途批次，只要 `send` 读下一批前先消费 `batchAcked` 调 `spool.ack()`，就能同时覆盖“写盘期间到达的确认”与“单步内两次确认”。但 **`spool` 需要丢最旧时，必须先在 `r.mu` 下原子消费迟到的 `batchAcked` 并清空 `r.pending`**（保留现行 `dropOldest` `:409-412` 的同步关系，例如由 `flush` 传一个小回调或先检查再取消），否则并发 `Acknowledge` 可能在丢弃后把已丢批次标成已确认，或让已丢批次留在 `r.pending` 里继续重发。
2. **`New(dir)` 只读约束与 `gaps` 归属**：`app.Prepare` 会在旧进程运行期间调用 `BuildRuntime` → `connectionrecords.New(dir)`，因此 `New(dir)` 必须只读；它只需只读 `state.json` 的 `LastLineAt` 初始化 `r.seen`/`r.checking`（`openSpool` 自行加载完整 `saved`，`Records` 无需再存一份 `saved`）。`Records` 只攒尚未刷盘的新缺口（`log_missed` 与队列未打开时的内存丢弃），`flush` 时移交 `spool` 合并落盘，`spool` 同时跟踪在途批次占用的字节数与缺口条数。
3. **测试改造不要丢掉并发确认行为**：`FINDINGS.md` 提到“把 `free` 当时间钩子的测试可以删掉”。其中两项崩溃顺序测试（`TestDyingAfterADropKeepsItsGap`、`TestDyingAfterAWriteIntoAnEmptiedQueueSkipsNothing`）迁移为直接测 `spool` 文件快照后确实不再需要 `free` 钩子；但 `TestAcknowledgementsArrivingWhileAStepWrites`（`module_test.go:463`）验证的是提交 `077441e` 修掉的**写盘期间并发确认 + 单步两确认**回归风险，应改为清晰方式（例如在 `flush` 与 `send` 之间触发 `Acknowledge`）**保留该行为测试**，不能连行为一起删。

**顺手检查**：`spool.go:76-80` 删除 v1.31.0 `.queue.jsonl.new` 的兼容代码标注了“所有开启连接记录的节点跑过 v1.31.1 后删除”。实施 F1 前如确认生产节点均已高于 v1.31.1，可按 `AGENTS.md` 一并删除。

---

### F2 防火墙“回到无表”共用实现（问题成立，建议做，做法需修正）

**现状核实**：ADR 0110 的 `ForwardingOpened == boot()` 判断、清旧转发连接、`state.json` 路径在 `firewall.go` 与 `leftovers.go` 确有两份；且 `leftovers.go:26` 直接收 `*system`，导致 `Leftovers`（关模块与每次卸载都跑）没有任何测试覆盖，Docker 保护规则只在 `apply` 路径有测（`firewall_test.go:411`）。

**对建议做法的关键修正（“顺序与失败处理统一成一种”有陷阱）**：

对照代码，`FINDINGS.md` 列出的 4 处差异里**只有执行顺序适合统一，另外 3 处是两种调用场景的合理差异，不能强行拉平**：

1. **缺 `nft`（`toolMissing`）不能统一成返回错误**：`internal/app/modules.go:150, 159, 227` 会让**所有未开启 `firewall` 的节点在每次启动时跑 `firewall.Leftovers`**，且**所有节点卸载都跑 `RemoveLeftovers`**（`internal/install/uninstall.go:36`），这些机器根本没装 `nftables`。若像 `apply`（`firewall.go:163-165`）那样直接报 `codeToolMissing`，所有无防火墙节点会每 30 秒报错重试，且卸载直接失败。`Leftovers` 缺 `nft` 时必须只跳过删表，继续关本 Agent 打开的转发开关并删状态目录。
2. **`setForwarding(false)` 失败不能在 `Leftovers` 里吞掉**：`apply` 里的 `closeForwarding`（`firewall.go:297-300`）在失败时打警告并返回 `""`（成功），靠保留在 `state.json` 里的 `ForwardingOpened` 等下轮目标再试——并且 `placed(ctx, [])` 在过滤仍开、仅撤掉最后一条转发时也会调它，ADR 0110 不要求为此把整份过滤目标标失败。而 `Leftovers` 做完立刻 `os.RemoveAll(StateDirectory)`：若关开关失败也返回成功，就会删掉 `state.json`、永久失去 `ForwardingOpened` 记录，让 `ip_forward` 卡在打开状态不再重试。因此 `Leftovers` 在关开关失败时必须返回错误、保留 `state.json`。
3. **`forget` 失败与状态写盘策略不同**：`apply` 长期保留 `state.json`，把清失败的旧目标留在 `Stale` 跨重启重试（`TestCleaningOldConnectionsIsRetried`）；`Leftovers` 紧接着要删除整个状态目录，不应在删除前反复写盘（更不能在原本没启用过防火墙的节点上新建 `StateDir`），`forget` 保持尽力而为避免 netlink 异常永久卡死卸载；状态文件损坏时（`!known`）仍应删表与删目录。
4. **执行顺序值得统一**：两处统一为“删表 → 清旧转发连接 → 仅当 `ForwardingOpened == host.boot()` 时关转发开关”（`Leftovers` 最后删状态目录）。先删表再清连接跟踪能避免新包在删表前重建 DNAT 条目；若最后关转发开关失败，表已删而 `state.json` 仍在，后续重试幂等安全。

**建议做法**：参考同仓 `ratelimit` 的现成模式（`ratelimit.go:227-264` 与 `host.go:53` 共用跑在 `runner` 接口上的 `cleanup`，不让 `Leftovers` 假造运行态结构体）：

- 在 `firewall` 包内把跑在 `host` 接口上的原子步骤（删表、清理一组转发的旧连接、按 `ForwardingOpened == host.boot()` 关转发并返回 `error`）收成共用函数或方法，同时把 `leftovers.go` 的 `cleanup` 改为接收 `host` 接口与 `missing func() bool`。
- `apply` 与 `Leftovers` 各自保留上述正确的 `missing`、写盘和失败处理策略，状态路径复用同一个辅助函数。
- 用 `fakeHost` 为 `Leftovers` 补齐测试：Docker 原已开启不关、Agent 自开则关、重启后 `boot_id` 变化不关、缺 `nft` 仍关转发并删目录、关转发失败返回错误且保留 `state.json`、损坏 `state.json` 仍删表删目录。

---

### F3 “3x-ui 入站收 TCP 还是 UDP”：读面板与下判断放在一处（成立，建议做）

**现状核实**：`xui/snapshot.go:165-183` 的 `Panel.Inbounds` 不碰 `p.mu` 也不碰 `p.state`，整个 `internal/modules/xui` 只有它引用 `internal/xray/accesslog`（`panel_test.go` 也无引用）。`internal/xray/accesslog` 本身已直接面向 3x-ui（`3xipl-ap.log` 等），引入只依赖标准库的 `internal/panel` 无循环、不违反模块隔离；`internal/app/modules.go:192` 改为直接传 `client.Inbounds` 即可删掉该浅适配器并去掉 `xui → accesslog` 依赖。

**澄清一点风险表述**：`FINDINGS.md` 提到“若 3x-ui 挪动 `network` 字段……测试喂原样设置”。需要注意，手写 3x-ui JSON 夹具的 Go 单元测试**防不住上游 3x-ui 改字段**（那是靠 `panel.TestedVersion` + `node.software` 告警及升级 3x-ui 时实机验收来防）；它防住的是**我们自己改动代码时把“从 JSON 提字段”与“判 tcp/udp”两半改脱节**。即便如此，F3 改动极小、净删一层浅转发并消掉一处跨包依赖，依然值得做。

---

### F4 去掉只转手的 `ipwatch.Reporter`（成立，顺手做）

**现状核实**：`ipwatch/module.go:53-74` 确为纯转手包装，也是全仓唯一给 `module.Reporter` 另包 struct 的模块。让 `Monitor` 直接实现 `module.Reporter`（`Run` 参数改用 `module.Publish`、`NotifyControlReady` 改名 `ControlReady`、新增 `UpdateSafe`）干净无风险。

**补充漏列文件**：`FINDINGS.md` 文件列表漏了 `internal/modules/ipwatch/monitor_test.go`（第 145 行调 `NotifyControlReady`，第 184、205 行调 `(Reporter{Monitor: ...}).UpdateSafe()`），一并更新即可。

---

## 2. 第 3 节“看过但丢掉的”逐项复核

17 项里 **16 项同意丢掉**，理由与代码吻合（顺手更正一个小数字：第 7 项里当前 `Desired` 模块是 **4 个**——`xui`、`routing`、`ratelimit`、`firewall`，见 `internal/app/modules.go:185, 187, 205, 214`——不是 5 个，不影响“不动 `module.Desired`”的结论）。

**唯一判断依据有误、建议重新权衡的项：第 15 项（“残留清理在候选版本被接受前就运行，而 Runner 旧脚本在提交后才删”）**

- `FINDINGS.md` 给出的丢弃理由是“只在主人恰好那几分钟内回退时提前生效”。对照 `internal/daemon/run.go:21, 95-140`、`internal/transport/client.go:122-149` 与 `internal/app/modules.go:146-153, 227-231` 核实，这一判断不准确：
  1. 候选版本回退不是手动操作，而是**在 45 秒（`CandidateTimeout`）内没收到 `hello.accepted` 时自动退出，由 systemd 拉回旧 slot**。
  2. `client.Run` 启动时会立刻运行全部 `runtime.workers`（包含 `m.leftovers`），在候选尚未激活（`committed` 尚未关闭）前就已执行清理。其中 `ratelimit.Leftovers` 和 `diagnostics.NewSweeper` 都是瞬时状态，但另外两项会直接删持久化状态或现行防护：
     - **`connectionrecords.Leftovers`**：立即 `os.RemoveAll(Directory(stateDir))`。若本次配置更新关闭了 `connection_records`，而候选因 Cloud 瞬断/重启或新版本握手异常超时回退到仍开着该模块的旧 slot，磁盘上未确认的记录队列与 `state.json` 已被清空，旧 slot 重启后**无缺口静默丢失**（触及一级边界）。
     - **`firewall.Leftovers`**：立即删 `inet akastr_firewall`、关转发开关并删 `StateDir/firewall/state.json`。若本次配置更新关闭了 `firewall`，而候选因 Cloud 不可达超时回退到仍开着防火墙的旧 slot，旧 slot 重启时既无表也无 `state.json`，在 Cloud 恢复前落地机**失去防护且转发中断**。
- **权衡（按 `AGENTS.md` 三级标准）**：
  - **发生概率确实很低**：纯升级 Agent 版本（模块开关不变）不会触发；只有“改配置关闭 `connection_records` 或 `firewall`”且恰好在刚完成 `/internal/agents/maintenance` 后的 45 秒内无法拿到 `hello.accepted` 时才命中。
  - **但修起来极简单（约 15 行，不加新抽象）**：`daemon.Run` 已有 `committed chan struct{}`（非候选启动与重装时立刻关闭，正常启动零延迟）。只需让模块关闭类 `Leftovers`（`rate_limit`、`connection_records`、`firewall`；`diagnostics.NewSweeper` 不碰持久状态且本就应尽早停孤儿单元，继续立即可跑）在首次清理前等 `<-committed`（候选正常只需等不到 1 秒；旧防火墙不会挡住 Cloud，否则旧进程本就拉不到这次配置更新）。
- **建议**：不强行扩进必做项，写 SPEC 前请主人直接定夺——**顺手作为一个独立小提交补上**（与 `RemoveStaleAssets` 的“提交后再删”语义对齐），或**明确接受这一极窄窗口**。

---

## 3. 全仓扫描：有没有漏掉更值得做的？

通读 `AkastrAgent` 当前全部非测试代码（`cmd/akastr-agent`、`internal/app`、`daemon`、`transport`、`desired`、`operation`、`lifecycle`、`layout`、`state`、`config`、`identity`、`install`、`update`、`panel`、`xray/*`、`hostroute`、`sockdiag`、`netpolicy` 以及全部 12 个 `internal/modules/*`）后的结论：

- **没有漏掉比 F1–F4 更值得做的架构整理项。** 上轮（`v1.30.2`）整理加上近期新增的 `software` 模块、Go 内置卸载与统一 `leftovers` 清单，整体分层与单向依赖保持得很干净。
- 顺手附一条极小备忘（不构成架构项，不建议为此单开改动）：`internal/modules/firewall/conntrack.go:126-130` 的 netlink `Recvfrom` 循环未像 `internal/sockdiag/sockdiag.go:88, 124` 那样跳过 `EINTR`；因 `apply` 会保留在 `Stale` 重试、`Leftovers` 尽力而为，影响极小，若改 F2 时顺手扫到或忽略均可。

---

## 4. 下一步写 SPEC 前建议向主人确认的三点

1. **F1**：同意将 `compact()` 写盘失败阻断 `append()` 一并纳入不变量，保留“写盘期间并发确认”行为测试；实施前顺手核对是否已满足删除 `.queue.jsonl.new` 兼容代码的条件。
2. **F2**：按“共享 `host` 原子步骤与执行顺序，保留 `apply` 与 `Leftovers` 各自缺 `nft`/写盘/失败策略”实施，不强行统一失败处理。
3. **第 3 节第 15 项**：模块关闭类 `Leftovers` 等待 `committed`（约 15 行独立小改动）是否顺手纳入，还是明确接受该极窄回退窗口。
