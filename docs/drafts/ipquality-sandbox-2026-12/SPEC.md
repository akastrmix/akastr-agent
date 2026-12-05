# IPQuality 脚本降权运行（Spec）

> **目录生命周期**：临时草稿；实施并转正后删除整个目录，本文与 [REVIEW.md](REVIEW.md) 随 Git 历史保留。
>
> **状态**：初稿（`3e6c1fb`）是完整的 systemd 沙盒。agy 复核（REVIEW.md）指出它在上游脚本下走不通（curl `-4` 不走 unix socket）并列出十余处要补的细节。2026-12-04 查生产：当前唯一的 Runner（TEST）没有客户账号，经过它的 SOCKS5 登录是带流量上限的检测通道，不是客户登录。主人据此选了本简单版，并确认了以下三条。

- 基准代码：`8b07dc1`（代码与 `045334c` 相同）。不改 wire、Cloud、systemd unit 文件、apt 依赖。

## 1. 要防的后果

上游脚本把数据源返回的内容拼进可执行代码（bash 数字比较 `[[ $x -lt N ]]` 会执行 `a[$(命令)]`，awk 程序直接拼接分数；`ip.sh@625a7750` :846-853、:964-966、:1028-1033，数据来自 `ipinfo.check.place`）。数据源作恶或被入侵时，脚本现在以 root 运行，可以读走 Agent 的机器身份与配置（拿着身份就能长期冒充 Runner 收检测任务里的登录）、接管整台机器，还能经 relay 让被检测节点的代理去连那台节点自己的本机服务。

## 2. 做法

1. **脚本以 `nobody`（uid/gid 65534，Debian 自带）运行**：只在启动脚本的子进程上设 `SysProcAttr.Credential`（并清空附加组），Agent 本身仍是 root。脚本副本改为 0644，`nobody` 才读得到（Agent 的 `UMask=0077` 让它默认是 0600）。效果：读不到 root 专有的 Agent 身份、slot 配置与状态目录；Agent service 的 `ProtectSystem=strict` 等加固仍随子进程生效，`nobody` 也写不了 Agent 的可写目录；超时仍按进程组终止（root 可以终止 `nobody` 的进程）。
2. **relay 只转发到公网地址**：只接受 SOCKS5 的 IPv4、IPv6 二进制地址类型（脚本用 `socks5://`，域名由 curl 在 Runner 本地解析），目标必须是公网地址（`internal/netpolicy`）且不是任务里的目标 IPv4，否则回 SOCKS5 “规则不允许”（0x02），不连上游；转发用校验过的地址。（不接受域名类型与拒绝目标 IPv4 两点来自 Codex 审查 v1.32.7：域名类型里写数字或带作用域的 IPv6 文本可绕过公网判断；目标经自己的代理连自己的公网 IPv4 会走回环、绕过防火墙。）
3. **规矩：Runner 只开在没有客户的机器上**。`nobody` 仍连得上本机只监听回环、不要密码的服务（3x-ui 的 Xray API），在没有客户的机器上这无关紧要。写进 INSTALLATION.md 的 IPQuality Runner 一节。

## 3. 测试

- 降权：真实运行一段测试脚本（只在 root 下跑，其他环境跳过），证明它以 65534 运行、读不到 root 0600 文件。脚本以 root 运行这件事一旦回退不会有任何可见症状，所以要测。
- relay：本机回环地址与域名目标被拒（回 0x02），上游从未被连接；同样是回退后无症状的一级防护。
- 其余照旧：`./scripts/verify-go.sh`。

## 4. 文档

- ARCHITECTURE.md §7：一段写明脚本以 `nobody` 运行、relay 只转公网地址、剩下的口子及原因（同一事实只写这里，PROTOCOL.md 不重复）。
- INSTALLATION.md IPQuality Runner：第 2 节第 3 条的规矩，链接到架构说明。

## 5. 发布

Agent beta → TEST 实跑一次检测（报告完整）→ Codex 审查 → 主人点头转正。

## 6. 不采纳清单

| 提议（来源） | 不采纳理由 |
|---|---|
| 完整 systemd 沙盒（初稿 `3e6c1fb`） | 要挡住的主要是机器身份与整机控制，降权已挡住；完整沙盒在上游脚本下要么加 curl 参数改写层（B1），要么照样放开对外服务（D2），另需运行目录、挂载点、清理时序、启动失败判定等一整套（REVIEW.md B2、D1、D3、D4），对当前没有客户账号的 Runner 不划算 |
| unix socket relay + curl 参数改写垫片（REVIEW.md B1 方案 1） | 随完整沙盒一起不做；改写层要跟着上游 curl 写法维护 |
| 屏蔽节点自身网卡 IP（REVIEW.md D2） | 随完整沙盒一起不做；对外开放的服务（面板、SSH、代理入口）各自要登录 |
| 隐藏 `/var/log/x-ui` 等目录、`ProtectProc=invisible`（REVIEW.md M1） | 需要 systemd 沙盒；Runner 只开在没有客户的机器上，3x-ui 日志里没有客户记录 |
| 改上游脚本 ipapi 那一行（Codex 审查 v1.32.6） | 同类入口至少三处，改一处堵不住，每次升级都要重新找；降权对任何入口都成立 |
| 在 Go 里降权被初稿列为不采纳（“挡不住 Xray API”） | 由第 2 节第 3 条的规矩承担：没有客户的机器上 Xray API 无关紧要 |
