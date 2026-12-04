# IPQuality 脚本隔离运行（Spec）

> **目录生命周期**：临时草稿；实施并转正后删除整个目录，不采纳清单随 Git 历史保留。
>
> **状态**：主人 2026-12-04 在对话中批准了方向（每次检测在一次性 systemd 沙盒里跑脚本，无权限账号、读不到节点凭据、连不上本机服务、照常上外网；只改 Agent；beta → TEST 实跑 → Codex 审查 → 主人点头转正），要求写成本 Spec、交 agy 复核。agy 写 [REVIEW.md](REVIEW.md)；Claude 筛过后改定本 Spec，第 6 节命名经主人确认后才开始执行。

- 基准代码：`045334c`（= v1.32.6 + README 一句）。协议 `2026-11-01.v12`。上游脚本固定在 `xykt/IPQuality@625a7750`。
- 性质：Agent 内部的安全边界变化（Cloud ADR 0024 的“高影响安全变化”，方向已批）。不改 wire、共享夹具、Cloud、systemd unit 文件（节点不用重装）、apt 依赖。

## 1. 要防的后果

Runner 现在以 root 在 Agent 自己的 service 里直接运行上游脚本（`script/provider.go:88` 的 `Run`，`process_unix.go`）。脚本把数据源返回的内容拼进可执行的代码：bash 数字比较 `[[ $x -lt 20 ]]` 会执行 `x` 里 `a[$(命令)]` 形式的命令（2026-12-04 实测），awk 程序直接拼接分数文本。`ip.sh@625a7750` 里至少有 Scamalytics（:846-853）、AbuseIPDB（:1028-1033）、ipapi（:964-966）三处，数据都来自 `ipinfo.check.place`；旧版 `0ee5f192` 同样有，还多一处 IPQS。固定脚本版本防的是代码变化，防不了数据。

数据源作恶或被入侵时，root 权限下的后果（一级：机器凭据与 secret）：读走 `/etc/akastr-agent/identity.json` 与 slot 里的 `config.json`；从 Agent 进程内存读走目标节点的 SOCKS5 登录；读走 3x-ui 数据库与 Xray 配置（全部客户 UUID）；经不需要密码的 Xray API 改节点；替换 Agent 程序。概率低（要数据源作恶或被入侵），后果重，所以做。

## 2. 必须做到（每条都要有实测，见第 5 节）

- **G1 读不到**：root 专有的文件一律读不到；3x-ui 的目录（`/etc/x-ui`、`/usr/local/x-ui`，权限由 3x-ui 决定、不归我们管）看不到。
- **G2 改不了**：除自己的内存临时目录外写不了任何地方；发不了信号给沙盒外的进程；写不了 journal。
- **G3 连不上本机**：连不上本机任何 TCP/UDP 端口（含 Xray API、3x-ui 面板、Agent 的探测口），只留本机 DNS（`127.0.0.53`）。屏蔽不生效的机器上（某些容器里 systemd 会静默忽略 cgroup BPF）脚本不运行。
- **G4 只走 relay**：通往目标代理的唯一路径是 Agent 交给它的 unix socket relay；目标的 SOCKS5 登录只在 Agent 内存，不进文件、unit 属性、环境变量或命令行（与现在相同）。
- **G5 照常上外网**：脚本直连外网的请求（GitHub raw、`upload.check.place`、dig）照旧可用。
- **G6 不留东西**：运行结束、超时、取消、Agent 崩溃、被新版本替换、关模块、卸载后，没有残留的 unit、进程、运行目录或 socket。
- **G7 报告不变**：同一目标的报告内容与隔离前一致（代理模式下脚本本来就不需要 root：`-n` 跳过装依赖，`ip.sh:2610`；邮件端口检测在代理模式下关闭，`ip.sh:1744-1748`）。

## 3. 做法

### 3.1 从诊断模块抽出共用的沙盒运行

诊断模块已有同类机制（Cloud ADR 0102，`internal/modules/diagnostics/module.go`）。把与业务无关的部分移到一个 `internal/` 底层包（名字由执行者按现有约定取），两边共用，诊断的行为一字不改：

- 用 `systemd-run --quiet --pipe --wait --collect --service-type=exec --unit=<名字>` 启动、收 stdout/stderr、`WaitDelay`（:160-203）；
- 超时或取消时 `systemctl stop <unit>`，失败再杀 `systemd-run`（`stop`，:273-284）；
- 本机端口屏蔽与探测：`IPAddressDeny=localhost` + `IPAddressAllow=127.0.0.53`，运行前从沙盒里连 Agent 临时开的 TCP 探测口，连得上就退出、不跑脚本，事后用 `reached` 确认（`localBlock`、`probeAndRun`、`reached`，:50-62、:224-232）；
- 两边相同的加固属性（DynamicUser、NoNewPrivileges、ProtectSystem=strict、PrivateDevices、关掉 `/tmp` `/var/tmp` 改用 `TMPDIR=/dev/shm`、UMask=0077、不可写 journal、RuntimeMaxSec、TimeoutStopSec）；
- 按 unit 名前缀停掉上一个进程留下的 unit 的 Sweeper（`NewSweeper`，:286-292），前缀作参数。

