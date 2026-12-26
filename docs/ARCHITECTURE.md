# Akastr Agent 架构

本文写整体结构和为什么这样设计；消息、字段、规则、时限与错误码以 [PROTOCOL.md](PROTOCOL.md) 为准，安装与维护步骤见 [INSTALLATION.md](INSTALLATION.md)。

## 1. 进程模型

每个安装实例只有一个 `akastr-agent.service` 和一个 Go 主进程。主进程主动连接 AkastrCloud 的 WSS 控制端点，并在进程内检查主控批准的更新（见第 8 节）；没有额外的 updater service、timer 或常驻辅助进程，也不开放通用管理 HTTP 服务。

每项能力是一个可单独开关的模块，节点配置里出现哪个就启用哪个（清单见 [PROTOCOL.md](PROTOCOL.md#节点配置与模块)）。同一个二进制服务所有节点，模块可以任意组合，只受技术依赖约束。唯一没有开关的是 `software`：每个 Agent 都上报本机软件版本。

节点配置只放模块开关和很少变化的设置：配置一变，整个进程就经第 8 节的更新路径重启，否则每次修改都会重启节点。经常变化的业务数据（防火墙规则、Xray 用户等）由 Cloud 以[目标状态](PROTOCOL.md#目标状态)下发，模块对比本机现状，只改有差别的部分。同一目标重复应用结果不变，所以断线后全量重发、定期纠正手工改动都是安全的；只有不可重复的动作才用一次性命令（operation）。

## 2. 主控边界

AkastrCloud 持有所有持久业务决策。Agent 不知道客户、套餐、次数限制、通知偏好或换 IP 的安排，也不维护第二套业务缓存或计时，规则见 [Cloud 换 IP 与检测](https://github.com/akastrmix/AkastrCloud/blob/main/docs/features/changeip.md)。

消息按至少一次投递，由本地操作日志和 Cloud 数据库的唯一约束共同保证不重复执行、不重复记录。

## 3. 目标节点网络模型

目标节点按动态公网 IPv4 网络设计，而不是按“请求发出后连接保持稳定”的普通 RPC 环境设计：

- 公网 IPv4 可以在没有换 IP 命令时自然变化，由常驻观察器独立上报。
- 服务商接口返回 `200`、本机程序退出码为 `0`，只证明触发被接受，不证明地址已经改变。
- 触发后节点可能立即断网，响应、程序结果和 WSS 都可能来不及返回。所以连接中断不能解释为执行失败，更不能据此再触发一次。
- 网络恢复后可能是新地址，也可能仍是原地址。结果只看持续的公网 IPv4 观察，不由返回文本或断线推断。
- 命令、起始地址和核对状态先写盘再动作，因此消息可以乱序或跨重启送达，而换 IP 不会重复触发。
- 最近一次有效的公网 IPv4 也是 SOCKS5 入口的地址，并决定已有的 IPQuality 结果是否还有效；没有有效地址的节点不当作可用代理。

典型流程：Cloud 下发命令 → Agent 写盘并触发 → 节点可能断网 → 恢复后 WSS 用同一身份重连 → 观察器上报新地址，或确认仍是旧地址 → Cloud 得出这次换 IP 的结果。消息与核对规则见 [PROTOCOL.md](PROTOCOL.md#ip-观察changeip-与-ipv4-核对)。

WSS 的超时、心跳与退避只管理连接：断线重连不取消正在执行的操作，不清除待确认的事实，**不会因断网再次触发换 IP**。

## 4. 包职责

**共用底座**（不认识任何具体模块，`internal/app` 除外）：

- `internal/app`：解析启用的模块并组成运行时。`modules.go` 是唯一列出全部模块、连接跨模块依赖和登记残留清理的地方：模块要用到另一个模块的东西时由它传入，例如 `routing` 给出模板里哪些部分由它写入，`xui` 的面板备份据此去掉。
- `internal/daemon`：组织 WSS、更新循环、候选版本激活与退出；CLI 只负责参数和进程信号。
- `internal/config`：读取节点配置的外层，各模块的配置段由模块自己校验。
- `internal/module`：模块接入的五种形态——不可重复的一次性任务（`Commands`）、可反复应用的目标状态（`Desired`）、主动上报的事实（`Reporter`）、跟随本机变化的常驻工作（`Worker`）、一问一答且不保存的查询（`Queries`）；另有共用的 `Latest`（只报最新一份，可选只在内容变化时报）和 `Cleanup`（清理上一个进程的残留）。
- `internal/operation`：一次性任务的执行、重放、重启恢复和操作日志（第 5 节）。
- `internal/desired`：保存各模块的目标（只在内存），决定何时应用并回报状态。
- `internal/lifecycle`：命令执行与自动更新共用的进程级 lease，两者不同时进行。
- `internal/identity`、`internal/protocol`、`internal/transport`：本地 Ed25519 身份、消息编解码和可重连的 WSS；连接层只收发消息，内容都交给对应模块。
- `internal/layout`、`internal/state`：固定的磁盘布局、安装与更新共用的锁，以及原子写入的 JSON 状态。
- `internal/install`、`internal/update`：安装与自动更新（第 8 节）。
- `internal/xray`：本机 Xray 的共用读取：`process` 找到 3x-ui 运行的 Xray 进程，`accesslog` 跟读访问日志，`ledger` 是唯一的连接账本，把日志行对到内核的 TCP 连接上，供 `xui`、限速和连接记录使用。账本不汇总用户流量：客户用量只看 Xray 自己的计数。
- `internal/panel`：本机 3x-ui 面板的客户端，路径和请求体都固定在这里，Cloud 不能指定。
- `internal/hostroute`、`internal/sockdiag`、`internal/netpolicy`：默认路由所在的网卡、内核的 TCP 连接、公网地址判断。

**功能模块**各占 `internal/modules/` 下一个目录，放齐自己的配置段、命令、目标、上报、状态文件和执行方式。各模块做什么见 [README](../README.md#职责与模块)，对外规则见 [PROTOCOL.md](PROTOCOL.md)，实现原因见包注释。新增模块的步骤见 [README](../README.md#代码结构与联动点)；连接层、更新与安装都不需要改。

**模块留在进程之外的状态**（限速的 tc 规则、防火墙规则表、诊断临时单元等）：设计时就要说清正常停止、更新换进程（不经停止）、崩溃、模块关闭和卸载五种情况各怎样处理：清理，或在 Cloud ADR 写明接受的残留。清理只动自己做了标记的部分，并登记进 `modules.go` 的残留清单，模块关闭与卸载都由它执行。限速和诊断在启动时清掉上一个进程的残留；防火墙相反，规则表一直保留，因为每次发布和改配置都会重启 Agent，清理会让节点每次都失去保护、转发线路每次都断。

## 5. 本地操作状态

操作日志保证一次性任务在断线、重启和重复下发时都只执行一次。握手、重放和同组互斥的规则见 [PROTOCOL.md](PROTOCOL.md#operation)，本地的做法是：

- 执行前先写入进行中的记录，得到终态后移入最近历史。同一进程里的重复调用加入正在进行的执行；只有没有实时执行的进行中记录，才按重启恢复处理。
- 最近历史保留 64 条，只存重发所需的编号、类型、互斥组、时间、终态 code 和最多 8 KiB 的结果；不保存命令内容、面板密码、SOCKS5 登录或脚本输出。
- 未知或损坏的状态文件会被拒绝，不会静默重置：重置等于忘记做过什么，可能再执行一次。

## 6. 公网 IP 观察

何时上报、怎样核对换 IP 的结果见 [PROTOCOL.md](PROTOCOL.md#ip-观察changeip-与-ipv4-核对)。

- 地址来自固定的 HTTPS 来源 `api.ipify.org` 和 Cloudflare trace，明确按 IPv4 或 IPv6 建立连接；每次观察都新开连接，因为已有的连接在换网后可能仍走旧地址。拒绝重定向、非公网地址和过大的响应。
- 地址历史只在 Cloud。节点上唯一持久的 IP 状态是进行中的换 IP 核对，触发前写入，结果被 Cloud 确认后清除。
- 观察器出现不可恢复的状态错误时整个 Agent 退出、由 systemd 重启，避免“WSS 在线但已停止观察”。

## 7. SOCKS5 与 IPQuality

SOCKS5 的端口和登录属于目标节点的 `socks5` 模块，Agent 不运行代理。Runner 没有任何代理配置：每次检测由 Cloud 把目标的登录放进任务，Runner 只在执行期间持有，所以增删目标或改密码都不需要改动 Runner。执行与结果判定见 [PROTOCOL.md](PROTOCOL.md#ipqualityexecute)。

程序内固定官方 IPQuality 脚本的 commit 与 SHA-256（`internal/modules/ipqualityrunner/script/pin.go`）。脚本按摘要存放，所以候选版本改变固定版本不影响可回退的旧版本；新部署确定生效后才删除其他脚本。CI 会实际下载并核对固定的脚本与 Debian 依赖。

固定版本只防脚本代码变化：脚本会把数据源返回的内容代入 shell 与 awk 代码执行，控制某个数据源的人就能在脚本里执行命令。因此 Runner 以 `nobody` 运行脚本，读不到 Agent root 专有的身份、配置与状态，Agent service 的沙盒照样约束它；本地 relay 只接受 IP 地址、不接受域名，只转发到公网地址且不转发到目标自己的 IPv4，所以脚本借目标的代理连不到目标回环、内网地址与这个 IPv4 上的服务；目标另有的公网地址（如 IPv6）上监听全部地址的服务仍可达。`nobody` 仍连得上 Runner 本机只监听回环的服务（如不要密码的 Xray API），所以 Runner 只开在没有客户的机器上。

通过代理运行不等于直接在目标主机运行：依赖 Runner DNS 或直连网络的脚本检查应在验收时识别，并标记或省略。

## 8. 安装与自动更新

**磁盘布局固定为 A/B 两个 slot。** `/usr/local/lib/akastr-agent/slots/{a,b}` 各放一份程序与配置，`current` 符号链接指向正在使用的 slot，systemd 只启动 `current`。切换就是一次原子 rename，另一个 slot 自然就是上一版。identity 与状态目录不属于 slot，自动更新不改写它们。

**安装（fix-forward）。** `install.sh` 只下载并核对批准版本的程序，其余由 `akastr-agent install` 完成：取锁 → 核对归属（已有 identity 属于别的节点，或有执行状态却没有 identity，都拒绝）→ 取回并解密配置 → 准备模块需要的命令与脚本 → 写入非活动 slot 并验证 → 生成新 Ed25519 key 并注册。注册成功前旧部署照常运行；成功后停止服务、写入 identity、切换 `current`、清掉更新记录、写入 unit 并重启。unit 只由安装写入，节点在 `node.software` 里报告它是否仍是本版本的内容。任何一步失败都重跑同一命令修复，不做本机回滚。卸载由程序完成，复用各模块“关掉模块”时的清理。

**自动更新。** 主进程发现目标后把新版本写入非活动 slot，由候选程序自己验证配置，再原地替换进程；候选被主控接受后才切换 `current`，否则退出，systemd 重启的仍是旧版本。所以坏版本不会取代能用的版本，连续失败后的暂停也避免了重启风暴。检查、验证、时限与重试的规则见 [PROTOCOL.md](PROTOCOL.md#更新检查)。

**service。** 唯一主 service 为 `Type=notify`、`ProtectSystem=strict`，只可写状态目录与 `/usr/local/lib/akastr-agent`。本地依赖损坏、模块无法启动时（`runtime_initialization_failed`）只保留更新检查，以便接收修复版本或配置。
