# Akastr Agent 协议 `2026-11-01.v12`

AkastrCloud 提供 HTTPS enrollment endpoint 和仅供 Agent 主动连接的 WSS 控制路由。每个 JSON envelope 必须且只能包含 `protocol`、`message_id`、`type`、`sent_at` 和 `body`；text frame 最大 1 MiB。未知字段、未知 message type、未知上报 kind、binary frame、无效 UUID 和未来协议版本均会失败关闭；Agent 收到的消息、模块配置与目标中，必填字段为 null 视同缺失。

## Enrollment 与身份认证

主人先在 AkastrCloud 后台创建持久节点并填写全部参数。后台签发 32-byte canonical base64url 机器 token，以 token 和节点 UUID 加密 `akastr-agent-bootstrap.v4` 信封中的节点配置（格式见下节），并生成版本化一键命令。Agent 以节点 UUID 和机器 token 从 `POST /internal/agents/bootstrap` 获取 nonce/ciphertext，在本机认证解密，并把这份明文原样保存为 root-only 的 slot 配置；Agent 没有第二种配置格式。

`POST /internal/agents/enroll` 请求必须且只能包含 `machine_token`、raw 32-byte `public_key`、当前批准的语义化 `agent_version`、正整数 `configuration_revision`。版本必须精确等于 Cloud 当前批准 release，revision 必须精确等于节点的 desired revision，否则分别返回 `agent_release_required` 或 `agent_configuration_stale`。每次安装都生成新的 Ed25519 keypair；注册成功即以新公钥替换该节点原有公钥，把 applied revision 推进到 desired revision，并断开既有 WSS。Agent 只在注册成功后才写入新 identity 并切换本机部署，注册失败时原部署继续运行；重跑同一安装命令即可修复。主控在该节点存在 pending、offered 或 accepted command，或有进行中的换 IP 时，以 `agent_node_busy` 拒绝注册。

机器 token 是长期安装凭据，不是 WSS bearer，Agent 不在磁盘上保存它。主控只保存 SHA-256 hash、认证加密的可恢复 token 和密封 bootstrap。HTTP ChangeIP 可含 `source_command`（最多 8192 字符），保存 Cloud 已解析校验的编辑原文，仅供回填，不作为 shell 执行；缺少该字段的既有配置仍有效。配置更新保持节点 ID、机器 token 和 identity 不变；后台添加和编辑共用完整配置，省略的模块即关闭，空字符串不表示保留；停用的节点不能修改配置。主控在一个事务中解封并比较完整配置，无变化不推进 revision、不打断连接；真实变更才递增 desired revision 并重新密封 bootstrap，随后断开业务连接；新 revision ready 前禁止 preflight、command 创建与 offer。主人可重新显示安装命令（写审计），也可轮换 token；轮换只接受当前 bootstrap v4，并在一个事务中更新 token hash、可恢复密文和 bootstrap 密文。删除节点会永久删除身份、bootstrap 和已完成 command 记录；存在未完成 command 或进行中的换 IP 时拒绝删除。节点永久丢失且遗留 accepted command 时，主人可显式将其记录为执行结果未知，并撤销旧 identity、终结同节点其他未接受 command 后把节点重置为 pending；机器 token 与密封 bootstrap 保留，供重装机器注册新 identity。主控不会自动超时放弃 accepted command。

## 节点配置与模块

节点配置是 UTF-8 JSON：`schema_version=5`、正整数 `configuration_revision`、`agent_id`、`name`、`control_endpoint` 与 `modules`。`modules` 的每个键是一个启用的模块，缺少的键就是关闭；Agent 拒绝未知模块、模块内的未知或缺失字段。当前模块：