模块各自决定的部分：诊断保留 `CAP_DAC_READ_SEARCH`、`ProtectHome=read-only`、脚本经环境变量传入；IPQuality 见 3.2。模块之间仍互不引用。

### 3.2 IPQuality 的沙盒

- 无任何 capability（`CapabilityBoundingSet=` 置空），`ProtectHome=yes`，`InaccessiblePaths=-/etc/x-ui -/usr/local/x-ui`。Agent 自己的文件本来就是 root 专有（slot 0700、config 0600、identity 目录 0700、状态文件 0600），靠权限挡住，不另列。
- 资源上限建议 `MemoryMax=512M`、`TasksMax=512`（脚本的 DNSBL 检查开 50 路并行 dig，`ip.sh:1794`）、`CPUQuota=100%`；执行者在 TEST 实跑时记下峰值，写进 REPORT.md。
- `RuntimeMaxSec` = `runTimeout`（15 分钟）+ 余量，Agent 死掉也会结束。
- 命令：探测通过后 `exec /bin/bash <沙盒内脚本路径> -4 -n -x socks5://localhost<沙盒内 socket 路径>`。curl 自 7.84 起支持 `socks5://localhost/<路径>` 走 unix socket（Debian 12 为 7.88，Debian 13 为 8.14；2026-12-04 在 Debian 13 上实测 `socks5://` 与 `socks5h://` 都走 socket）。保持 `socks5://`（域名在 Runner 解析），与现在一致。

### 3.3 交接：运行目录

- 每次运行在 `StateDir/ipquality/<运行编号>/` 建一个目录（0755），放打过 DNSBL 固定补丁的脚本副本（0644）和 relay 的 unix socket（建好后 chmod 0666）。运行编号用 operation ID 或随机 UUID，由执行者定；unit 名为 `akastr-ipquality-<运行编号>.service`。
- 沙盒用 `BindReadOnlyPaths=<运行目录>:<沙盒内固定路径>` 看见这一个目录；`StateDir` 本身是 0700，沙盒里的临时用户穿不过去，所以必须绑到外面的路径。只读挂载不妨碍连接 socket（连接只检查 socket 文件本身的写权限）；执行者用真实测试确认。
- 今天写进 Agent 私有 `/tmp` 的脚本副本（`writeTemporary`，`provider.go:197`）改为写进运行目录；relay 从 `127.0.0.1` 随机端口改为监听运行目录里的 socket（`relay.go:23`）。relay 只在 root 才能进入的目录里，比现在任何本机用户都连得上的 TCP 端口更窄。
- 运行结束（含失败、超时、取消）后删除运行目录。

### 3.4 生命周期（五种情况）

| 情况 | 处理 |
|---|---|
| 正常结束、超时、取消 | 共用 `stop` 结束 unit；删除运行目录 |
| 原地更新换进程 | 有进行中的 operation 时不会换进程（现有规则），无需处理 |
| 崩溃 | `RuntimeMaxSec` 兜底；下个进程的 IPQuality Sweeper 停掉 `akastr-ipquality-*` 并删除 `StateDir/ipquality/` 下的残留；Sweeper 完成前到来的检测回 `script_start_failed`（与诊断等 `swept` 同理），被打断的 operation 照旧按 `interrupted_unknown` 恢复 |
| 关模块 | Sweeper 和诊断的一样无论模块开关都跑（`app/modules.go:145-153`），关掉后同样清掉 |
| 卸载 | `RemoveLeftovers` 复用同一清理 |

`process_unix.go` 的进程组终止由 `systemctl stop` 取代，删掉。

### 3.5 失败处理

不新增结果码，避免改协议与 Cloud：沙盒起不来、探测发现屏蔽不生效、Sweeper 未完成，都回 `script_start_failed`，Agent 日志写明原因（不写脚本输出、不写登录）。其余结果码与判定（`interpretScriptOutput`、preflight/postflight、`report_ready` 条件）不变。

### 3.6 文档

只改写现行描述，不记流水：
- `docs/PROTOCOL.md` `ipquality.execute`：执行命令与“本地 relay 只监听 `127.0.0.1` 的随机端口”一句，改为在一次性沙盒中运行、relay 为运行目录里的 unix socket（无 wire 变化）。
- `docs/ARCHITECTURE.md` §7：一句话说明脚本在沙盒里运行及原因（数据源内容会被脚本当代码执行）；§4 包职责加共用沙盒包一行。
- `ipqualityrunner` 与 `script` 的包注释：照诊断的写法，写明进程外留下的东西与清理。

## 4. 不变量

