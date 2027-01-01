# Akastr Agent

Akastr Agent 是 AkastrCloud 服务节点上的轻量被控程序。它以单个 Go 进程（`akastr-agent.service`）主动建立出站 WSS 连接，只执行本机预配置、协议允许的 typed operation，不提供 HTTP 控制面或远程终端；唯一例外是默认关闭的 `diagnostics` 模块，只在一次性只读 systemd 沙盒里运行诊断脚本（读得到凭据且可联网，输出不落盘、不进日志，见 Cloud ADR 0102）。

> 节点操作只走 Akastr Agent；未接入、离线或暂停的节点会被主控安全拒绝操作。

## 职责与模块

Debian 12/13 amd64 节点的唯一推荐入口，是 AkastrCloud 后台生成的一行非交互安装命令（同节点重装和修复可重跑，跨节点覆盖与降级会被拒绝，信任边界与验收见 [安装教程](docs/INSTALLATION.md#3-添加节点并执行一键命令) 与 [安装后验收](docs/INSTALLATION.md#5-安装后验收)）。

节点配置由下列模块按需组合（完整字段与消息契约见 [PROTOCOL.md](docs/PROTOCOL.md#节点配置与模块)）：

| 模块键 | 职责 | 前置依赖 / 说明 |
|---|---|---|
| `ip_watch` | 定时观测公网 IPv4 与可选 IPv6 并主动上报 | 无（ChangeIP 启用时强制锁定开启） |
| `changeip` | 调用 HTTP `POST`（仅 `200` 为明确触发）或固定无参本机程序触发换 IP | 需要 `ip_watch` |
| `ipquality_runner` | 执行固定 commit 与 SHA-256 的官方 IPQuality 脚本（单并发，凭据随任务下发不落盘） | 见 [IPQuality Runner](docs/INSTALLATION.md#ipquality-runner) |
| `xray` | 按目标运行本机的官方 Xray：入站、账号、出站与规则、IPv6 转发和版本；每分钟及状态变化时上报状态、流量计数与 TCP 连接数，每 5 分钟上报出站是否通，应要求回答最近的运行日志 | 独立的 `akastr-xray.service`，见 [架构说明](docs/ARCHITECTURE.md#9-xray) |
| `rate_limit` | 按连接账本在默认路由网卡 `clsact egress` 用 `flower` + `police` 限制下载速率 | 需要 `xray` |
| `connection_records` | 把账号的访问日志与连接关闭时的内核字节/请求数分批上报供审计 | 需要 `xray` |
| `diagnostics` | 默认关闭；在一次性只读 systemd 沙盒内运行主控转来的 bash 诊断脚本 | 仅在主控开启 AI 授权时执行 |
| `firewall` | 用 `inet akastr_firewall` 筛选本机入站并做端口转发，改表前后端到端探测并保留或回退 | 仅开启转发时按 `boot_id` 开 IPv4 转发 |
| `metrics` | 每分钟只读 `/proc`、`/sys` 与网卡硬件统计上报机器状态与累计流量计数 | 无 |

所有业务决策都在 AkastrCloud（通知与权限、换 IP 的安排与时限、检测结果何时复用，见 [Cloud 换 IP 与检测](https://github.com/akastrmix/AkastrCloud/blob/main/docs/features/changeip.md)），重装 Agent 不能绕过。换 IP 后节点可能立即断网，结果只看之后观察到的公网 IPv4，见 [目标节点网络模型](docs/ARCHITECTURE.md#3-目标节点网络模型)。Agent 不发通知、不做离线或资源告警、不执行任意远程命令，也不支持要用浏览器操作的换 IP。

## 代码结构与联动点

```text
cmd/akastr-agent/       CLI 入口（run、prepare、install、uninstall、version）
internal/app/           唯一模块清单、依赖校验与装配入口（modules.go）
internal/modules/*      每个功能模块一个自包含目录
internal/               共用底座，各包职责见 docs/ARCHITECTURE.md 第 4 节
docs/                   安装手册、架构与协议契约
scripts/                Go 验证、IPQuality 源校验、构建与安装模板
```

**改代码必查联动点**：
- **新增或修改模块/通信契约**：先改 [PROTOCOL.md](docs/PROTOCOL.md) → 在 `internal/modules/<name>/` 实现 `internal/module` 接口（五种形态与进程外状态的处理见[包职责](docs/ARCHITECTURE.md#4-包职责)）→ 模块按自己的配置组装自己并导出所需宿主机命令与 Debian 包，`internal/app/modules.go` 只登记解析、收集宿主机依赖并连接跨模块依赖 → 按 Cloud `README.md`“改代码必查联动点”同步 Cloud 一侧。
- **修改跨版本升级契约**：`POST /internal/agents/maintenance` 与 CLI `version`/`prepare`/`run` 是旧版升新版的桥梁，改动须按 Cloud ADR 0024 先获批准并说明已装节点迁移方案。
- **修改 IPQuality 固定脚本**：改 `internal/modules/ipqualityrunner/script/pin.go` 的 commit 与 SHA-256；源校验（`scripts/verify-ipquality-source.sh`）与 Debian 12/13 依赖检查由 CI 执行，开发机不必另跑。

## 文档

单模块任务先用 `grep -n '^#' docs/<文件>` 找到对应章节的行号再分段读取，不整篇通读：

- [安装与使用教程](docs/INSTALLATION.md)：安装、重装、验收、维护与故障排查表。
- [架构说明](docs/ARCHITECTURE.md)：进程模型、包职责、本地持久状态与 A/B 自更新。
- [WSS 协议](docs/PROTOCOL.md)：Cloud ↔ Agent HTTPS/WSS 通信契约（wire contract）。

## 文档维护

怎么改见 [AGENTS.md](AGENTS.md)，这里只说什么放哪里：

- **与 Cloud 的消息、配置和语义**：`PROTOCOL.md`，写全。
- **进程模型、包职责与本地状态**：`ARCHITECTURE.md`。
- **安装、验收、维护与排障**：`INSTALLATION.md`。
- **业务规则与跨仓库决定**：写在 Cloud 的 `docs/features/` 与 `docs/ADR/`，这里不另写一份。
- **只跟某段代码有关的原因**：写成代码注释。

文档可以拆分、合并、改名或删除。

## 本地开发

开发环境使用 Debian 13、Git、Go（低于 `go.mod` 版本时由默认工具链自动拉取，首次需要网络）和 Bash；Debian 依赖回归需要 Docker。2 核 2 GB 开发机上默认单并发、Go 软内存目标 `256MiB`，一次只跑一组验证，不同时跑 Cloud 重型测试（可显式设 `GOMAXPROCS`、`GOMEMLIMIT`）：

```bash
./scripts/verify-go.sh
scripts/build-release.sh vX.Y.Z /path/to/new-output-directory   # 仅输出 akastr-agent-linux-amd64 与 install.sh
```

改 `internal/modules/xray` 时在本机跑联调测试（需 root；在独立的网络空间里运行，不碰本机的网络和别的 Xray）：

```bash
scripts/fetch-xray.sh /path/to/xray
go test -c -o /path/to/xray.test ./internal/modules/xray
AKASTR_XRAY=/path/to/xray/new AKASTR_XRAY_OTHER=/path/to/xray/old unshare -n /path/to/xray.test -test.run '^TestReal'
```

`build-release.sh` 的输出目录必须尚不存在；项目不发布 ARM binary、独立 `.sha256` 或额外维护脚本。

安装与更新逻辑都在 Go 内（`internal/install`、`internal/update`）并用模拟主控验证，`install.sh` 只负责下载校验并移交程序；`--status` 与 `--uninstall` 同样由该模板资产承载。每次 `push main` 或 PR 由 GitHub Actions 自动运行 `./scripts/verify-go.sh`、对 `scripts/*.sh` 逐个执行 `sh -n`、`scripts/verify-ipquality-source.sh`、防火墙真实内核测试（本地需 root、nft 与相应内核模块，否则跳过）、以 `nobody` 运行脚本的 IPQuality 测试（本地需 root，否则跳过）、官方 Xray 与真实客户端的联调测试、构建校验及 Debian 12/13 容器依赖检查。

正式发布统一从 AkastrCloud 的同步发布入口执行，范围、顺序、CI 验真与重跑规则见 [Cloud Agent 发布指南](https://github.com/akastrmix/AkastrCloud/blob/main/docs/UPDATE_GUIDE.md#7-agent-发布)，不在本仓库手工打标签。
