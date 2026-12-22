# Akastr Agent 安装与使用教程

本文面向节点操作者。所有参数均在 AkastrCloud 后台填写；后台返回一行版本化安装命令，VPS 执行时不会询问节点名称、模式、WSS、ChangeIP、SOCKS5 或 token。后台中的节点是持久对象：同一命令可用于空白 VPS、覆盖安装或修复，不必先卸载。

## 1. 支持范围

安装环境必须满足：

- Debian 12 或 Debian 13；
- `x86_64` / `amd64`；
- systemd；
- root 用户直接操作；安装和管理命令不依赖 `sudo`；
- 能访问 AkastrCloud HTTPS/WSS 与 GitHub release；Runner 还需访问 GitHub 上固定 commit 的官方 IPQuality 脚本。

不发布 ARM 版本，也不支持 Ubuntu、Alpine、OpenRC、容器或 Windows service。节点不需要 Git、Go、Node.js，也不用手写 JSON 或校验 SHA-256。

先检查主机：

```bash
uname -m
ps -p 1 -o comm=
. /etc/os-release
printf '%s %s\n' "$ID" "$VERSION_ID"
```

预期依次看到 `x86_64`、`systemd`、`debian 12` 或 `debian 13`。如果主机还没有 `curl`：

```bash
apt-get update
apt-get install --yes ca-certificates curl
```

## 2. 在后台填写全部参数

进入 AkastrCloud 后台的“节点管理”，添加节点并填写名称。每项能力是一个模块，表单里一张卡片、一个开关；关掉的模块不会下发到节点。模块可以任意组合：