1. wire、`internal/protocol/testdata/agent-protocol-v12.json`、Cloud 不改；结果字段与结果码集合不变。
2. 固定版本、SHA-256 校验、DNSBL 固定补丁、`Root/ipquality/<sha>.sh` 的存放与清理不变。
3. preflight/postflight 的 IPv4 观察在 Agent 内进行，规则不变。
4. Runner 单并发与 exclusive group 不变。
5. 诊断模块对外行为不变，现有真实沙盒测试原样通过。
6. 不改 systemd unit 文件、不加 apt 包；`systemd-run`、`systemctl` 已是诊断在用的宿主命令。

## 5. 测试与验收

**真实沙盒测试**（只在 root + systemd 主机上跑，其他环境跳过，与诊断的 `sandboxRunner` 相同；执行者在 Debian 13 开发机上跑并贴结果）。用一个测试脚本代替上游脚本，经 Provider 的真实路径运行，逐条证明：

- G1：读不到测试临时建的 root 0600 文件；看不到作为参数传入的隐藏目录。
- G2：写不了 `/etc`、`/var/lib`、运行目录；`kill -0 1` 失败；写不了 journal。
- G3：连不上测试开的本机 TCP 端口；屏蔽被关掉时脚本不运行，结果为 `script_start_failed`（对应诊断的 `TestScriptDoesNotRunWhereLocalPortsAreReachable`）。
- G4：经 relay socket 用 curl 取到测试内 SOCKS5 上游后面的本地 HTTP 内容（全部在本机，不需要外网）。
- G6：超时与取消后没有 unit、进程、运行目录；Sweeper 清掉上一个进程留下的 unit 与目录。

诊断的现有测试原样通过。`./scripts/verify-go.sh` 通过。不为属性列表写检查文字的测试。

**TEST 实跑验收**（beta）：真实检测得到 `report_ready`，报告各栏与升级后的那份对比无缺失（G7），记下耗时与资源峰值；检测后节点上没有 `akastr-ipquality-*` unit 和运行目录（主人开节点诊断与 AI 授权后查，或看 Agent 日志）。Runner 节点的 DNS 若不是 `127.0.0.53`，DNS 相关栏会空，验收时确认。

## 6. 命名（需主人确认后执行）

| 界面中文 | 英文 | 现在 |
|---|---|---|
| （节点上的临时服务，无界面） | `akastr-ipquality-<运行编号>.service` | 无（脚本是 Agent 的子进程） |
| （节点上的临时目录，无界面） | `/var/lib/akastr-agent/ipquality/<运行编号>/` | 无（脚本副本写在 Agent 私有 `/tmp`，relay 是 `127.0.0.1` 随机端口） |

## 7. 执行与发布

- 两个提交：先抽共用沙盒包、诊断改用它（行为不变）；再让 IPQuality 用它。推送后停下，写 REPORT.md。
- 执行者不发布、不转正。Claude 验收后发 Agent beta（TEST 是唯一在跑的 Runner，也开着诊断），实跑验收后请 Codex 审查，主人点头后转正。
- 超出本 Spec 或要改不变量时停下问。

## 8. 不采纳清单

| 提议（来源） | 不采纳理由 |
|---|---|
| 改上游脚本 ipapi 那一行，先校验数字再交给 awk（Codex 审查 v1.32.6） | 同类入口至少还有两处（Scamalytics、AbuseIPDB 的数字比较），改一处堵不住；每次升级上游都要重新打补丁、重新找入口。隔离对任何数据源、任何写法都成立 |
| 在 Go 里把子进程降权成 `nobody`（`SysProcAttr.Credential`） | 挡不住本机端口：Xray API 不要密码，降权后照样能改节点；`nobody` 与其他服务共用 |
| relay 改监听一个非 `127.0.0.1` 的回环地址，沙盒只放行它 | 绑在 `0.0.0.0` 的本机服务（3x-ui 面板等）经这个地址仍可达，绕过节点防火墙对公网的限制；unix socket 不开任何本机网络口 |
| 只列可读路径（把 `/etc`、`/var` 等整体换成空目录再挂回需要的文件） | bash、curl、awk、dig 依赖散落的 `/etc` 文件（`alternatives`、`ssl`、`resolv.conf` 等），列表易漏易过期；靠“临时用户读不到 root 专有文件”+ 隐藏权限不归我们管的 3x-ui 目录已覆盖要防的东西 |
| 脚本像诊断那样经环境变量传入 | 上游脚本已 108 KB，接近单个参数/环境变量 128 KiB 的上限 |
| 新增结果码 `sandbox_unavailable` | 要改协议与 Cloud；`script_start_failed` 已表达“脚本没跑起来”，原因看 Agent 日志 |
| 给 Runner 换一台什么都不跑的专用机器 | 目标的 SOCKS5 登录与 Runner 的机器身份照样在那台机器上，仍需隔离；当前叫 Runner 的节点已停用，TEST 兼任 |
