# Akastr Agent 架构

## 1. 进程模型

每个安装实例只存在一个 `akastr-agent.service` 和一个 Go 主进程。主进程主动连接 AkastrCloud 的 WSS 控制端点，并在内部检查主控批准的更新（见第 8 节）；节点没有额外 updater service、timer 或常驻辅助进程，也不开放通用管理 HTTP 服务。实例只公布配置中明确启用的能力。

每项能力是一个可单独开关的模块：公网 IP 观察、ChangeIP、SOCKS5 端点描述、3x-ui 客户端管理、限速、连接记录、路由、诊断、防火墙、监控、IPQuality Runner。节点配置里出现哪个模块就启用哪个（格式见 [PROTOCOL.md](PROTOCOL.md#节点配置与模块)）。同一个二进制服务所有节点，模块可以任意组合，只受技术依赖约束（ChangeIP 需要公网 IP 观察，限速、连接记录与路由需要 3x-ui 客户端管理）；Runner 可以有多台，由 Cloud 分配检测。

项目只发布 Debian 12/13 amd64 binary 和版本专用的 `install.sh`。节点由后台先创建，得到节点 UUID 与长期机器 token；provider secret 只在以机器 token 加密的持久 bootstrap 里，不以明文进入 PostgreSQL。节点上的配置就是 Cloud 下发的 bootstrap 明文，Agent 不再转写成第二种格式。配置有单调的 desired/applied revision，两者不等时 Cloud 不派发操作；配置更新由主进程自动取回收敛，不需要重跑安装命令。

## 2. 主控边界

AkastrCloud 持有所有持久业务决策。Agent 不知道 Telegram 用户、订阅、每日限额、通知偏好、ChangeIP 预设或自动更换规则。

主控派发一次 IPQuality 前必须同时取得两种资源：

1. 目标节点上没有冲突的 ChangeIP 操作；
2. 对应 Runner 有一个空闲执行槽。

请求合并、次数限制及缓存失效由 [Cloud Carpool 契约](https://github.com/akastrmix/AkastrCloud/blob/main/docs/CARPOOL.md#5-changeip-与-ipquality)定义，Agent 不维护第二套业务缓存。

机器 token 只用于 HTTPS bootstrap 和注册；日常 WSS 与更新检查通过 Ed25519 身份认证。Cloud 核对当前部署、配置和能力后才允许业务执行。消息按至少一次投递，本地日志和数据库唯一约束共同保证执行与结果幂等；认证格式、消息字段及握手顺序以 [PROTOCOL.md](PROTOCOL.md) 为准。

## 3. 目标节点网络模型

目标节点按动态公网 IPv4 网络设计，而不是按“请求发出后连接保持稳定”的普通 RPC 环境设计。正式支持的运行模型包含以下事实：

- 公网 IPv4 可以在没有 ChangeIP command 时自然变化；此类变化由常驻观察器独立上报。
- ChangeIP provider 只负责触发服务商或本机网络动作。HTTP `200` 或固定程序退出码 `0` 只证明触发被明确接受，不证明地址已经改变。
- provider 被触发后，节点可能立即断网，WSS、HTTP 响应或本地进程结果都可能来不及返回。连接中断不能单独解释为执行失败，也不能据此再次调用 provider。
- 网络恢复后可能获得新 IPv4，也可能仍是原 IPv4。实际结果只由持续的公网 IPv4 观察收敛，不由 provider 返回文本或 WSS 是否及时断开推断。
- WSS 使用相同本地身份自动重连；command、待确认 IPv4 事件和核对状态先持久化，因此消息可以乱序或跨重启送达，而本地网络动作不会重复执行。
- 最近一次有效公网 IPv4 同时是 SOCKS5 公布地址的来源，也是 AkastrCloud 划分 IPQuality 缓存代际的依据；未取得有效公网 IPv4 时不应把节点当作可用代理目标。

典型流程是：Cloud 下发 command → Agent 持久化并触发 provider → 节点可能立即断网 → 网络恢复后 WSS 重连 → IPv4 观察器上报新地址，或确认仍为旧地址 → Cloud 收敛原 ChangeIP session。具体消息与核对契约见 [PROTOCOL.md](PROTOCOL.md)；业务等待窗口、冷却、通知和缓存规则由 AkastrCloud 的 Carpool 契约负责。

WSS 的拨号、认证与试运行提交共用 30 秒建立窗口；会话中每 30 秒发送 Ping，10 秒无 Pong 即断开并按退避重连（稳定 30 秒以上的连接断开后从 1 秒退避重来）。这只管理连接：不取消正在执行的操作，不清除待确认事实，重连后按持久状态重放，**不会因断网再次触发 ChangeIP**。

## 4. 包职责

- `internal/config`：严格读取节点配置的外层；各模块的配置段由模块自己校验。
- `internal/module`：模块接入的五种形态——不可重复的一次性任务（`Commands`）、Cloud 下发并可反复应用的目标状态（`Desired`）、节点主动上报的事实（`Reporter`）、跟随本机变化的常驻工作（`Worker`）、一问一答且不保存任何东西的查询（`Queries`，只用于重做无副作用的工作；回答随会话丢失就重新问）。另有模块共用的现成实现：`Latest` 是只报最新一份的上报器（启动时、每个周期和每次连接就绪各采样一次，未确认的报告遇到不同内容就被替换、不排队），`xui` 快照、防火墙状态与监控都用它；`Cleanup` 是启动时清理上一个进程残留的常驻 worker（失败按间隔重试，成功后空等到进程结束），限速、连接记录、防火墙与诊断都用它，它们登记在 `internal/app/modules.go` 的同一份残留清单里：部署为关掉的模块运行对应一项，卸载时全部运行一次。
- `internal/modules/*`：每个模块一个目录，放齐它的全部代码：配置段、命令、目标、上报与回执、它在 Root 与自己状态目录下的文件，以及只供它使用的执行方式（子包）；`internal/app/modules.go` 是唯一列出全部模块并连接依赖的地方。
- `internal/layout`：固定的磁盘布局——A/B 两个 slot、`current` 原子切换、安装/更新共用的锁，以及状态目录 StateDir 的分法：顶层只有子目录，操作记录在 `operations/`、更新记录在 `update/`，每个模块的状态在以模块键命名的子目录里；不认识任何模块的文件。
- `internal/state`：带 schema 标记的原子 JSON 状态持久化。
- `internal/operation`：统一拥有实时执行、终态重放、重启恢复、本地 exclusive group 和有界操作日志；不保存 command payload。能力 handler 只提供执行和恢复结果，不各自维护 journal 流程。
- `internal/desired`：保存各 `Desired` 模块的目标（只在内存）、决定何时应用（变化后、定期、失败退避）并回报状态；不认识任何模块。
- `internal/lifecycle`：command execution 与自动更新共用的进程级 lease；不保存持久业务状态。
- `internal/modules/ipwatch`：通过固定 HTTPS 来源独立观察公网 IPv4/IPv6，只把进行中的 ChangeIP 核对（含尚未确认的结果）保存在 `StateDir/ip_watch/state.json`。
- `internal/modules/changeip`：换 IP 模块；统一描述明确触发、结果未知和明确失败，并按自己的配置选择触发方式：HTTP 方式只用固定路径的 curl、只认 HTTP `200`，本机程序方式不经 shell、不带参数运行配置指定的程序。
- `internal/modules/xui`：按目标对齐本机 3x-ui 中 `ak-` 前缀的受管客户端，每分钟上报快照：入站、受管客户端的流量（Xray 自己的计数，客户用量的唯一来源）、连接账本里它们的 TCP 连接数，以及 Xray 是否走内核直传（直传时 Vision 下载要到连接结束才计入）。本机 3x-ui 适配集中在这里，不新增监听端口；Cloud 计算每个受管客户端的业务目标（启停、上限、重置），Agent 只对齐 `ak-` 前缀的客户端，不接管其他客户端，也不生成链接。唯一的持久文件是 `StateDir/xui/state.json`：每个客户端已执行的流量重置序号（防止重复清零），以及 Shadowsocks 2022 写入后尚未完成的 Xray 重启。待重启标记先写盘再写面板；重置记录在写盘失败时留在内存并在下一轮补写，因此不会重复重置。文件缺失视为空状态，内容不完整则拒绝启动。
- `internal/xray`：本机 Xray 的共用读取，不认识任何模块，同一份日志只读一次，由 `internal/app` 分给账本和连接记录。根包判断哪些 Xray 用户（3x-ui 客户端的 email）归 Cloud 管，`xui`、限速、连接记录与路由共用这一份。`process` 找到 3x-ui 所运行的唯一 Xray 进程（面板读版本号、出站检测临时起的 `xray_test_*.json` 与 Agent 自己运行的不算），读出它的程序、配置文件路径、geo 文件位置和是否直传（环境变量只读这两项）；`accesslog` 跟读 3x-ui 所运行 Xray 的访问日志（截断时从 3x-ui 的副本补读），逐行交出“入站端口 + 来源地址:端口 → 用户”以及原始时间、目标、出站和是否进了 `blackhole` 出站（读 Xray 正在运行的配置得知），不保存连接；`ledger` 是唯一的连接账本：把这些行绑定到内核的 TCP 连接上，数出每个用户当前的连接，把每个用户的连接与 UDP 流交给限速，并在绑定的连接确认关闭后告诉连接记录它的那一行、按内核计数的流量和承载的请求数。它不汇总用户流量。
- `internal/panel`：本机 3x-ui 面板的客户端，`xui`、`routing` 模块与访问日志共用一个登录（出站检测另用一个会话，测试的几秒不挡住其他调用）：列入站、增删改客户端、重置流量、读写 Xray 模板、经面板重启 Xray。路径和请求体都固定在这里，Cloud 不能指定。
- `internal/modules/routing`：把 Cloud 算好的整台节点路由（默认出站、`ak-o-` 受管出站和规则表）先写进 3x-ui 的 Xray 模板，再用运行中那个 Xray 程序的 `api` 子命令热更新；什么时候经面板重启 Xray 见 [PROTOCOL.md](PROTOCOL.md#routing)。配置经标准输入交给 Xray，不落盘。它在进程外留下的状态是模板和运行配置，关闭或卸载时保留（Cloud ADR 0099）。每 5 分钟还用面板自带的出站测试把每个 `ak-o-` 出站测一遍并上报（`routing.outbound_health`，Cloud ADR 0106），测试用面板临时起的 Xray，不碰运行中的那个。
- `internal/modules/diagnostics`：在一次性 systemd 沙盒里运行 Cloud 转来的诊断脚本（Cloud ADR 0102）：临时用户、只多给读取任何文件（节点身份目录除外）的权限、整个文件系统只读（临时目录在内存里）、写不进 journal、连不上本机端口（每次运行前先探测，挡不住就不跑）、有时间与资源上限，脚本结束时单元连同它启动的进程一起消失。一次只跑一个；输出只回答一次，不落盘、不进日志。进程外留下的是运行中的单元：会话结束或到时限时停掉，Agent 停止、更新换进程或崩溃后由下一个进程启动时停掉（模块关闭时也停），没有 Agent 时由单元自己的时限结束；卸载先停服务，同样停掉。
- `internal/modules/connectionrecords`：把受管客户端的日志行和连接结束事件变成记录，写进节点磁盘上的有界队列，分批上报，收到回执才删除；重启时从上次写进队列的最后一行补读日志，丢掉的记录和没读回的日志作为缺口上报。
- `internal/hostroute`：读本机各路由表里 IPv4、IPv6 默认路由所在的网卡，限速、防火墙与监控共用；不认识任何模块。
- `internal/sockdiag`：经 netlink sock_diag 读取本机 TCP 连接及其收发字节，并订阅连接关闭时的最终计数；不运行外部程序，不认识任何模块。
- `internal/netpolicy`：判断 IPv4/IPv6 地址是否为公网可达地址，`ipwatch`、IPQuality 脚本与协议校验共用；不认识任何模块。
- `internal/modules/ratelimit`：按目标把指定用户的下载限速。按连接账本中的连接与 UDP 流，在默认路由网卡的 clsact egress 上加 flower 过滤，同一组共用一个 police；失败时撤掉自己的全部规则（宁可不限）。
- `internal/modules/firewall`：把 Cloud 算好的入站筛选与端口转发目标渲染成一张 nftables 表 `inet akastr_firewall`（骨架与顺序在 Agent，Cloud 只给带类型的事实，见 [PROTOCOL.md](PROTOCOL.md#firewall)），规则经标准输入交给固定路径的 `nft`。改表前后各新开一条到控制地址的连接确认 Cloud 可达，装上后连不通就装回上一份，并记住这份目标不再重装；只有集合成员变化（域名解析结果、地址增减、转发增删改、默认路由换网卡）时在一个事务里替换成员，不换表也不探测。转发成员每次应用都先同步，不受“失败不再重装”卡住；转发改目标或删掉后，经 netlink 删掉还走旧目标的连接跟踪记录。连接跟踪上限与 IPv4 转发开关经一次性 root 单元调整（本模块仅有的高权限动作，程序与参数固定）。每分钟上报 `firewall.status`：实际模式、sshd 端口、监听端口、连接跟踪用量、命中记录、域名解析结果与本机其他表的名字。进程外留下的是这张表、调高的连接跟踪上限、打开的转发开关和 `StateDir/firewall/state.json`：正常停止、更新换进程和崩溃时都原样保留（Agent 每次发布和改配置都会重启，照限速“启动即清理”会让落地机每次发布都暴露、转发线路每次都断），新进程见表在就不动，机器重启后（转发开关随重启关闭）先开转发开关再按状态文件装回，控制连接等这一步做完才建立（模块实现 `module.Starter`）；模块关闭后的下一个进程和卸载（删除程序前）先按记录关回自己打开的转发开关（关不掉就保留表和状态文件，下次再试），再删表、清理转发的旧连接，最后删状态目录。转发开关只在状态文件记着“这次开机由本 Agent 打开”时才关，Docker 这类本来就开着转发的机器从不关。连接跟踪上限保留到机器重启（Cloud ADR 0109 接受的残留）。
- `internal/modules/software`：唯一没有开关、每个 Agent 都发的上报 `node.software`（Cloud ADR 0118）：systemd unit 是否与本版本安装器写出的逐字相同，开了 `xui` 时 3x-ui 与 Xray 的实际版本及本 Agent 验证过的版本。版本按 Xray 进程读一次（换 Xray 或更新面板都会重启它），Xray 没在运行时报 null。
- `internal/modules/metrics`：每分钟读一次 `/proc`、`/sys` 和 `/etc/os-release`，上报 `metrics.sample`（运行状态、带硬件设备的网卡的开机累计计数、基本信息）；`systemd-detect-virt` 每个进程只运行一次。上一份 CPU 读数只在内存里，流量增量由 Cloud 按开机编号求差，本机不存状态。
- `internal/modules/ipqualityrunner/script`：用任务带来的 SOCKS5 登录执行 checksum 固定的 Bash 脚本；执行前后验证代理 IPv4，并有界解析输出。
- `internal/identity`、`internal/protocol`、`internal/transport`：本地 Ed25519 身份和可重连的受控 WSS 通道。
- `internal/install`：一次安装命令的全部收敛步骤（第 8 节）；安装时下载密封配置，以节点 UUID 作为 AAD 完成认证解密。
- `internal/update`：进程内更新检查与候选版本启动（第 8 节）。
- `internal/app`：解析启用的模块并组成运行时；连接层只收发消息，命令、上报与确认都交给对应模块。
- `internal/daemon`：组织 WSS、更新循环、候选版本激活与退出；CLI 只负责参数和进程信号。

新增能力：在 `internal/modules` 下新建模块目录，实现 `module.Commands`、`module.Desired`、`module.Reporter`、`module.Worker` 或 `module.Queries` 中合适的形态，在 `internal/app/modules.go` 加一个字段和它的解析、构建分支，并在 [PROTOCOL.md](PROTOCOL.md#节点配置与模块) 登记配置段以及它的命令类型、[目标格式](PROTOCOL.md#目标状态)、[上报 kind](PROTOCOL.md#上报与回执)或[查询消息](PROTOCOL.md#诊断)。连接层、更新与安装都不需要改。模块若在进程之外留下状态（例如限速的 tc 规则、防火墙规则），设计时就要说清这些状态在正常停止、更新换进程（不经停止）、崩溃、模块关闭和卸载时怎样处理：清理，或在 Cloud ADR 写明接受的残留；清理只动自己做了标记的部分，并登记进 `modules.go` 的残留清单，模块关闭与卸载都由它执行。

节点配置只放模块开关和很少变化的设置：配置一变，整个进程就经第 8 节的更新路径重启，新配置先校验，失败回到旧 slot。经常变化的业务数据（例如防火墙规则、xray 用户）不进节点配置，否则每次修改都会重启节点；Cloud 通过 WSS 以[目标状态](PROTOCOL.md#目标状态)下发，`Desired` 模块对比本机现状，只改有差别的部分。同一目标重复应用结果不变，所以断线后全量重发、定期纠正手工改动都是安全的；只有不可重复的动作才用 operation。

## 5. 本地操作状态

同一进程的重复调用加入正在进行的执行；只有没有实时执行的 active journal 才按重启恢复处理。每个可执行操作都有一个 exclusive group。引擎在执行前持久化 active 记录，得到终态后再移动到有界 recent 历史。即使主控调度错误，同一组内的第二个操作也会被本地拒绝：它不执行，只回一个失败结果 `operation_busy`，连接和进程照常。

操作记录保存 operation ID、kind、exclusive group、时间、状态、稳定终态 code 和最多 8 KiB 的终态结果，最近历史保持 64 条。操作记录不保存 offer payload、面板密码、IPQuality 临时 SOCKS5 凭据或脚本输出。

终态记录只包含重发所需的有界安全结果。Cloud 的 accepted ack 是执行授权：Cloud 已持久 acceptance 但节点尚未收到 ack 就断线时，相同 offer 可在原窗口后重新握手并开始一次本地执行；从未 accepted 的过期 command 得不到授权。进程重启后的 active ChangeIP 记录直接收敛为 `change_trigger_unknown`，其他 active 操作按各自恢复语义处理，ChangeIP/IPQuality provider 不会再次执行；recent 终态直接重放。未知或损坏的状态 schema 会被拒绝，不会被静默重置。

## 6. 公网 IP 观察

观察器通过固定 HTTPS 来源 `api.ipify.org` 和 Cloudflare trace 获取公网地址，明确按 IPv4 或 IPv6 建立连接，拒绝重定向、非公网地址和过大响应。IPv4 的非公网范围包括 private、loopback、link-local、CGNAT、文档/基准测试、组播和保留网段。

- Target 的 IPv4 watch 始终启用。地址历史只在 Cloud：每个进程与每次业务连接先观察并上报当前地址（`ip.address`），之后只在地址变化时上报；未确认的上报被新会话的上报取代，本地不保存地址。**当前会话的 IPv4 上报被确认前不接受 ChangeIP。**
- `observe_ipv6=true` 时 IPv6 独立循环；无公网 IPv6 或探测失败只重试，不影响 IPv4、ChangeIP 或更新前的空闲判断。
- 观察器出现不可恢复的状态错误时整个 Agent 退出、由 systemd 重启，避免出现“WSS 在线但已停止观察”的半失效进程。

ChangeIP handler 在执行 provider 前把 command、旧 IP 和核对起点写入 ChangeIP 核对文件（节点上唯一持久的 IP 状态）。HTTP provider 只有收到 `200` 才返回 `change_triggered`；固定程序退出 `0` 也返回该结果。请求可能已经送达但响应、进程或 WSS 被换 IP 断开的情况返回 `change_trigger_unknown`，不会重发 provider。明确的非 `200`、非零退出或启动失败会取消核对并失败。

唯一的常驻 IPv4 monitor 随后负责事实判定：核对期间改为每 10 秒观察一次；观察到新 IP 时上报带 command ID 的 `ip.address`；触发两分钟后连续两次成功观察仍是旧 IP 时上报 `changeip.unchanged`。换 IP 通常伴随断网，恢复后看到的地址即为结果；网络或观察源失败不计次数。结果先写入核对文件再发送，主控确认前跨断线和进程重启重发同一结果；主控按 command ID 收敛同一次换 IP，且不要求 `operation.result` 必须先到达。只有带 command ID 的变化才归因于换 IP。45 分钟兜底只由 AkastrCloud session 持有，Agent 不维护第二个业务计时器。

## 7. SOCKS5 与 IPQuality

SOCKS5 的端口和登录都属于目标节点的 `socks5` 模块，由 Cloud 从自己保存的配置读取。AkastrCloud 始终把该端口与 Agent 最近一次上报的公网 IPv4 组合为 SOCKS5 入口；如果尚无有效公网 IPv4 观测，就不会派发 IPQuality。Runner 没有任何代理配置：每次检测由 Cloud 把目标的登录放进任务，Runner 只在执行期间持有，因此增删目标或改密码都不需要改动或重启 Runner，多个 Runner 也无需各自配置。

Agent 程序内固定官方 IPQuality 脚本的 commit 与 SHA-256（`internal/modules/ipqualityrunner/script/pin.go`），脚本按摘要存放，候选版本改变固定版本也不会影响可回退的旧版本；新部署确定生效后删除其他摘要的脚本；CI 会实际下载并验证固定输入与 Debian 依赖声明。Runner 使用指定目标的 SOCKS5 端点运行该脚本；执行前后都会通过 SOCKS5 观察 IPv4，并与任务中的预期目标 IPv4 代际比对。代际在完成前变化时，即使脚本退出成功，AkastrCloud 也不会把结果作为该代际的有效报告。

固定版本只防脚本代码变化：脚本会把数据源返回的内容代入 shell 与 awk 代码执行，控制某个数据源的人就能在脚本里执行命令。因此 Runner 以 `nobody` 运行脚本，读不到 Agent root 专有的身份、配置与状态，Agent service 的沙盒照样约束它；本地 relay 只接受 IP 地址、不接受域名，只转发到公网地址且不转发到目标自己的 IPv4，所以脚本借目标的代理连不到目标回环、内网地址与这个 IPv4 上的服务；目标另有的公网地址（如 IPv6）上监听全部地址的服务仍可达。`nobody` 仍连得上 Runner 本机只监听回环的服务（如不要密码的 Xray API），这一点由 Runner 的部署要求承担（[安装教程](INSTALLATION.md#ipquality-runner)）。

官方脚本在仅 IPv4 模式下可能生成有效报告 URL，却返回非零 Bash 状态。因此，“输出中包含有界、有效的 `https://report.check.place/...` URL，且代理 postflight 成功”视为完成；非零退出且没有报告 URL 是 `script_failed`。

通过代理运行不等于直接在目标主机运行：依赖 Runner DNS 或直连网络的脚本检查应在验收时识别，并标记或省略。

## 8. 安装与自动更新

**磁盘布局固定为 A/B 两个 slot。** `/usr/local/lib/akastr-agent/slots/{a,b}` 各放一份程序与配置，`current` 符号链接指向正在使用的 slot，systemd 只启动 `current`。切换就是一次原子 rename；另一个 slot 自然就是上一版，不需要清理逻辑。identity 在 `/etc/akastr-agent`，执行日志与各模块状态在 `/var/lib/akastr-agent`，二者都不属于 slot，安装和更新都不改写它们；同一目录的 `update/` 只放进行中或失败的更新，新部署生效后删除。

**安装（fix-forward）。** `install.sh` 只下载并核对批准版本的程序，其余由 `akastr-agent install` 完成：取锁 → 核对归属（已有 identity 属于别的节点，或有执行状态却没有 identity，都拒绝）→ 取回并解密配置 → Runner 安装依赖与固定版本脚本 → 写入非活动 slot 并验证运行依赖 → 生成新 Ed25519 key 并注册。注册成功前旧部署照常运行；成功后停止服务、写入 identity、切换 `current`、清掉更新记录与下载残片、写入 unit 并重启。unit 只由安装写入，节点在 `node.software` 里报告它是否仍是本版本的内容。任何一步失败都重跑同一命令修复，不做本机回滚。卸载由程序完成，复用各模块“关掉模块”时的清理。

**自动更新。** 主进程每 60 秒、以及业务连接每次结束或就绪时，向 Cloud 发一次签名的更新检查（协议见 [PROTOCOL.md](PROTOCOL.md#更新检查)）。发现目标后：

- 下载目标程序：不限总时长，只有 1 分钟收不到数据才放弃本次；已收到的部分按目标摘要保存在状态目录，下次检查时续传，核对摘要后才使用；
- 把目标程序与配置写入非活动 slot，由候选程序自己执行 `version` 与 `prepare` 验证；
- 取得进程级更新 lease 并确认本地没有进行中的 operation 或 ChangeIP 核对，否则稍后重试；
- 在 `update/attempt.json` 记下一次尝试后，以候选程序原地替换进程；
- 候选程序收到 `hello.accepted` 后先切换 `current`、删掉尝试记录，再处理业务；45 秒内未被接受就记录原因并退出，systemd 重启仍指向旧 slot 的 `current`。

同一目标连续失败两次后暂停，每六小时再自动试一次，所以临时故障能自行恢复，坏版本也不会造成重启风暴。失败原因随下一次检查上报，后台显示在节点详情中。

**进程与 service。** 唯一主 service 为 `Type=notify`、`ProtectSystem=strict`，只可写状态目录与 `/usr/local/lib/akastr-agent`。本地依赖损坏导致运行时构建失败时记录 `runtime_initialization_failed`，只保留更新检查，以便接收修复版本或配置。不提供手工 `--update` 或本地回退 CLI；身份或部署损坏时用后台一键命令修复。

更新检查的请求/响应与 `version`、`prepare`、`run` 三个 CLI 是旧版本升级到新版本所依赖的稳定契约，改变它们须单独设计迁移方案。

## 9. 节点接入边界

操作者必须从 AkastrCloud 后台生成完整的一键命令，按 [安装与使用教程](INSTALLATION.md) 安装或重装。Agent 不提供 HTTP 控制面；未接入或离线的节点由主控安全拒绝操作。