- 公网 IP 观察：开启换 IP 时必须开启（开关锁定）。检查间隔 10–300 秒，一般保持 60 秒；可选同时观察 IPv6，无公网 IPv6 时忽略；
- 换 IP：粘贴服务商完整 `curl` 命令，或填写固定本机程序；关闭时若该节点仍有启用的自动换 IP 计划或待执行任务，后台会拒绝保存；
- SOCKS5 入口：已有代理的端口、用户名和密码，供 IPQuality 检测使用；
- 3x-ui 代理交付：面板的本机地址（`127.0.0.1` 或 `::1`，含路径）、账号与密码；须关闭 3x-ui 自带的订阅服务，对齐规则见 [PROTOCOL.md](PROTOCOL.md#xui)。还须按下文[关闭 Xray 内核直传](#3x-ui-节点关闭-xray-内核直传)，否则 Reality（Vision）的下载要到连接结束才计入用量，后台显示“实时计数未开启”，这台节点不做公平使用判定。要看连接数、限速或留连接记录，还须在 3x-ui 面板的 Xray 设置里把访问日志（Access Log）设为 `./access.log`，并保持“地址掩码”（Mask Address）为空：Agent 靠这份日志认出每条连接属于谁；没开时后台显示原因；
- 限速：需要同时开启 3x-ui，并按上一条开启访问日志；没开时后台显示“访问日志不可用”。限速规则见 [PROTOCOL.md](PROTOCOL.md#rate_limit)；
- 连接记录：需要同时开启 3x-ui，并按上文开启访问日志；没开时没有记录。上报内容见 [PROTOCOL.md](PROTOCOL.md#上报与回执)；
- 路由接管：需要同时开启 3x-ui。开启前在 3x-ui 面板做一次数据库备份，并在 Cloud 节点详情的“路由”里核对最终规则表；首次开启会经面板重启一次 Xray，之后在面板里改路由和出站不会长久生效（DNS 等其余设置照常）。关闭后保留最后写入的配置，交还面板手动管理。规则见 [PROTOCOL.md](PROTOCOL.md#routing)；
- 诊断：默认关闭；开启后仅在主控打开 AI 授权期间接受一次性只读 systemd 沙盒脚本，输出不落盘、不进日志，规则见 [PROTOCOL.md](PROTOCOL.md#诊断)；
- 防火墙：筛选发往本机的入站，并为“经前置组”的入口和自定义转发做端口转发；在 Cloud 节点详情的“防火墙”里管理，封禁名单与管理白名单在“策略 → 封禁名单”，首次开启模块时是“关闭”模式，没有转发时不装任何规则；关掉再打开沿用上次的模式和规则。有转发时 Agent 在运行时打开 IPv4 转发开关（不写配置文件，重启后由 Agent 重新打开）；装了 Docker 的机器上 Docker 会把过路的包挡掉，做不了前置机。需要节点上的 `nft`（Debian 包 `nftables`，有的服务商镜像不带）：安装命令会补装；在已装好的节点上后来才开启时，若没有 `nft`，节点不接受新配置，后台显示“节点不接受当前配置”，在节点上重跑安装命令即可。机器上已有 fail2ban 等别的规则表时保留它们。规则见 [PROTOCOL.md](PROTOCOL.md#firewall)；
- 监控：新建节点时默认开启。每分钟上报 CPU、内存、硬盘、连接数和网卡流量计数，在 Cloud 节点详情的“监控”里查看，并可设置每月流量额度；只读系统数据，不需要安装别的软件。统计哪些网卡见 [PROTOCOL.md](PROTOCOL.md#上报与回执)，开启后在“监控”的基本信息里核对一次；
- IPQuality Runner：见下文，可以开多台。

服务商接口方式直接粘贴完整命令，例如 `curl -X POST -H "Authorization: Bearer …" https://example.com/changeIP/`。后台只接受 HTTPS、POST、一个 Bearer header 和一个 URL，再解析成结构化配置；它不会执行这段文本，也不会把 token 拆成另一个输入框。该 secret 不进入安装命令，最终只存在于节点上 root-only 的配置文件。

“固定本机程序”填写节点上已有程序或脚本的干净绝对路径，例如 `/usr/local/bin/changeip`。Agent 以 root 身份不带参数运行它：后台只能选节点上已有的程序，不能交给它别的代码去执行；需要参数的服务商脚本，由节点上有 root 的人另写一个包装脚本。程序必须是 Agent service 可读取的非 symlink regular file 并具有执行权限；脚本需要有效 shebang。它不接受相对路径、控制字符，以及 sandbox 隐藏的 home、runtime user 或临时目录（安装器在 sandbox 外检查配置，这类路径会通过检查，service 却看不到它而无法启动）。

公布 SOCKS5 只描述已有代理，Agent 不安装、不配置代理服务。填写 1–65535 的监听端口和该代理的用户名、密码；登录只用于主控派发 IPQuality 检测，不进入安装命令或列表。主控始终使用 Agent 最近一次观测到的公网 IPv4，不使用域名或手填 IP。节点尚未上报过公网 IPv4 时不会派发 IPQuality。

### 3x-ui 节点：关闭 Xray 内核直传

Xray 默认把 Vision 连接的下载交给系统内核直接转发（splice），自己不经手，要到连接结束才把这些字节记进用户统计，所以长下载在进行中看不到用量。关闭后由 Xray 自己搬运，随传随计；网络上看到的流量不变，代价是节点每下载 1 GB 多用约 3 秒 CPU（2026-10-27 在测试节点实测）。

在 3x-ui 节点上以 root 执行一次。**重启 x-ui 会断开这台机器上的全部代理连接**，客户端一般会自动重连，请选在不忙的时候：

```sh
mkdir -p /etc/systemd/system/x-ui.service.d
printf '[Service]\nEnvironment=XRAY_BUF_SPLICE=disable\n' > /etc/systemd/system/x-ui.service.d/akastr-usage.conf
systemctl daemon-reload && systemctl restart x-ui
```

这是一个单独的文件，不改 3x-ui 自己的服务文件，3x-ui 升级一般会保留它；万一失效，后台的节点详情会显示“实时计数未开启”，重做一次即可。Agent 只读取 Xray 进程是否带着这个设置，不会自己改它；卸载 Agent 也不会撤销它。要恢复直传，删除 `/etc/systemd/system/x-ui.service.d/akastr-usage.conf` 后同样执行 `systemctl daemon-reload && systemctl restart x-ui`。

### IPQuality Runner

Runner 模块没有设置项。可检测的就是开启了 SOCKS5 入口的节点；每次检测时主控把该节点的代理登录随任务发给 Runner，Runner 不保存任何代理密码，也不写入日志。

Runner 只开在没有客户的机器上，原因见 [架构说明](ARCHITECTURE.md#7-socks5-与-ipquality)。

Runner 固定使用官方 [xykt/IPQuality](https://github.com/xykt/IPQuality)，具体 commit 与 SHA-256 见 [`pin.go`](../internal/modules/ipqualityrunner/script/pin.go)；脚本运行时下载并代入 shell 的 DNSBL 列表也改从同一 commit 读取，不跟随上游 main 分支。每台并发严格为 1，AkastrCloud 把检测分给空闲的 Runner，都忙时持久排队。除作为安装前置的 `curl` 外，安装器只在缺少 Runner 命令时安装 `bash`、`jq`、`bc`、`netcat-openbsd`、`dnsutils` 和 `iproute2`，并在改动本地 Agent 前确认 `/bin/bash`、`jq`、`curl`、`bc`、`nc`、`dig` 与 `ip` 均可执行。

检测次数与缓存由 [Cloud 换 IP 与检测](https://github.com/akastrmix/AkastrCloud/blob/main/docs/features/changeip.md)管理；重装 Runner 不能绕过限制。

## 3. 添加节点并执行一键命令

点击“添加节点”后，节点会立刻出现在下方列表中，状态为“待安装”，同时显示一键命令。复制完整命令到目标 VPS 执行。命令形态如下，实际安装码由后台填写：

```text
curl -fsSL 'https://origin.akastrmix.com/agent/install.sh?agent_id=节点UUID' | sh -s -- '安装码'
```

上面只展示命令结构；实际安装必须完整复制后台生成的命令，不要手工替换占位符。

不要改写、拆分或公开这行命令。`/agent/install.sh` 只带节点编号、不接收安装码，以不缓存的 302 跳转到这台节点更新渠道（正式版或测试版，见 Cloud ADR 0101）当前批准版本的 GitHub Release installer；同一命令重跑会取得当时批准的版本，而非 GitHub latest，测试版节点重装也不会退回较旧的正式版。命令信任官方 HTTPS 入口及其固定版本 Release 跳转，发布流程验真 installer，installer 内部仍校验 Agent binary 的 SHA-256。

安装码只是 `节点UUID.机器token` 的组合，不是新增凭据或短码兑换服务；脚本拆开后通过环境变量交给 Agent 程序，使用 HTTPS bootstrap `https://origin.akastrmix.com/internal/agents/bootstrap`。机器 token 是长期安装凭据，可能进入 shell history 和安装脚本参数，但不会写入节点磁盘，也不会用于 WSS 日常认证。命令不包含 ChangeIP Bearer、SOCKS5 密码或其他 provider secret。

需要修改配置时点击“修改配置”。后台回填完整配置，包括 ChangeIP curl 原文与 SOCKS5 登录，密码可按需显示；在同一表单修改后保存。内容没有变化时不会更新版本或断开连接；真实修改会保留节点 ID、机器 token 与 identity，递增 configuration revision，并在新配置应用完成前暂停业务派发。保存时会核对你打开表单时的配置版本；若另一页面已修改，保留当前草稿并提示读取最新配置后重新确认。具体编辑契约见 [Cloud 与 Agent 的分工](https://github.com/akastrmix/AkastrCloud/blob/main/docs/AGENT_INTEGRATION.md)。在线 Agent 会立即取回新配置自动应用；离线 Agent 在恢复连接后自动同步，不需要重新执行安装命令。只有人工修复或重装才再次获取同一条一键命令。安装器拒绝覆盖另一个节点的机器，也拒绝接手没有 identity 的执行状态；同节点重装会生成新密钥，但保留执行日志与 IP 状态，残缺状态通过重跑同一命令 fix-forward 收敛。怀疑命令泄露时点击“轮换密钥”，原命令立即失效。

安装过程完全非交互，自动校验程序与脚本、取得密封配置并注册节点。它只管理唯一的 `akastr-agent.service`，完成后仍须按第 5 节验收业务连接。内部安装与更新流程见[架构说明](ARCHITECTURE.md#8-安装与自动更新)。

成功时最后显示：

```text
Akastr Agent <release-version> installed successfully.
```

下载、配置校验、依赖准备和注册都在停止现有 service 前完成；注册失败时旧 Agent 照常运行。注册成功后安装器才停止旧 service、切换到新部署并启动。中途失败不回滚，按报错修复后重跑同一命令。新节点、人工重装和残缺安装使用相同路径；普通配置变更使用第 7 节的自动更新。

## 4. 文件与权限

主要路径：

```text
/etc/akastr-agent/identity.json
/var/lib/akastr-agent/operations/state.json
/var/lib/akastr-agent/update/attempt.json 与 <sha256>.partial（更新进行中或失败后出现，新部署生效后删除）
/var/lib/akastr-agent/ip_watch/state.json（仅在换 IP 核对期间存在内容）
/var/lib/akastr-agent/xui/state.json（执行过流量重置或写入过 Shadowsocks 2022 入站后出现，关掉模块也保留，防止重复清零流量）
/var/lib/akastr-agent/firewall/state.json（仅在开了防火墙模块时存在）
/var/lib/akastr-agent/connection_records/queue.jsonl 与 state.json（仅在开了连接记录模块时存在：待发送的客户访问记录，最多 200 MiB，去掉模块时删除）
/usr/local/lib/akastr-agent/current -> slots/a 或 slots/b
/usr/local/lib/akastr-agent/slots/{a,b}/{akastr-agent,config.json}
/usr/local/lib/akastr-agent/ipquality/<sha256>.sh
/etc/systemd/system/akastr-agent.service
```

`current` 指向正在运行的 slot，另一个 slot 是上一版。`config.json` 就是 Cloud 下发的完整配置，含 ChangeIP Bearer 或 SOCKS5 登录，权限为 `0600`；identity、配置和状态目录都是 root-only。固定程序由操作者在节点上管理，安装器不会写入或卸载。唯一主进程可以写 `/var/lib/akastr-agent` 与 `/usr/local/lib/akastr-agent`；固定程序所在的其他系统目录在 `ProtectSystem=strict` 下只读，home 目录不对 service 开放。

## 5. 安装后验收

在 VPS 执行：

```bash
systemctl is-active akastr-agent.service
systemctl show akastr-agent.service --property=MainPID,ActiveState,SubState,NRestarts
/usr/local/lib/akastr-agent/current/akastr-agent version
/usr/local/lib/akastr-agent/current/akastr-agent prepare --config /usr/local/lib/akastr-agent/current/config.json
journalctl -u akastr-agent.service -n 100 --no-pager
```

正确结果是：系统中只有 `akastr-agent.service`，其状态为 `active`、`MainPID` 非 0、版本与后台批准的 release 一致、`prepare` 成功退出，日志出现 `control connection ready`。service 的 `active` 表示进程运行，不能单独证明业务连接可用。

再回到后台确认节点为“在线”，版本和类型正确；只有在线、且已按当前配置连接过的节点才能接收业务操作。

## 6. 日常使用

Agent 没有供操作者绕过主控的本地换 IP 或 IPQuality 命令。客户与主人从 AkastrCloud/Carpool 发起延迟立即更换、预设更换、自动定时更换和 IPQuality 查询。

Agent 每次连上都通过 WSS 上报当前公网地址，之后地址变化时再次上报。缓存失效与客户通知由 AkastrCloud 处理（[Cloud 通知与两个 Bot](https://github.com/akastrmix/AkastrCloud/blob/main/docs/features/notifications.md)）。

常用只读或服务操作：

```bash
systemctl status akastr-agent.service --no-pager
journalctl -u akastr-agent.service -f
systemctl restart akastr-agent.service
```

开了诊断模块时，经 Cloud 运行过的诊断脚本（原文、结果和时长，不含输出）记在 Agent 日志里：`journalctl -u akastr-agent.service --since today | grep diagnostics`。

不要启动第二个 `akastr-agent run`，不要手工重复注册，也不要修改 `identity.json`、operation state 或 IP observation state。

## 7. 更新、状态与卸载

普通配置修改不需要重新运行安装命令。在 Cloud 的添加/编辑表单管理同一套完整参数，curl 原文、程序路径和 SOCKS5 登录会回填；Cloud 加密保存，主人读取时解密，密码可显示。节点上的自定义程序由操作者准备。新增 Agent 功能由主人发布新版本。两种变更都由主控保存为节点的目标版本与配置，再由 Agent 自动应用：

```mermaid
flowchart TD
    A{变更类型}
    A -->|修改节点配置| B[后台保存配置，主控断开该节点]
    A -->|新增 Agent 功能| C[发布新版，Cloud 后端重启]
    B --> D[节点重连时立即检查更新]
    C --> D
    D -->|节点忙碌| E[保持当前版本，稍后重试]
    E --> D
    D -->|发现变化| F[准备新版本并自行验证]
    F --> G[以新版本重启并连接主控]
    G -->|45 秒内被接受| H[切换为当前部署，恢复业务]
    G -->|失败| I[systemd 自动回到旧版本]
```

节点每 60 秒也会检查一次，离线节点恢复连接后自动同步；正在执行任务时等待空闲。同一版本/配置最多连续试两次；两次都失败时后台节点详情显示失败原因，节点保留旧版本，六小时后自动再试一次。修复后发布新版本或保存新配置会立即重新尝试，也可以在节点上重跑后台一键命令。协议与提交顺序见 [PROTOCOL.md](PROTOCOL.md#更新检查)。

```bash
journalctl -u akastr-agent.service -n 100 --no-pager
```

Agent 不提供 `--update` 或本地回退 CLI。自动更新不重写 systemd unit，也不安装 Debian 依赖包；需要改变这些内容的版本，由主人在发布说明中写明已有节点的处理方式（通常是重跑后台一键命令）。节点上由操作者自行提供的 ChangeIP 程序仍由操作者维护。

日常状态直接从 systemd 读取，不需要再次下载安装器或使用机器 token：

```bash
systemctl --no-pager --full status akastr-agent.service
```

永久卸载使用这台节点所在渠道批准版本的 installer 和显式销毁参数。后台删除节点后会显示这条命令，复制完整命令运行，不要自己拼写：测试版节点的命令指向测试版，换成通用地址会用正式版卸载，漏掉新版本才有的清理。形如：

```bash
curl -fsSL https://github.com/akastrmix/akastr-agent/releases/download/<版本>/install.sh | sh -s -- --uninstall --confirm-destroy-local-agent
```

卸载命令先下载并核对当前批准版本的程序，由它完成卸载：停止唯一 service；用与“关掉模块”相同的清理删除各模块留在进程外的东西（防火墙规则表与经它转发、尚未结束的连接，Agent 自己打开的 IPv4 转发开关，限速规则，诊断临时单元）；再永久删除该 unit、`/etc/akastr-agent`、`/var/lib/akastr-agent`、`/usr/local/lib/akastr-agent`、private key 和本地执行记录。中途失败直接重跑同一卸载命令。执行记录删除后，若主控仍有该节点未完成的任务，重装会被主控拒绝，直到主人处理这些任务。操作者自行管理的固定 ChangeIP 程序不受影响。它不会自动删除后台节点。

3x-ui 节点上，这份执行记录里也有每个受管客户端已执行过的流量重置。面板里还留着受管客户端时（没重装 3x-ui，或重装系统后恢复了 3x-ui 备份），新装的 Agent 不知道哪些重置做过，会把开通满一个计量周期的客户端流量再清零一次。客户订阅的本月已用不受影响，Cloud 会把清零前的用量并入；但这台节点上单独设了上限的账号会从零重新计数。只是重装 Agent 时直接重跑后台一键命令（会保留执行记录），不要先卸载。

## 8. 常见故障

| 现象 | 处理 |
| --- | --- |
| 拒绝系统或架构 | 只支持 Debian 12/13 amd64；不要绕过检测或使用 ARM asset |
| 下载失败并显示 `curl exit code` | 先核对网络/TLS 与版本化 Release 地址；不要改用浮动或 raw 地址 |
| 提示 `pass exactly one install code` 或 usage | 命令被截断或手工改写；回后台重新生成，不要自行拼装 |
| bootstrap 返回 403 | 机器 token 已轮换、节点已删除或 UUID 不匹配；回后台重新取得有效命令 |
| bootstrap authentication failed | 密文、token 或 UUID 不匹配；停止操作，不要尝试绕过认证 |
| `prepare` 或安装报 ChangeIP program | 程序不存在、不是 regular file 或不可执行；先修复固定 provider |
| 安装提示 `another Agent node` / `has no identity` | 这台机器装着别的节点，或留有来源不明的执行状态；确认后用卸载命令清理再安装 |
| `change_triggered` | HTTP provider 收到 `200`，或固定程序退出 `0`；只确认触发，主控继续等待公网 IP 事实 |
| `change_trigger_unknown` | 换 IP 可能让响应、进程或 WSS 提前断开；Agent 不重发 provider，恢复后由常驻 IPv4 monitor 收敛 |
| `http_status_not_200` / `exited_nonzero` | 服务商返回非 `200`，或固定程序非零退出；先修复 provider，Agent 不把它当成已触发。前者会附上服务商的回复，主人在节点任务记录里可以看到 |
| IPQuality 脚本校验失败 | 停止安装；不要更改 checksum 或使用浮动在线脚本 |
| `proxy_preflight_failed` / `proxy_postflight_failed` | 检查目标 SOCKS5 host、端口、凭据和代理稳定性，不要打印密码 |
| `operation_busy` | Agent 收到命令时，同组的上一条命令仍在执行，这条命令未执行。主控正常不会这样派发，出现时查看该节点的命令记录 |
| enrollment 返回 `agent_node_busy` / HTTP 409 | 主控仍有 pending、offered、accepted command 或 active ChangeIP session；等待其终结后重新运行同一安装命令 |
| enrollment 返回 `agent_release_required` | 安装命令引用的 binary 不是主控当前批准 release；回后台重新获取命令 |
| enrollment 返回 `agent_configuration_stale` | 配置在本次注册期间又被修改；重新运行同一条后台一键命令以取得最新 revision |
| service 启动超时 | WSS auth 或 hello 未完成；查看唯一主 service 日志，修复主控、网络或 identity 问题后重跑同一安装命令 |
| service 反复重启 | 查看 `systemctl show`、`journalctl` 并运行 `prepare`；不要删除 state 逃避错误 |
| 后台显示 `update_download_failed` | 节点无法从 GitHub 下载批准版本；检查节点网络，恢复后自动重试 |
| 后台显示 `update_candidate_invalid` | 新版本不接受当前配置或本机缺少依赖；查看日志中 `prepare` 的报错并修复配置或依赖 |
| 后台显示 `candidate_not_ready` / `candidate_runtime_invalid` | 新版本启动后未能在 45 秒内被主控接受，或本机依赖不满足；节点已自动回到旧版本，修复后发布新版本、保存新配置或重跑安装命令 |
| 后台显示 `update_state_invalid` | 本地更新记录或文件写入异常；检查磁盘与权限后重跑后台一键命令 |
| 后台显示“服务文件：需更新” | 新版本改了 systemd unit，自动更新不改它；在节点上重跑后台一键命令 |
| 后台告警“版本未验证” | 面板里的 3x-ui 或 Xray 不是 [PROTOCOL.md](PROTOCOL.md#xui) 记载的版本（常见于在面板里切换了 Xray 版本）；改回记载的版本，或等主人验证新版本并随 Agent 发布 |

## 9. 发布版本

正式发布的命令、前置条件、CI 验真与重跑流程统一见 [Cloud Agent 发布指南](https://github.com/akastrmix/AkastrCloud/blob/main/docs/UPDATE_GUIDE.md#7-agent-发布)。节点在同协议或破坏性业务协议发布后都通过更新检查自动更新，不要求逐节点重装。若更新检查、下载目标或候选程序 CLI 本身不兼容，须另行批准迁移方案。不要绕过同步发布器手工打标签或修改 Cloud pin。

每个版本使用独立的 `releases/download/vX.Y.Z/...` 地址。只有同步流程中的 Cloud backend 激活成功，节点的更新检查才会收到 `update_available`；系统不跟随 GitHub `latest`。发布动作不会创建节点或触发 ChangeIP/IPQuality。