| 模块 | 字段 | 作用 |
|---|---|---|
| `ip_watch` | `interval_seconds`（10–300）、`ipv6` | 上报 `ip.address` 与 `changeip.unchanged` |
| `changeip` | `provider=http_bearer` 加 `url`、`bearer_token`、可选 `source_command`；或 `provider=command` 加 `program`（不带参数运行） | 执行 `changeip.execute`；需要 `ip_watch` |
| `ipquality_runner` | 无字段（`{}`） | 执行 `ipquality.execute` |
| `xray` | 无字段（`{}`） | 按目标状态运行本机的 Xray：入站、账号、出站与规则、IPv6 转发、版本；上报 `xray.status` 与 `xray.outbound_health`，回答 `xray.log`（见 [`xray`](#xray)） |
| `rate_limit` | 无字段（`{}`） | 按目标状态限制受管用户的下载；需要 `xray` |
| `connection_records` | 无字段（`{}`） | 上报 `connection_records.batch`；需要 `xray` |
| `diagnostics` | 无字段（`{}`） | 回答 `diagnostics.run`：在只读沙盒里运行诊断脚本（见[诊断](#诊断)） |
| `firewall` | 无字段（`{}`） | 按目标状态筛选发往本机的入站并做端口转发，上报 `firewall.status`；节点上须有 `/usr/sbin/nft`（见 [firewall](#firewall)） |
| `metrics` | 无字段（`{}`） | 每分钟上报 `metrics.sample`：机器的运行状态与网卡流量计数（见[上报与回执](#上报与回执)） |

Agent 只检查模块自身与技术依赖（`changeip` 需要 `ip_watch`，`rate_limit` 与 `connection_records` 需要 `xray`）；除此之外模块可任意组合；Runner 可以有多台，由 Cloud 分配检测，每台同时只派一条。节点做什么由 Cloud 自己保存的配置决定，Agent 不再回报能力清单：Cloud 只向已按包含该模块的配置完成 hello 的节点派发它的命令。新增能力只增加一个模块键，以及它的命令类型、目标状态、上报 kind 或查询消息；配置与程序总是一起更新，旧节点收不到新模块的配置，所以不需要改协议版本；改变已有消息的含义才需要新协议版本。

enrollment HTTPS 地址由 WSS 地址确定：`wss://<host>/internal/agents/ws` 对应 `https://<host>/internal/agents/enroll`。客户端不提供关闭 TLS 校验或绕过主机名校验的选项。

WSS 连接 query 中包含 `agent_id`。AkastrCloud 发送 `auth.challenge`，其中 nonce 为 32 bytes、有效期为 15 秒；有效期只由主控用自己的时钟判断，Agent 不用本机时钟复核，两边时钟相差不影响认证。Agent 对下面这些 UTF-8 行签名，末尾没有换行：

```text
akastr-agent-auth-v1
<agent_id>
<challenge_id>
<nonce>
<issued_at exactly as received>
<expires_at exactly as received>
```

Agent 发送 `auth.response` 并收到 `auth.accepted` 后发送 `agent.hello`；hello 必须且只能包含语义化 `agent_version` 与本地正整数 `configuration_revision`。版本不得低于密封 bootstrap 的最低版本，也不得高于 Cloud 当前批准 release，并须精确匹配 desired revision。校验后 Cloud 原子推进尚未收敛的 applied revision 与版本，按自己保存的该 revision 配置记下节点运行的模块，再返回 `hello.accepted` 并使连接进入 ready。不满足时 Cloud 以 close code `4001`（reason `agent update required`）关闭连接，Agent 随即检查更新。相同节点的新认证连接会替换既有连接。

## 更新检查

`POST /internal/agents/maintenance` 是唯一的更新通道。它独立于 WSS 业务协议，因此业务协议升级后，旧 Agent 仍能取得新版本。请求必须且只能包含 `agent_id`、`agent_version`、正整数 `configuration_revision`、`error_code`（空字符串，或 1–64 位小写稳定错误码）、32-byte `nonce`、`sent_at` 与 64-byte Ed25519 `signature`；只接受 active identity，时间与主控相差超过五分钟即拒绝。签名文本为以下 UTF-8 行，末尾没有换行，时间保持 Agent 发送的原文：

```text
akastr-agent-maintenance-v2
<agent_id>
<agent_version>
<configuration_revision>
<error_code>
<nonce>
<sent_at>
```

响应严格为 `akastr-agent-maintenance.v2`，必须且只能包含 `schema`、`status`（`current|busy|update_available`）、批准的 `version`、固定 GitHub release 地址 `binary_url` 与 `binary_sha256`、desired `configuration_revision` 和 `configuration`。版本与 revision 都和请求相同时为 `current`；否则节点已开始的工作未结束时为 `busy`，即存在已 accepted 的 command，或其 command 已被接受或已终结、仍在等待 IP 核对的换 IP；尚未送达或未被接受的 command 不阻止更新，因为节点更新完成前它们本就无法送达，更新后重新下发。其余为 `update_available`。只有 `update_available` 且 revision 变化时，`configuration` 才是完整的节点配置（与 bootstrap 明文相同），其他情况为 `null`。主控不返回更低版本或更低 revision；Agent 版本高于批准版本时返回 409 `agent_release_required`。`error_code` 是本节点上一次未能应用目标的原因，主控把它记为节点的最近更新状态。签名与响应样例由双方测试共用，见 `internal/protocol/testdata/agent-protocol-v12.json`。

Agent 每 60 秒检查一次，并在业务连接每次结束或进入 ready 时立即检查。发布新版本会重启 Cloud 后端，所有连接断开重连，节点因此立即发现新版本；保存配置后主控断开该节点，节点重连时 hello 被拒绝，同样立即检查。

发现 `update_available` 后，Agent 把目标程序（复用 SHA-256 一致的本地文件，否则从 `binary_url` 下载并核对）与配置写入非活动 slot，再调用候选程序：`version` 必须输出目标版本，`prepare --config <slot>/config.json --agent-id <id> --revision <n>` 必须成功（Runner 在此取得固定版本的 IPQuality 脚本）。本地没有进行中的 operation 或 ChangeIP 核对时，Agent 先持久记录一次尝试，再以 `run --config <slot>/config.json` 原地替换进程。候选程序按普通流程连接，收到 `hello.accepted` 后先取得与安装器共用的锁，把 `current` 原子切到自己的 slot，再处理任何业务消息；重装正在进行时取锁失败，候选按切换失败退出；45 秒内未被接受、启动失败或切换失败时记录原因并退出，systemd 重新启动仍指向旧 slot 的 `current`。同一目标连续失败两次后暂停，六小时后自动再试一次；新版本、新配置或重跑安装命令都重新开始计数。

本节请求、响应与 `version`、`prepare`、`run` 三个 CLI 是跨版本稳定契约：旧 Agent 依靠它们升级到新 Agent。修改它们须按 Cloud ADR 0024 单独批准，并说明已部署节点的迁移方式。

## Operation

`operation.offer` 包含：

- `command_id`：稳定 UUID，也是执行幂等键与本地 journal key；
- `command_type`：runtime 只接受启用模块已登记的 `changeip.execute`、`ipquality.execute`；
- `payload_version=1` 与对应类型的严格 payload；
- `not_before` 和 `expires_at`。

Agent 在进程没有准备替换为更新候选时发送 `operation.accepted`；Cloud 只在 `not_before` 到达后才 offer 并自行判断过期，Agent 不用本机时钟复核这两个时间，但该消息只发起持久化握手，不代表本地已经获得执行权。主控只会在未过 `expires_at` 的 offered command 上首次建立 accepted；已经 accepted 的 command 即使原窗口已过仍返回 `operation.accepted_ack accepted=true`，从未 accepted 的过期 command 返回 `false`。Agent 只有收到 `true` 才调用本地已配置 provider，此后不再用本地时钟复核原 offer 截止时间。终态先持久化，再释放 operation lease 并通过 `operation.result` 发送；AkastrCloud 只接受数据库状态已经是 `accepted` 的首个终态，在数据库事务和下游事件接纳成功后发送 `operation.result_ack`。

已被主控接受的 command 不因原 `expires_at` 自动终结。节点重连时以及连接期间每 30 秒，主控继续发送相同 offer，并以 accepted ack 恢复执行权；这覆盖主控已提交 acceptance、但 ack 尚未到达节点便断线的窗口，也让节点已完成却未送达的结果在一个周期内重放。active ChangeIP journal 一律收敛为 `change_trigger_unknown`，recent 记录重放原终态，两者都不会再次执行 provider；首次 accepted ack 后尚无 journal 的 command 才开始一次本地执行。主控从未 accepted 的过期 command 不会获得执行权。

offer 和 result 都可能重复。相同 `command_id` 的本地终态只会重放，不会再次执行。

每种 command 属于一个本地 exclusive group（`changeip.execute` 为 `target-network`，`ipquality.execute` 为 `ipquality-runner`）。组内已有另一条 command 在执行时，新的一条不执行、不写入本地 journal，直接以 `failed`、code `operation_busy` 和该类型的结果字段回复；连接与进程照常，Cloud 按普通失败处理。Cloud 正常不会这样派发。payload 不得选择 program、argv、shell fragment、文件或任意 URL。凭据只允许下面列出的 IPQuality 临时登录，不得将面板账号密码放入 offer。

### `changeip.execute`

payload 只包含 `expected_ipv4`。Agent 在调用 provider 前观察当前公网 IPv4：不匹配时返回 `stale_expected_ipv4`，不执行 provider。Agent 先持久化 command 与该旧 IP 的核对状态，再调用本机固定 provider；固定程序的 stdout/stderr 不进入协议或日志。

HTTP API provider 只把状态码 `200` 作为明确成功；真实非 `200` 或请求建立前失败是明确失败。固定程序 provider 以退出码 `0` 为明确成功、程序自己返回的非零退出码为明确失败；被信号终止视为结果未知。明确成功返回 `change_triggered`；请求可能已送达但响应、进程或 WSS 因断网中断时返回 `change_trigger_unknown`。两种成功终态都只包含触发前 IPv4，不宣称地址已经变化，也不会重发 provider。`http_status_not_200` 的结果另含 `provider_reply`：`HTTP <状态码>` 加服务商回复正文的前 300 个字符（去掉 bearer token，控制字符与连续空白合成一个空格，截断时以 `…` 结尾，正文为空时只有状态码），供主人排查；其他结果没有这个字段。其他对外稳定 code 包括 `http_status_not_200`、`request_failed`、`stale_expected_ipv4`、`ipv4_observe_failed`、`start_failed`、`exited_nonzero` 和 `reconciliation_state_failed`。

### `ipquality.execute`

payload 只包含 `expected_ipv4`、`proxy_port`、`proxy_username` 和 `proxy_password`；结果中的 `script_version` 由 Runner 报告实际执行的固定脚本版本。Runner 直接把 `expected_ipv4` 作为 SOCKS5 地址，不存在另一个 hostname/IP 或目标 ID 字段。登录来自目标节点上用于 IP 检测的 `mixed` 入站，由 Cloud 在 offer 时解密放入；Runner 只在本次执行的内存中使用，不写入配置、操作日志或普通日志，Cloud 也不把 payload 存入数据库。
Runner 同一时间只执行一个 command，Cloud 只把检测派给空闲的 Runner：派出 60 秒仍未接单，Cloud 把这条 command 记为过期，另派给下一台；接单后 20 分钟仍无结果，Cloud 判这次检测失败，此后送达的结果仍返回 `persisted=true` 的 ack，只结束这条 command。每次执行前都重新校验脚本 SHA-256，通过 SOCKS5 做 IPv4 preflight，随后以固定参数执行：

```text
/bin/bash <script_path> -4 -n -x <local_socks5_relay_url>
```

本地 relay 只监听 `127.0.0.1` 的随机端口，并使用 payload 中的登录连接上游 SOCKS5。脚本结束后 Runner 再做 postflight；代理地址改变、预期 IPv4 过期或 checksum 不一致都会失败。

只有输出中最后一个精确来源 `https://report.check.place/...`、无用户信息和显式端口、不超过 1024 字节的 URL 加成功 postflight 才是 `report_ready`，即使官方 IPv4-only Bash 进程返回非零；非零且无报告 URL 是 `script_failed`。输出上限为 2 MiB，超限返回 `script_output_too_large`。

## 目标状态

Operation 只用于不能重复执行的一次性动作。Cloud 拥有、经常变化、可以反复应用的设置（入站与账号、防火墙规则等）用目标状态：Cloud 按 `(module, key)` 下发完整目标，Agent 反复对齐。

| 方向 | type | body |
|---|---|---|
| Cloud → Agent | `state.put` | `module`、`key`（1–128 位 `[A-Za-z0-9_.-]`）、`version`（1 到 2^53−1，同一节点的同一 `(module, key)` 永不重复使用，即使该 key 曾退役后重新出现）、`state`（JSON object） |
| Cloud → Agent | `state.keys` | `module`、`keys`（该模块当前完整的 key 列表，不重复） |
| Agent → Cloud | `state.status` | `module`、`key`、`version`、`error_code`（空串表示节点已处于该版本的目标；否则为稳定错误码） |

- 每次连接进入 ready，Cloud 先为每个 key 发送当前 `state.put`，再发送 `state.keys`；之后目标变化即发 `state.put`，key 集合变化时再发 `state.keys`。同一连接上的消息有序，后到的 `state.put` 取代先前的。
- Agent 只在内存中保存目标。进程启动后，在收到某模块的第一条 `state.keys` 之前不应用该模块，避免用不完整的集合删除仍被需要的东西；`state.keys` 未列出的 key 立即退役，模块应移除它拥有、却没有任何目标指名的东西。
- Cloud 退役一个 key 时，先下发该 key 的“空”目标（`xray` 的 `inbound.*` 为 `{}`），收到该版本无错误的 `state.status` 后才把它移出 `state.keys`，因此 Cloud 能确认节点上的东西已清理。
- 未启用模块的 state 消息、格式错误的消息结束连接。模块拒绝的目标不取代该 key 原有的目标，并以 `target_invalid` 回报；该 key 此前没有可用目标时，它覆盖的东西保持原样，不当作已退役而清理。
- Agent 在变化后约 2 秒、此后每 5 分钟以及失败后（某个 key 失败，或不属于任何 key 的清理失败）按 30 秒起、最多 5 分钟的退避重新应用，并在 `(version, error_code)` 与本会话上次发送的不同时发送 `state.status`；Cloud 只记录 version 等于当前版本的状态；version 不重复使用，所以退役前仍在途中的旧状态不会被当成新目标的结果。Agent 不为已退役的 key 发送状态。`state.*` 没有回执：丢失的消息由下一次 ready 时的全量重发补上。
- 目标状态不阻止 Agent 更新：重复应用同一目标不改变结果。

### `xray`

Agent 自己管理一份官方 Xray：独立的系统服务 `akastr-xray.service`，整份配置由 Agent 用下面的目标加上固定设置合成。Cloud 不发送 Xray 配置原文（出站除外），目标里没有的东西 Agent 不猜。3x-ui 与这个模块无关：Agent 从不启动、停止或改动 `x-ui`。

一台节点四种 key：

| key | 内容 | 何时存在 |
|---|---|---|
| `release` | Xray 与规则数据文件的版本 | 模块开着时一直在 |
| `routing` | 整台节点的出站与规则 | 模块开着时一直在 |
| `forwards` | 经 Xray 的 IPv6 转发 | 模块开着时一直在 |
| `inbound.<入站编号>` | 一个入站和它的全部账号；编号是 Cloud 的入站 UUID（小写） | 每个入站一个，最多 64 个 |

`{}` 是 `inbound.*` 的空目标，表示这个入站和它的账号都不要了，其他 key 不接受 `{}`。除此之外每份目标的字段都必须出现，不认识的字段让整份被拒（`target_invalid`）。Cloud 先向全部节点发 `inbound.*`，再发其余目标，`state.keys` 在本模块全部目标之后。

**`inbound.<入站编号>`**

| 字段 | 含义 |
|---|---|
| `kind` | `vless_reality`、`ss2022`、`mixed` |
| `port` | 1–65535，监听全部 IPv4 与 IPv6 地址 |
| `enabled` | false 时不监听，账号的计数保留 |
| `settings` | 随 `kind` 不同，见下 |
| `users` | 账号，最多 2000 项；`mixed` 必须是空数组 |

| `kind` | `settings` 必须且只能包含 |
|---|---|
| `vless_reality` | `target`（`主机:端口`）、`server_names`（1–16 个域名）、`short_ids`（1–16 个，各为 0–16 位、偶数位的小写十六进制）、`private_key`（32 字节，无填充 base64url） |
| `ss2022` | `method`（`2022-blake3-aes-128-gcm` 或 `2022-blake3-aes-256-gcm`）、`password`（按 method 的 16 或 32 字节标准 Base64）、`network`（`tcp`、`udp` 或 `tcp,udp`） |
| `mixed` | `username`、`password`（各 1–255 个字符，不含控制字符）；只收 TCP |

`users` 每项必须且只能包含：

| 字段 | 含义 |
|---|---|
| `email` | `ak-` 加 1–61 位小写字母或数字；同一节点的所有入站里不重复。`ak-r` 开头的是前置账号，`ak-t` 开头的是反向隧道账号 |
| `credential` | `vless_reality` 为 UUID；`ss2022` 为按 method 的 16 或 32 字节标准 Base64；同一入站内不重复 |
| `flow` | 空串，或仅 `vless_reality` 的 `xtls-rprx-vision` |
| `enabled` | Cloud 的业务启停（到期、额度、上限、手动停用都在 Cloud 计算）。false 的账号不写进 Xray，计数保留 |
| `reverse_tag` | 反向隧道账号为它的出站标签：`ak-t-` 加 1–100 位小写字母、数字或 `-`，只用于 `vless_reality`，不重复；其他账号为 null。有标签的账号只能建隧道，不能当代理用 |

`ss2022` 入站没有任何 `enabled` 的账号时，Agent 不监听它：用户列表为空时 Xray 会退回单用户模式，凭 `settings.password` 就能连，而每位客户的链接里都有这个密码。

**`routing`** 必须且只能包含三项：

| 字段 | 含义 |
|---|---|
| `default_outbound` | 没有规则命中时的出站：`direct` 或 `outbounds` 里的某个标签 |
| `outbounds` | Cloud 拥有的出站，每项必须且只能包含 `tag`（`ak-o-` 加 1–100 位小写字母、数字或 `-`，不重复）与 `config`（一个 Xray 出站对象，必须有 `protocol`，不得有 `tag`）。Cloud 让标签随内容变化，标签相同即内容相同 |
| `rules` | 按生效顺序的规则。条件字段 `inbounds`（入站编号）、`users`（账号的 `email`）、`sources`（来源地址）、`domains`、`ips`（目标地址）、`protocols`（数组）与 `ports`、`networks`（Xray 的字符串写法），可省略但至少有一项；`outbound` 必填，只能是 `direct`、`blocked`、`outbounds` 里的标签，或本节点某个账号的 `reverse_tag` |

没有出站和规则时是 `{"default_outbound":"direct","outbounds":[],"rules":[]}`。条件的内容（geosite 类别、端口写法等）由 Xray 判断。规则引用了此刻没有监听的入站时照常写入，只是不会命中；引用了此刻没有账号的 `reverse_tag` 也照常写入，与对端没连上一样：命中的连接直接断开，不改走默认出站。

**`forwards`** 只含 `forwards`：最多 64 项，每项必须且只能包含 `protocol`（`tcp`/`udp`）、`port`、`to`（公网 IPv6 单个地址，规范写法）、`to_port`；同一 `protocol` + `port` 只能出现一次。Agent 用 Xray 的 tunnel 入站实现，直接去目标，不经过 `routing` 的规则，也不开流量探测。本机端口的放行在 [`firewall`](#firewall) 的目标里。没有转发时是 `{"forwards":[]}`。

**`release`** 必须且只能包含：

| 字段 | 含义 |
|---|---|
| `xray_version` | `主.次.修订`，不带 `v` |
| `xray_sha256` | 官方 `Xray-linux-64.zip` 的 SHA-256，64 位小写十六进制 |
| `geodata_version` | Loyalsoldier `v2ray-rules-dat` 的发布标签 |
| `geoip_sha256`、`geosite_sha256` | 该发布里 `geoip.dat`、`geosite.dat` 的 SHA-256 |
| `restart_seq` | 非负整数；比节点已执行的大时重启一次 Xray 并记下。节点没有记录时只记下，不重启 |

下载地址由 Agent 按版本拼出，固定在 GitHub 的 `XTLS/Xray-core` 与 `Loyalsoldier/v2ray-rules-dat`，不接受别的网址。

**固定设置**，不由 Cloud 下发：`direct` 为 freedom，先 IPv4、域名没有 IPv4 才用 IPv6；`blocked` 丢弃；路由 `domainStrategy` 为 `AsIs`；`vless_reality` 与 `ss2022` 开流量探测（`http`、`tls`、`quic`，`routeOnly`），并开 TCP 保活（闲置 60 秒起探测，每 30 秒一次）；按用户统计流量；关闭内核直传，Vision 的下载随传随计；访问日志开启、不掩码地址；控制接口是本机 socket，权限 `0600`。

**应用一次改动**

- 合成整份配置，核对端口，交给将要运行它的同一个 Xray 程序测试，存成下次启动用的配置，再热更新运行中的 Xray，最后读回核对。
- **端口由 Agent 自己查**：目标之间重复，或被 Xray 以外的程序占用，都不应用。同一端口加第二个 TCP 入站时 Xray 会报告成功，连接随机落到其中一个。
- **测试不通过时**，先用上次可用的 `routing` 与 `forwards`（Agent 重启后从存好的配置里取）配上新的 `inbound.*` 再试一次；通过就应用它，只有 `routing`、`forwards` 中变了的 key 报 `xray_config_rejected`。一条写错的分流规则因此挡不住开通、到期和停用。仍不通过就整份不用，继续运行原来的配置，没有生效的 key 都报错。
- **顺序**：先加出站，再整表替换规则，最后删不要的出站。删除账号、入站或出站会断开正在用它的连接；其他账号和入站不受影响。
- **重启**只用于更换版本或数据文件、固定设置变化、`restart_seq` 增加，以及读回核对不上。核对不上时先报 `xray_apply_failed`，下一次应用仍不上才重启；同一份目标最多为此自动重启一次，仍不对就停下，报 `xray_restart_failed`，直到目标变化或 Xray 又被重启过。
- 读不到 Xray 是否在运行时什么都不做，报 `xray_apply_failed`：它可能正在服务所有客户。
- 还没有可用的 Xray 程序（正在下载）时，这些 key 暂不回报状态。

**第一次启动**：程序下载并核对、配置测试通过后，如果端口还被别的程序占着，`xray.status` 为 `waiting`，相关 key 报 `xray_port_taken`；Agent 每 2 秒查一次，全部空出来就启动。启动之后服务由 systemd 照看，从存好的配置启动，不依赖 Agent 和 Cloud。

**更换版本**：下载不计入“应用”的时限，断了从断点继续；核对校验值后，用新程序和新数据文件测试现有配置，再替换并重启。20 秒内进程在运行、控制接口应答、应监听的端口都在监听，才算成功；否则换回上一版，报 `xray_rolled_back`，在 `release` 的内容变化之前不再试。新程序测试时就不接受现有配置的，不更换，报 `xray_config_rejected`。上一版一直留在本机。

**计数**：客户用量与公平使用判定的唯一来源。节点为每个账号保存 `counter_id`（随机 UUID）、只增不减的 `up` / `down`、上次从 Xray 读到的值，以及当时 Xray 进程的启动时间（`/var/lib/akastr-agent/xray/traffic.json`）。

- 每分钟读一次 Xray 按用户的计数，只读不清零：同一个 Xray 进程加“这次 − 上次”，进程换过就加这次的全部。Agent 主动重启或停用 Xray 之前、以及自己停止时（机器关机时它先于 Xray 停止），先读一次并存盘；存不了盘就不主动重启。
- 先存盘，后上报：`xray.status` 里的只能是已经写进磁盘的值。
- 新条目在账号写进 Xray 之前建好，从 Xray 那一刻的读数起算（没有就是 0），`up` / `down` 从 0 开始：Xray 不会清掉被删账号的计数。目标里不再有的账号，从 Xray 删除后删掉它的条目。计数文件丢失或损坏时，全部账号按新条目处理，换新的 `counter_id`，不停机。
- Cloud 在一个事务里：`counter_id` 与库里相同，更大的值加差值并存下，不更大的不理会也不存；不同或库里没有，加这次的全部并存下。清零（每月重置等）只在 Cloud 做，不通知节点；清零后第一次有增长的上报只存值，不加用量；读不到 Xray 的计数时节点重报旧值，不算有增长。

**关闭与卸载**：关掉模块后，Agent 停止并停用 `akastr-xray.service`，之后不再启动它；配置、程序与计数留在本机，再打开时接着用。卸载 Agent 时一并删除。

**错误码**

| 错误码 | 含义 |
|---|---|
| `xray_not_installed` | 节点上没有 `akastr-xray.service` 或它的目录，须重跑安装命令 |
| `xray_port_taken` | 这个 key 的端口与别的 key 重复，或被别的程序占用 |
| `xray_config_rejected` | Xray 不接受这份设置 |
| `xray_apply_failed` | 热更新没完成，或读回仍不一致；会自动重试。因为同一轮里别的 key 有错而没能生效的 key 也报它 |
| `xray_restart_failed` | 重启后没有恢复，或仍与目标不一致；不再自动重启 |
| `xray_download_failed` | 下载失败，或校验值不符（文件不使用）；会自动重试 |
| `xray_rolled_back` | 新版本没能启动，已换回上一版 |

错误码只说是哪一种；具体原因（哪个端口、Xray 的原话）写在 `xray.status` 的 `reason` 里，密码、私钥与账号凭据先遮住。

**访问日志与连接账本**：开启 `xray` 后，Agent 跟读自己所管 Xray 的访问日志；行里的入站标签是 Agent 自己写的，写明了端口与网络，每行得到“入站端口 + 来源地址:端口 → email”。经过中转时，来源是中转机的地址，每条用户连接对应一条中转连接。Agent 每 0.25 秒读一次日志新行，同时每 0.5 秒向内核读一次本机 TCP 连接，并接收内核的连接关闭通知，把日志行对到连接上：一行只认领在它写下时已经建立、尚未关闭、也还没有归属的连接，恰好一条时绑定，绑定后直到连接关闭都不改。唯一的例外是 Agent 启动时已开着的连接（同时收 TCP 和 UDP 的入站除外，见下）：同一地址同一时刻只有一条 TCP 连接，所以它属于启动前写下的、同一地址的最新一行，日志尾里更早的行是已经断开的连接（常见于中转复用端口，换了用户）；开始读日志后 10 秒内读到更晚的这种行，就改认这一行；这段时间里若另一个用户启动后写下的行指向这样一条连接的地址，又没有别的连接认领它（可能是启动前一刻新开的连接日志晚到、旧连接悄悄断开后的新连接，或 UDP 流，分不清），这条连接直到关闭都不归任何人，不计、不限、没有结束记录，也不再被别的行认领；引起争议的那一行既不再认领别的 TCP 连接，也不算 UDP 流。日志不含本机地址，所以同一来源地址:端口同时连到本机两个地址的同一端口时，两条都不绑定，不计也不限，不会算到别人头上。开了 UDP 的 `ss2022` 入站上没有被 TCP 连接认领的行，算作该用户的 UDP 流，行写下后 2 小时内有效（同时收 TCP 的入站上，要等读到这行之后的下一次内核读数也没有连接认领它，才开始算）。同时收 TCP 和 UDP 的 `ss2022` 入站上，账本不区分一行是 TCP 还是 UDP：打开日志时读到的旧行账本不用（当 TCP 用，可能把启动时已开着的连接认给经同一中转地址:端口走 UDP 的别的用户；当 UDP 流，又会被限好几个小时），之后写下的行也不认领启动时已开着的连接，所以这种入站上启动时已开着的连接直到关闭都不归任何人，不计、不限、没有结束记录。启动后新开的连接，开着期间若有两个不同用户在它建立后写下的行指向它的地址（哪一行都可能是它自己的，另一行是经同一中转地址:端口的 UDP 流），同样按上面的争议处理，不管两行与内核谁先谁后到；这条连接开着期间，之后指向它地址的行（可能是它上面的后续请求，也可能是 UDP 流）也都不算。日志由 Agent 轮换：先把文件改名，再让 Xray 重新打开日志（不断开连接），读完改名后的文件才删除；打开日志时先读还没删的旧文件末尾，以认出启动前就在的连接。行时间按本机时区解析；跟读时与本机时间相差超过 1 分钟的行，按读到的时间算。账本的连接与日志行只在内存，不写盘；离开节点的只有 `xray.status` 里的连接数，以及开启 `connection_records` 时的连接记录（发出前存在节点磁盘上，见[上报与回执](#上报与回执)）。读不到日志时 Agent 只是认不出连接，不影响账号与用量。

### `rate_limit`

key 是 Cloud 的一个下载限速：自动限速的单位（一份订阅在一个策略组下的账号），或手动限速（`manual.` 开头，一份订阅取到同一条手动设置的账号，见 Cloud ADR 0108）。Agent 不区分两者。state 必须且只能包含两项：

- `down_mbps`：0–10000 的整数，单位 Mbps；
- `emails`：这一组的账号，不重复，格式与 [`xray`](#xray) 的 `email` 相同。

组内所有客户端在本机所有入站上的连接共享这一个限速，只限下载（节点发往客户端的方向）。`down_mbps` 为 0 表示不限，Cloud 退役 key 前下发的空目标是 `{"down_mbps":0,"emails":[]}`。同一客户端出现在两个组里时，按较低的限速执行。

- **认人**：取 `xray` 连接账本（见上文）中被限用户的 TCP 连接与 UDP 流。
- **执行**：
  - 在有默认路由的网卡上挂 clsact egress。
  - 每条 TCP 连接一条 flower 过滤，按本机地址:端口与客户端地址:端口精确匹配；每条 UDP 流一条，按入站端口与客户端地址:端口匹配（日志不含本机地址）。IPv4 优先级 49001，IPv6 优先级 49002；同一组的过滤共用一个 police 动作（编号 `0xAC000001` 起）。
  - police 速率为 `down_mbps`，突发约 100 毫秒、至少 64 KiB，超出即丢弃；不超出时继续后续过滤。
  - 根 qdisc 与他人的过滤不动。
  - 每 0.5 秒按账本增删过滤：TCP 连接关闭即删，UDP 流过期即删。新连接从建立到受限通常不到 1 秒（日志、内核读数与过滤更新三段间隔相加），这段时间不受限。
  - 过滤总数有上限，超出的连接不限。
- **状态**：已装好的目标回报空错误码。访问日志或内核连接信息不可用时，继续限制已知连接，并回报 `rate_limit_log_unavailable`。tc 失败时，撤掉本模块的全部规则，回报 `rate_limit_apply_failed`；连撤除也失败时，本次全部 key（包括解除用的零目标）都回报 `rate_limit_apply_failed` 并重试，不确认任何版本。
- **清理**：启动时先清掉此前进程留下的规则（更新换进程与崩溃都不会先停模块），进程正常停止时清理，模块关闭后的进程启动时也清理，失败则每 30 秒重试。清理只删上述优先级的过滤和编号段内的动作；clsact 上已没有任何过滤时才删除它。

### `firewall`

只有一个 key：`node`，即整台节点的入站筛选与端口转发（Cloud ADR 0109、0110、0120）。Cloud 只下发带类型的事实，不下发规则文本；规则、骨架与顺序由 Agent 生成。state 必须且只能包含八项：

| 字段 | 含义 |
|---|---|
| `mode` | `off`（不筛选：没有 `forwards` 时不装表，有时只装转发）、`observe`（封禁与 `rules` 照常执行，入站上限与兜底只记录不丢）、`enforce` |
| `retry` | 0 到 2^53−1；主人在后台点“重试”时加一，只用于让目标内容变得不同 |
| `sets` | 命名的地址集合，最多 64 个，名字 `[a-z0-9_]{1,32}`。每个必须且只能包含 `addresses`（IPv4/IPv6 地址或网段，按规范写法：主机位为零，不带 zone，不用 IPv4 映射地址）与 `domains`（完整小写域名，最后一段不能全是数字，由节点解析）。所有集合合计最多 4096 个地址；集合与转发目标合计最多 64 个不同的域名。空集合不匹配任何来源 |
| `blocked` | 封禁用的集合名，或 null |
| `exempt` | 命中即跳过封禁的集合名（自有节点），或 null |
| `ceilings` | 入站上限，最多 256 条，每条必须且只能包含 `protocol`（`tcp`/`udp`）、`ports`、`sources`（1–64 个集合名）：目的端口在 `ports`、来源不在任何一个 `sources` 集合里的包被挡 |
| `rules` | 放行规则，最多 512 条，每条必须且只能包含 `action`（只有 `allow`）、`sources`（字符串 `"any"`，或 1–64 个集合名；空数组是格式错误，“没有来源”不会被当成所有人）、`protocol`（`tcp`/`udp`/`ping`）、`ports` |
| `forwards` | 端口转发，最多 256 条，每条必须且只能包含 `protocol`（`tcp`/`udp`）、`port`（本机对外端口）、`to`（规范写法的 IPv4 单个地址，不能是 0.0.0.0、回环、组播或广播；或与集合同样写法的域名，由节点解析，见“域名”）、`to_port`；同一 `protocol` + `port` 只能出现一次。只转 IPv4 |

`ports` 是 1–64 段 `[起, 止]`（1–65535，起不大于止）；规则的 `protocol` 为 `ping` 时 `ports` 必须是空数组。TCP 和 UDP 都要的规则或转发由 Cloud 拆成两条；`ping` 是 IPv4 与 IPv6 的回显请求。空目标是 `{"mode":"off","retry":0,"sets":{},"blocked":null,"exempt":null,"ceilings":[],"rules":[],"forwards":[]}`；模块开着时 key 不退役。最大的目标约 220 KiB，远在消息上限之内。

- **表**：只有一张 `inet akastr_firewall`，IPv4 与 IPv6 共用一套规则，不按本机地址匹配（有的节点公网地址不在网卡上）。别的表、`/etc/nftables.conf`、`/etc/sysctl*` 与 sshd 配置不读不改。
- **链**（`observe`、`enforce` 都有全部五条；`off` 且有转发时只有中间三条，不封禁、不筛选、不记录）：
  1. prerouting 过滤（优先级在连接跟踪之后、地址转换之前，有 `blocked` 时才有）：回环放行；来源在 `blocked`、不在 `exempt`、且属于连接跟踪原始方向（对方发起）的包丢弃。所以封禁同时管到本机服务和转发，被封来源的已有连接立即断开，本机连出去的回包不受影响。
  2. 地址转换（nat prerouting）：只对 IPv4、只对发给本机地址的包（`fib daddr type local`，与 Docker 的 `addrtype LOCAL` 相同：容器或虚拟机经本机发往别处同一端口的包不被改走），按“协议 + 目的端口”查转发映射，命中的改成 `to:to_port`。这条规则的注释记着模式与规则摘要 `akastr:<mode>:<digest>`；没有这条链的表（转发之前的骨架）按未标记处理、整表替换。
  3. 来源伪装（nat postrouting）：只对做过目的地址转换、且原始协议与端口是本模块某条转发的连接做 masquerade；别的程序（Docker 等）做的转换不碰。不用 mark。
  4. 过路包检查（forward）：从默认路由所在的网卡进、又从同一网卡出、且没做过任何地址转换的包丢弃（IPv4、IPv6 各按自己的默认路由网卡），防止同网段的人把节点当路由器用。默认路由网卡是网桥时不检查它：加载了 br_netfilter 的机器上，网桥里机器之间的包也是同一网卡进出。其余不管，策略放行。别的表在 forward 上默认丢弃的（例如 Docker 的 FORWARD 链），本模块管不到，转发在这样的机器上走不通。
  5. input 过滤（挂 input 钩子，filter 优先级），固定顺序：
     1. 回环放行。
     2. 保底放行：已建立及相关连接；RFC 4890 4.4.1 要求主机不丢的 ICMPv6（差错报文、组播侦听、邻居发现与路由通告、反向邻居发现、SEND 与组播路由通告）；IPv4 的不可达、超时与参数错误；来自 `fe80::/10`、源端口 547 到目的端口 546 的 DHCPv6 回包。不含 ping。
     3. `ceilings`：命中就记录；`enforce` 丢弃，`observe` 继续往下走。
     4. `rules`：命中任何一条即放行。UDP 规则只在本机有套接字会收这个包时才命中（`socket` 匹配）：到这一步的都是新通信，发到没有程序的端口就交给兜底，`enforce` 下不回端口不可达，扫描器看不出节点在线（已建立的通信在第 2 步放行，端口关掉后原来的对方仍可能收到端口不可达）；对所有人放行的 Xray 临时端口段平时只有少数端口有程序。
     5. 兜底：记录；`enforce` 丢弃，`observe` 放行。
  
  转发流量只受封禁和过路包检查约束，不经过入站上限、放行规则和兜底。
- **转发是成员**：转发映射、各协议的转发端口集合和过路包检查的网卡都是集合成员，不进摘要。加、删、改转发和默认路由换网卡都只换成员，不整表替换、不探测、不进失败摘要。
- **命中记录**：入站上限与兜底命中的包记在表里有界、一小时内没有新命中即过期的集合中：兜底按“协议 + 端口”（最多 512 条）、ICMP 与 ICMPv6 按报文类型、其他协议按协议号（各 64 条），入站上限按“来源 + 协议 + 端口”（IPv4、IPv6 各 512 条），每条带包数。TCP 只记发起连接的包，开启时已经存在的连接不会被当成新来源。兜底的 TCP、UDP 只在本机有套接字会收这个包时才记（`socket` 匹配）：扫描器逐个试的空端口不记，否则公网节点上一小时内就会填满集合，而要看的是规则漏放的服务。记录与丢弃是两条规则，集合满了只是少记，不会少丢。整张表替换时记录清零。
- **应用**（每次变化后、每 5 分钟、失败退避后，按下列顺序）：
  1. `off` 且没有 `forwards`：有表就删，按下文清理全部转发的旧连接、关回转发开关，清掉状态文件里确认可用的目标，不探测。
  2. 目标有转发而 `net.ipv4.ip_forward` 为 0 时，打开转发开关（见下）；打不开回 `firewall_forwarding_failed`，转发成员保持上一份（没有上一份就为空），其余照常应用。
  3. 节点上装着本模块的表时，先在一个事务里换掉转发成员与过路包检查的网卡，再清理旧连接。这一步不受下面的摘要与失败摘要影响，所以规则一直失败的节点上，转发也跟着落地换 IP。
  4. 渲染规则，对不含成员的部分算摘要；表上的摘要相同就只在一个事务里替换各地址集合的成员（域名解析结果或地址变化），结束。表被外部清空、Agent 更新改了骨架，摘要都对不上，按下面各步重新安装。
  5. 摘要（连同 `retry`）等于记下的失败目标（`off` 不检查）：不装这份目标，回 `firewall_unconfirmed`；这时节点上没有本模块的表（被外部清空）就把上一份确认可用的目标连同当前的转发装回，做法与“进程启动”相同，不探测；没有可装的（上一份确认可用的目标不筛选或不存在，也没有转发）就不装表。去掉的转发照常清理旧连接、关回转发开关。
  6. 连接跟踪上限低于本机目标值（每 GiB 内存 131072 条，向上取整，只升不降）时，经 `systemd-run` 起两个一次性 root 单元，依次运行 `/usr/sbin/modprobe nf_conntrack` 与 `/usr/sbin/sysctl -w net.netfilter.nf_conntrack_max=<N>`（Agent 自己的单元不能加载模块、不能写内核参数）；没调上去回 `firewall_conntrack_failed`，不装。任何模式要装表都先做这一步：地址转换离不开连接跟踪。不改超时。
  7. `off`（有转发）：直接整表替换，不探测，也不记失败；结束。
  8. 新开一条到控制地址的连接（解析域名、TCP、TLS 握手，不复用已有连接）；不通回 `firewall_probe_unavailable`，不装。
  9. 把“未确认”的这份目标连同上一份确认可用的目标写进状态文件，写不进去回 `firewall_state_failed`，不装。
  10. 规则经标准输入交给 `nft`，先检查再在一个事务里整表替换；被拒回 `firewall_apply_failed`。
  11. 再探测，约 20 秒内多次尝试：通了把这份记为确认可用；不通则装回上一份（连同当前的转发；没有上一份就只装转发，没有转发就删表；这次应用到了时限也装完），记下这份目标，回 `firewall_unconfirmed`，之后不再安装相同内容，直到内容变化或 `retry` 增加。进程在探测中被停掉时不做决定：表与“未确认”的记录留给下一个进程。
- **转发开关**：目标里有转发、而 `net.ipv4.ip_forward` 为 0 时，经一次性 root 临时单元运行 `/usr/sbin/sysctl -w net.ipv4.ip_forward=1`（程序与参数写死），并在状态文件里记下这次开机的 `boot_id`。最后一条转发没了、模块关闭或卸载时，只在记下的 `boot_id` 就是这次开机时运行 `sysctl -w net.ipv4.ip_forward=0` 并清掉记录；本来就开着（Docker 等）的机器上从不关，机器重启后的记录作废。不写 sysctl 配置文件，从不碰 IPv6。
- **旧连接**：已建立的转发连接按连接跟踪里的记录走，改目标或删转发后仍去旧目标，直到超时（UDP 约 2 分钟，TCP 默认 5 天）。所以每次转发成员换上之后，对每条删掉的转发、每条 `to` 或 `to_port` 变了的转发，经 netlink（只用标准库）删掉“协议相同、原始目的端口等于 `port`、回程来源等于旧的 `to:to_port`、且做过目的地址转换”的连接跟踪记录；本机自己连到同一地址端口的连接没做过转换，不删。删掉后旧连接的下一个包按新映射走。不清整张表。旧目标取自状态文件里上一份已应用的转发，先写进状态文件再清，所以进程重启也不漏；删除失败的留待下一轮（最迟 5 分钟），写错误日志，不影响目标是否生效；又被用回的目标不删。
- **进程启动**（控制连接等这一步做完才建立：机器刚重启时连接跟踪还没加载，先建的连接在装表后没有跟踪记录，对端发来的包会被丢，直到本机再发数据）：状态文件读不出来时不装表、写错误日志，等 Cloud 的目标（应用时重写这个文件）；表不在而有确认可用的目标或转发（机器重启过）时依次调连接跟踪上限、打开转发开关（有转发时）、按状态文件装回，不探测；表在且有未确认的目标时：表上的摘要仍是上一份确认可用的（上一进程没来得及装）就丢掉这条记录；否则先探测，通了而表上正是这份才把它记为确认可用（更新改了摘要、认不出表上是哪份时只丢掉记录，由 Cloud 的下一份目标重装），不通就装回上一份并记下失败；表在且没有未确认的目标时不动。收到第一份完整 key 列表之前不删表。
- **域名**：每两分钟解析一次（新出现的域名在应用时立即解析），任何模式都解析；失败或结果为空时保留上一次的地址并标出失败，任何情况下都不会变成所有人；每个域名最多取 32 个地址。集合的地址变化只替换集合成员。转发到域名时只取它的公网 IPv4 地址（与 IP 监测同一判断，控制域名的人因此碰不到节点所在的内网与云平台元数据地址）：表上正转发到的地址仍在结果里就不换（多个地址轮换时不打断连接），否则取排序后的第一个；没有公网 IPv4、或超过 24 小时没有解析成功（域名可能已弃用，旧地址可能已归别人）的转发不装；结果不变的解析每小时写一次状态文件，重启后照样按最后一次成功计时。地址变了，解析后立即只换转发成员并清理旧连接，与目标变化相同，不等下一份目标；进程启动后、收到 Cloud 的第一份目标之前不跟随（表上的转发可能比确认可用的目标新）。
- **进程外状态**：表在 Agent 正常停止、更新换进程和崩溃时都原样保留，打开的转发开关也一样；模块关闭后，下一个进程按记录关回转发开关、删掉表、清理转发的旧连接，再删 `StateDir/firewall`；卸载在删除程序之前删表并按记录关回转发开关，机器上没有 `nft` 或没有加载 nf_tables 时跳过删表。调高的连接跟踪上限保留到机器重启。
- **状态文件** `StateDir/firewall/state.json`（带 schema 标记、原子写）：最后一份确认可用的目标、未确认的目标、失败目标的摘要、各域名最后一次解析结果、表上现在的转发、待清理的旧转发目标（最多 512 条，超出时放弃最早的，由超时收尾）和打开转发开关时的 `boot_id`。
- **错误码**：`firewall_tool_missing`（运行中找不到 `/usr/sbin/nft`；配置开启模块而节点没有 `nft` 时，候选程序拒绝该配置，节点保留旧配置）、`firewall_conntrack_failed`、`firewall_forwarding_failed`、`firewall_probe_unavailable`、`firewall_unconfirmed`、`firewall_apply_failed`、`firewall_state_failed`。
- **内核模块**：规则用到 nf_tables、连接跟踪及其 netlink、地址转换（`nft_chain_nat`、`nft_nat`、`nft_masq`）、`nft_ct`、`nft_socket` 与 `nft_fib`（`nft_fib_inet`、`nft_fib_ipv4`、`nft_fib_ipv6`），由 nft 和 netlink 按需自动加载；缺任何一个，整张表被拒。

## 诊断

开了 `diagnostics` 模块的节点回答 Cloud 转来的诊断脚本。这是协议里唯一由 Cloud 提供脚本内容的能力，模块默认关闭，只在该节点的配置开启它时才存在（Cloud ADR 0102）。它不走 Operation：不握手、不写 journal、不重放；回答随会话丢失时由操作者重新请求，脚本只读，重跑没有副作用。

`diagnostics.run`（Cloud → Agent）的 body 必须且只能包含 `request_id`（UUID）与 `script`（非空、最多 65536 字节、不含 NUL 的 bash 脚本，可以多行）。格式错误时 Agent 结束会话，与其他畸形消息相同；未开模块的节点收到它同样结束会话，Cloud 不会这样发送。

Agent 以固定参数调用 `systemd-run` 运行脚本：脚本经环境变量交给 `/bin/bash`，不拼进命令行；单元名为 `akastr-diagnostics-<request_id>.service`，`DynamicUser=yes`，只保留 `CAP_DAC_READ_SEARCH`（能读任何文件，节点身份目录 `/etc/akastr-agent` 与 Xray 的配置目录 `/var/lib/akastr-xray/config` 除外：它们不可访问），`NoNewPrivileges`，`ProtectSystem=strict`、`ProtectHome=read-only`，`/tmp` 与 `/var/tmp` 不可访问，临时文件经 `TMPDIR` 写到内存里的 `/dev/shm`（与宿主共用，`UMask=0077` 使别的用户读不到），随该临时用户的 IPC 一起清除（systemd 257 之前，`DynamicUser` 带来的私有临时目录在磁盘上，同路径的 tmpfs 盖不过它），`PrivateDevices`，journal 的写入 socket 不可访问（日志仍可读），`IPAddressDeny=localhost`（只放行 systemd-resolved 的 `127.0.0.53`），内存 256M、CPU 50%、64 个任务，标准输入为空。不支持 cgroup BPF 的环境里 systemd 会静默忽略 `IPAddressDeny`，所以每次运行前，沙盒先用 1 秒去连 Agent 临时监听的一个本机端口：连上了就不运行脚本。脚本最长运行 5 分钟，停止时 5 秒内强制结束；单元的 `RuntimeMaxSec` 再多 30 秒，Agent 不在时由它结束。会话结束时 Agent 停掉正在运行的单元且不回答（Agent 自身停止时可能来不及停）；Agent 每次启动时停掉所有 `akastr-diagnostics-*` 单元。同一节点一次只运行一个脚本。

`diagnostics.result`（Agent → Cloud）的 body 必须且只能包含：

| 字段 | 含义 |
|---|---|
| `request_id` | 与请求相同 |
| `code` | `completed`（脚本已结束，见 `exit_code`）、`timed_out`（到 5 分钟被停掉）、`busy`（已有脚本在运行）、`sandbox_unavailable`（沙盒连上了本机端口，或上一进程的单元尚未停掉；脚本没有运行）、`start_failed`（`systemd-run` 无法启动或探测端口无法监听） |
| `exit_code` | `completed` 时为 `systemd-run` 的退出码：脚本自己结束时即 bash 的退出码；被信号终止为 255（SIGTERM、SIGHUP、SIGINT、SIGPIPE 例外：systemd 算作正常结束，为 0），沙盒没能启动为 systemd 的 2xx 码，单元没能建立为 1；怎样结束的以 `stderr` 为准。`systemd-run` 本身被信号终止时为 null。其他为 null |
| `stdout`、`stderr` | UTF-8 文本，无效字节替换为 U+FFFD；`stderr` 开头和末尾另有 `systemd-run` 写的单元名与结束结果（`Finished with result: …`、`Main processes terminated with: …`，`stderr` 被截短时随之截掉），单元没能建立时只有 `systemd-run` 的报错；各取前 256 KiB，整条消息超过 1 MiB 时继续截短较长的一个 |
| `stdout_truncated`、`stderr_truncated` | 对应输出是否被截短 |
| `duration_ms` | 脚本运行时长，未运行为 0 |

输出可能包含脚本读到的任何内容：Agent 只在内存中回答一次，不写盘、不写日志；Agent 日志只记请求编号、脚本原文、`code`、退出码、时长与输出字节数。

## Xray 日志

开了 `xray` 模块的节点回答 Cloud 转来的一次查询，供主人在后台看 Xray 为什么出错。和诊断一样不走 Operation，回答随会话丢失就重新请求；只在内存里回答一次，不写盘、不写日志。

`xray.log`（Cloud → Agent）的 body 必须且只能包含 `request_id`（UUID）。`xray.log.result`（Agent → Cloud）的 body 必须且只能包含：

| 字段 | 含义 |
|---|---|
| `request_id` | 与请求相同 |
| `error_code` | 空串；读不到日志时为 `xray_log_unavailable` |
| `text` | `akastr-xray.service` 在系统日志里的最后 200 行：Xray 自己写的（不含访问日志）与 systemd 对它的记录，UTF-8，无效字节替换为 U+FFFD，密码、私钥与账号凭据已遮住，最多 256 KiB，超出时去掉较早的行 |

## 上报与回执

节点主动告知的事实统一用 `report` 消息，body 必须且只能包含 `report_id`（UUID）、`kind` 与 `data`；Cloud 持久接纳后回 `report.ack`，body 只包含相同 `report_id`。Agent 在收到回执前重发同一上报；重复或过期回执是无副作用的确认。Cloud 对无法使用的上报（节点已停用、IPv6 未开启、`changeip.unchanged` 指向主控没有的 command 等）和读不懂的上报（`data` 格式不对、`kind` 不认识）记录日志并照常回执，不断开连接，这份上报就此作废；同一种上报持续读不懂时，Cloud 告警“节点上报无法读取”。只有数据库故障等暂时性失败才结束连接，由 Agent 重连重试。消息外层（信封与 `report` 的三个字段）不合格式仍会断开。新增的上报能力只增加一种 `kind`；先发布认识它的 Cloud，再发布发送它的 Agent（测试版也算），否则在此之前的这类上报都会作废。当前 kind：

| kind | data |
|---|---|
| `ip.address` | `family`（`ipv4`/`ipv6`）、`address`、`observed_at`、`command_id`（UUID 或 null） |
| `changeip.unchanged` | `command_id`、`address`、`observed_at` |
| `xray.status` | `state`、`reason`、`started_at`、`version`、`traffic`、`connections`，见下 |
| `xray.outbound_health` | `outbounds`，见下 |
| `connection_records.batch` | `records`、可选 `gaps`，见下 |
| `firewall.status` | `mode`、`ssh_ports`、`panel_port`、`listening`、`conntrack`、`hits`、`domains`、`foreign_tables`，见下 |
| `metrics.sample` | `boot_id`、`uptime_seconds`、`cpu`、`load`、`memory`、`swap`、`disk`、`connections`、`processes`、`interfaces`、`system`，见下 |
| `node.software` | `unit_current`，见下 |

`xray.status`（开了 `xray` 模块的节点才发）每分钟一次，内容没变也发（Cloud 用相邻两份的差算速度，闲着的一分钟也要报出来），每次连接 ready 后立即发送；一次应用改变了 `state` 或 `reason`、或启动过 Xray 时，也立即发送；只保留最新一份，未确认的旧一份原样重发，内容变了才被取代。data 必须且只能包含：

- `state`：`running`（进程在运行、控制接口有应答）、`waiting`（已准备好，等别的程序让出端口）、`failed`（其余没在运行的情况，包括还没装好）。
- `reason`：没在运行，或有目标没能生效时的原因，最多 500 个字符，密码、私钥与账号凭据已遮住；一切正常时为 null。
- `started_at`：正在运行的进程的启动时间（RFC 3339，UTC），没在运行为 null。
- `version`：正在运行的 Xray 版本，没在运行为 null。
- `traffic`：每项 `email`、`counter_id`、`up`、`down`（bytes），按 `email` 排序，列出计数文件里的全部账号，停用的也列；Xray 没在运行时照样报已存盘的值。怎么算见 [`xray`](#xray) 的“计数”。
- `connections`：`error_code` 与 `clients`。`clients` 每项为 `email` 与 `connections`（连接账本当前绑定到它的 TCP 连接数，不含 UDP），只列有连接的账号；`error_code` 为 null 时，没列出的即没有连接。`xray_log_unavailable` 表示读不到访问日志，新连接认不出、已认出的照常计；`xray_connections_unavailable` 表示读不到内核连接信息。非 null 时连接数可能偏少。

`xray.outbound_health`（出站检测，开了 `xray` 模块的节点才发）每 5 分钟一次，内容取自 Xray 自带的探测：Xray 每 5 分钟经每个出站访问一次 `https://www.google.com/generate_204`。`outbounds` 按标签排序，列出当前配置里每个 `ak-o-` 出站和每个 `ak-t-` 反向隧道，每项必须且只能包含 `tag`、`up`、`delay_ms`：

- 测通：`up` 为 true，`delay_ms` 为毫秒数；
- 不通，或反向隧道的对端没有连上：`up` 为 false，`delay_ms` 为 null；
- 还没有结果（刚加上、Xray 刚启动）：两者都为 null，不代表出站好坏。

没有这样的出站时 `outbounds` 为空数组；Xray 没在运行时不发。探测的错误原文可能含出站服务器地址，不上报、不写日志。只保留最新一份，未确认的上一份被新一份取代，同一份在连接 ready 时原样重发。

`connection_records.batch` 把访问日志里 `ak-` 账号的每一行（一次请求）作为一条记录上报，供 Cloud 留作审计。`records` 最多 1000 条。`gaps` 列出已知记录不全的时段，没有时省略，最多 100 项；每项必须包含 `started_at`、`ended_at`（格式同下文 `at`）与 `reason`，可选 `lost`（丢掉的条数，大于 0）：

- `backlog_full`：队列写满丢掉了较早的一半记录，或磁盘剩余空间不足、新记录没能写入；起止是这些记录时间的最早与最晚值（开始记录取 `at`，结束记录取 `ended_at`），`lost` 为条数。
- `log_missed`：重启后没能读回上次写进队列的最后一行之后的全部日志；起止为那一行的时间到重启后读到的第一行的时间，没有 `lost`。

- **开始记录**：每条新读到、带可读时间和可读目标的 `ak-` 账号日志行立即产生一条，必须且只能包含：`at`（行上写的时间，按本机时区解析，以 UTC、RFC 3339、6 位小数表示）、`email`、`source`（来源 `IP:端口`，IPv6 带方括号；经中转时是中转机）、`network`（目标的 `tcp`/`udp`；行上没写时为空串）、`host`（目标域名或 IP，只含字母、数字与 `.-_:`，最长 255）、`port`、`outbound`（出站标签，最长 128）、`blocked`（该出站在 Xray 正在运行的配置里协议为 `blackhole`，与名字无关）。
- **结束记录**：某行绑定的 TCP 连接按上文账本确认关闭并再保留 30 秒后，同一行再发一条，另带 `ended_at`、`up`、`down`（这条连接建立以来的全部字节，认出归属之前的也算：账本每 0.5 秒读一次它的 `tcp_info`，`bytes_acked` 为下行、`bytes_received` 为上行，都含协议开销，关闭时按内核的关闭通知补上最后一段，通知丢失时少计最后不到 0.5 秒）与 `requests`（日志在这条连接上记下的请求数，含绑定的那一行；多路复用时大于 1，流量属于整条连接而不是第一个目标）。这四个字段同时出现或同时缺失；结束记录的 `network` 与开始记录相同，行上没写时为 `tcp`（这样的行是它那条 TCP 连接上的 TCP 请求）。没有绑定 TCP 连接的行（UDP 流、未认出的连接）只有开始记录；Agent 启动时已开着的连接也没有结束记录：启动前它上面有过哪些请求已不可知，流量分不到具体目标。
- Cloud 以节点、`at` 与 `source` 识别一条记录：开始记录重复到达不改变任何东西，结束记录补上结束字段，先到也可以。所以重发和 Agent 重启后补发都没有副作用。
- **重启补读**：打开日志时读到的旧行（Agent 启动或日志重新打开）里，时间不早于已写进队列的最后一行（`state.json` 的 `last_line_at`）的照常产生开始记录，与上一个进程发过的重复部分由 Cloud 去重，更早的不再产生；所以 Agent 停止、更新期间写下的行也有记录。打开日志时最多读日志末尾 4 MiB 和还没删的旧文件末尾，重启后读到的第一行晚于 `last_line_at` 时记 `log_missed` 缺口。第一次开启模块时没有 `state.json`，旧行都不产生记录，也不记缺口。旧行照常用来认出仍开着的连接（同时收 TCP 和 UDP 的入站除外），但 Agent 启动时就开着的连接没有结束记录（见上文结束记录）；停止前 30 秒内关闭的连接（账本还为晚到的行留着它）也没有结束记录。
- **待发送队列**：记录按产生顺序追加到 `/var/lib/akastr-agent/connection_records/queue.jsonl`，每 10 秒（攒满 1000 条时立即）写入并同步到磁盘一次；同目录的 `state.json` 记队列在文件里的起点、`last_line_at` 和尚未确认的缺口，都在所记内容写入之后、被覆盖之前更新，丢掉的记录与其缺口一起保存，所以任何时刻崩溃最多让一部分记录重发。目录 `0700`、文件 `0600`。已回执的部分多于剩下的队列时，把队列挪到文件开头并截掉其余，所以队列文件就是全部占用，最多 200 MiB；写满时丢掉较早的一半，好让其余挪到开头；所在文件系统剩余空间不足 1 GiB 时不再写入新记录，免得写满磁盘影响 Xray；两种都记 `backlog_full` 缺口。连续丢掉的记录并成一个缺口，缺口满 100 项后同类合并。去掉模块时删除整个目录。
- **发送与回执**：同一时间只有一批等待回执，取自队列开头，附带尚未确认的缺口；未确认的批次在下一次定时或连接 ready 时以同一 `report_id` 重发，Agent 重启后换一个 `report_id` 重发。收到回执后，这批记录与缺口才从队列删除。Cloud 对格式不对、或数据库拒收其中数据的一批，记一条 `batch_rejected` 缺口后照常回执，免得落盘的批次无限重发；其他数据库错误不回执、结束连接，Agent 重连后重发。

`firewall.status`（开了 `firewall` 模块的节点才发，模式为 `off` 时也发）每分钟一次，连接 ready 后立即发；只保留最新一份，未确认的旧一份原样重发，内容变了才被取代；读不出节点上装着什么表的一分钟不发。data 必须且只能包含：

- `mode`：节点此刻实际装着的模式（`off`/`observe`/`enforce`）；没有本模块的表、没有 `nft` 或没有加载 nf_tables 时为 `off`。
- `ssh_ports`：sshd 进程实际在监听、且不只在回环或链路本地地址上的 TCP 端口，升序，最多 16 个；认不出（例如 sshd 由 socket 单元启动）时为空数组。
- `panel_port`：固定为 null，节点上不再有面板。
- `listening`：不只监听回环或链路本地地址的 TCP 监听端口和未连接的 UDP 端口，每项 `protocol`、`port`，按协议、端口排序，最多 256 项。DHCP 客户端收回答的 UDP 68、546 不列：它们的回包已由保底或已建立连接放行，不是要决定放不放的服务。
- `conntrack`：`count` 与 `max`；连接跟踪没加载时为 null。
- `hits`：`final`、`ceiling`、`truncated`。`final` 每项为 `protocol`、`packets`，TCP/UDP 另带 `port`，`icmp`/`icmpv6` 另带 `type`，其他协议的 `protocol` 是十进制协议号；`ceiling` 每项为 `source`、`protocol`、`port`、`packets`。`truncated` 为 true 表示某个记录集合已满，有命中没记下。没有表时都为空。
- `domains`：当前目标里每个域名的 `name`、`addresses`、`resolved_at`（最后一次成功解析，RFC 3339，从未成功为 null）、`failed`（最后一次解析失败或为空）。
- `foreign_tables`：本机其他 nftables 表的“族 名字”，最多 32 个，只读名字，不读内容。

`metrics.sample`（开了 `metrics` 模块的节点才发）每分钟一份，连接 ready 后立即发一份；只保留最新一份，未确认的被下一份取代，不排队。只读 `/proc`、`/sys` 与 `/etc/os-release`，另在进程启动后运行一次 `systemd-detect-virt`。网卡计数是开机以来的累计，由 Cloud 按 `boot_id` 求差算出流量（Cloud ADR 0113），Agent 不在本机存状态。data 必须且只能包含下列各项，字节一律是整数：

- `boot_id`：`/proc/sys/kernel/random/boot_id`。
- `uptime_seconds`：`/proc/uptime` 第一项，取整。
- `cpu`：本进程相邻两次读 `/proc/stat` 第一行之间的忙碌占比：1 − Δ(idle + iowait) ÷ Δ(user + nice + system + idle + iowait + irq + softirq + steal)，乘 100，保留一位小数，限定在 0–100（有的内核 iowait 会倒退）；进程启动后的第一份为 null。
- `load`：`/proc/loadavg` 前三项。
- `memory`、`swap`：各为 `total` 与 `used`（`/proc/meminfo`）：内存已用 = MemTotal − MemAvailable，交换已用 = SwapTotal − SwapFree，与 `free` 相同。
- `disk`：`total` 与 `used`。取 `/proc/self/mounts` 里来源以 `/dev/` 开头、且不是 `/dev/loop*` 的挂载，逐个 statfs，按挂载点所在的设备号去重（Agent 的沙盒和绑定挂载让同一文件系统出现在多处）；总量 Σ blocks × frsize，已用 Σ (blocks − bfree) × frsize，与 `df` 相同；沙盒遮住的挂载点（`/home`、`/root`、`/run/user` 下的）读不到，跳过，不影响整份；一个都没有时两项为 0。
- `connections`：`tcp` 为 `/proc/net/sockstat` 的 TCP inuse 加 `sockstat6` 的 TCP6 inuse，`udp` 同理取 UDP 与 UDP6；不含 TIME-WAIT，没有 `sockstat6`（IPv6 关闭）时按 0 算。
- `processes`：`/proc` 下纯数字目录的个数。
- `interfaces`：每项 `name`、`rx_bytes`、`tx_bytes`（`/sys/class/net/<名字>/statistics/`）。只算 `/sys/class/net/<名字>/device` 存在的网卡，包括虚拟化的 virtio 网卡；docker、veth、WireGuard、tun、网桥、bond 没有硬件设备，不算，免得同一份流量计两遍。一块都没有时（OpenVZ、LXC 这类容器 VPS）改算 IPv4 与 IPv6 默认路由所在的网卡。按名字排序，最多 16 块，可以为空数组。
- `system`：`os`（`/etc/os-release` 的 PRETTY_NAME，读不到为 null）、`kernel`（`/proc/sys/kernel/osrelease`）、`arch`（uname 的 machine，例如 `x86_64`）、`cpu_model`（`/proc/cpuinfo` 第一个 `model name`，没有为 null）、`cpu_cores`（`/sys/devices/system/cpu/online` 列出的 CPU 个数）、`virtualization`（`systemd-detect-virt` 的输出，`none` 也照报：没有虚拟化时它输出 `none` 并以 1 退出；运行失败为 null）。

除写明可为 null 的项以外，任何一项读不到，这一分钟就不发，只在开始读不到时记一次日志。

`node.software`（每个 Agent 都发，不属于任何模块）每 5 分钟一次，连接 ready 后立即发；只保留最新一份，未确认的旧一份原样重发，内容变了才被取代。data 必须且只能包含：

- `unit_current`：`/etc/systemd/system/akastr-agent.service`，以及开了 `xray` 模块时的 `akastr-xray.service`，是否与本版本安装器写出的内容逐字相同。自动更新不改这个文件，只有重跑安装命令才会改写，所以版本改了 unit 后，没重装的节点为 false。

## IP 观察、ChangeIP 与 IPv4 核对

节点是自身地址的权威，Cloud 保存地址历史。`ip.address` 表示“节点现在的地址”：Cloud 采用它，与自己所持地址不同时以 Cloud 所持地址为 previous 记录一次变化；不因地址不一致或时间而拒绝。地址必须与 family 匹配且为对应协议族的公网地址；IPv6 在比较和持久化前规范化文本，并按固定 IANA special-purpose policy 拒绝非 globally reachable 地址，Cloud 还要求节点配置开启了 IPv6 观察。节点时间（`observed_at`、`checked_at`，包括 `operation.result` 中的）只用于同一节点事实的排序与展示，超前主控或不晚于上一条事实时改用主控时间。

每个 Agent 进程与每次业务连接进入 ready 后，Agent 都先重新观察并上报当前地址，此后只在地址变化时上报。Agent 不在本地保存地址；未确认的上报被新会话的上报取代。IPv4 地址上报在当前会话被确认前，Agent 不接受新的 ChangeIP，Cloud 收到 IPv4 上报后立即重新下发待执行 command。IPv4 与 IPv6 各自独立；IPv6 无地址、探测失败或暂时不可达不发送消失事件，也不影响 IPv4、ChangeIP、IPQuality 或 SOCKS5。

`command_id` 只用于 IPv4：节点为某次 `changeip.execute` 触发 provider 后，核对期间看到的地址变化带上该 command，Cloud 在该次换 IP 仍进行且起始地址就是自己所持地址时把它记为这次换 IP 的结果；消息可以先于 `operation.result` 到达。不带 `command_id` 的变化都是自然变化，即使同时有换 IP 在进行；带了但对不上的变化也按自然变化记录并记日志。

核对期间 Agent 每 10 秒观察一次；若触发两分钟后连续两次成功观察仍是触发前 IP，Agent 发送 `changeip.unchanged`。网络失败不计确认次数。核对状态持久保存在节点上，直到它的结果（带 `command_id` 的 `ip.address` 或 `changeip.unchanged`）被确认；进程重启后重发同一结果，不会变成自然变化。AkastrCloud 对已成功或未变化的换 IP 只投影一次终态；没有 Agent 结果时，业务换 IP 仍在 45 分钟到期时收敛，并同步终结尚未 accepted 的 command。

## 自然 IP 变化

不由换 IP 造成的变化只上报事实，通知谁、IPQuality 缓存何时失效由 Cloud 决定（Cloud `docs/features/changeip.md`、`notifications.md`）。IPv6 变化始终是自然变化，不影响 IPQuality。

## 安全边界

- 协议固定为 `2026-11-01.v12`，不自动降级，也不接受协议之外的字段。
- bootstrap/enrollment 使用机器 token，WSS 与更新检查只使用本地 Ed25519 private key；机器 token 不进入 WSS query、frame、更新请求或服务端日志。
- 后台安装命令可以包含长期机器 token，但不得包含 SOCKS5 password 或 ChangeIP bearer；token 不得写入 URL。
- 上报和普通日志不得含密码、私钥、原始链接或脚本输出。入站私钥、入站密码与账号凭据只出现在 Cloud 下发的 `state.put` 中，在节点上只写进 Xray 的配置文件（只有 root 和 Xray 的账号能读），不进日志。
- 公网 IPv4 字段拒绝 private、loopback、link-local、CGNAT、文档/基准测试、组播和保留网段。
- Agent 不实现任意命令、远程 shell 或 HTTP 控制端点；唯一例外是默认关闭的 `diagnostics` 模块，它只在[诊断](#诊断)所述的只读沙盒里运行脚本。
- 修改认证、消息字段、持久 payload 或发布边界时，仍须按 Cloud ADR 0024 在实施前批准；共享契约变化核对双方实现，仅修改实际受影响的一侧或双方。跨仓库验证范围见 Cloud `docs/AGENT_INTEGRATION.md`。
