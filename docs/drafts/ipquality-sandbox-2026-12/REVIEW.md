# IPQuality 脚本隔离运行（Spec 3e6c1fb）复核意见

> **复核对象**：同目录 [SPEC.md](SPEC.md)（提交 `3e6c1fb`，代码基准 `045334c`）
>
> **说明**：本文对照 `AkastrAgent@045334c`、上游固定脚本 `xykt/IPQuality@625a7750`（SHA-256 `5dd9e105...`）、本机 Debian 13（`curl 8.14.1`、`systemd 257`、`DiG 9.20.29`）实测结果以及 `AkastrCloud` IPQuality 派发逻辑逐项核实。未修改 `SPEC.md` 或任何代码；本文任何内容均不构成实施授权。

## 总体结论

1. **方向完全合理，值得实施**：§1 列出的 3 处命令注入/代码拼接入口（Scamalytics `:846-855`、ipapi `:963-966`、AbuseIPDB `:1028-1035`）均已对照 `ip.sh@625a7750` 核实属实；抽共用 systemd 沙盒包给 `diagnostics` 与 `ipquality_runner` 复用、保持 wire / Cloud / unit 文件 / apt 依赖不变的总体架构正确。
2. **当前版本 Spec 不能直接照着实施，存在 2 处必现阻塞（照写必挂）**：
   - **B1（核心方案阻塞）**：`curl -4`（以及 `-s4`、`-6`、`-s6k`）与 Unix socket SOCKS5 代理 `socks5://localhost/<路径>` / `socks5h://localhost/<路径>` **不兼容**——在 Debian 13 `curl 8.14.1` 上实测立即退出 `7`（`Could not connect to server`），根本不会连接 Unix socket。而上游 `ip.sh@625a7750` 在处理 `-x` 参数的第一步（`get_opts` → `get_ipv4` `:562` `curl $CurlARG -s4`）就传了 `-s4`，且后续 30 处走代理的 `curl` 中有 26 处都传了 `-4`/`-s4`，照 Spec 跑必在 `get_opts` 立刻 `ERRORcode=8` 失败。
   - **B2（生产必挂、本地测试不暴露）**：`akastr-agent.service` 固定配置了 `UMask=0077`（`internal/layout/layout.go:68`）。若只对 socket `chmod 0666` 而未对运行目录与脚本显式 `os.Chmod`，生产环境里 `MkdirAll(0o755)` 和 `WriteFile(0o644)` 实际建出的是 `0700` 和 `0600`，无 `CAP_DAC_READ_SEARCH` 的 `DynamicUser` 会直接 `Permission denied`；而开发机 shell 默认 `umask 0022`，本地 `go test` 测不出来。
3. **另有 4 处设计缺陷（D1–D4）与若干实施边界（M1–M5）须在定稿前补齐或修正**：
   - **D1**：`BindReadOnlyPaths=<运行目录>:<沙盒内固定路径>` 若目标路径在宿主机不存在，systemd 会在宿主机建出空目录且永不删除（违反 G6）；应固定挂到 Debian 必然已存在的空挂载点（如 `/mnt`）。
   - **D2**：`IPAddressDeny=localhost` 只挡 `127.0.0.0/8` 与 `::1`，挡不住沙盒经“节点自身网卡 IP”连接监听在 `0.0.0.0` 的本机服务（如 3x-ui 面板，本机路由走 `lo` 会直接绕过 `inet akastr_firewall` 的 `iif "lo" accept`），与 G3 及 §8 第 3 项表述存在缺口。
   - **D3**：`systemd-run` 启动成功但 PID 1 建/挂/启 unit 失败时，`reached(probe)` 为假且目前 `Stderr` 被 `io.Discard` 丢弃，会被误判为 `script_failed` 且日志查不到原因，无法满足 §3.5。
   - **D4**：Sweeper（`module.Cleanup`）与 WSS 连接并发运行，若在 Sweeper 完成前接单并立刻回 `script_start_failed`，会在重启或崩溃恢复时误杀刚下发的排队检测；应利用 `Commands.Accepting()` 等 `swept` 关闭后再接单。

---

## 1. 必改的阻塞问题

### B1：`curl -4` 与 Unix socket SOCKS5 不兼容，上游 `ip.sh` 会在参数校验阶段直接失败

**Spec 位置**：§3.2（`exec /bin/bash <沙盒内脚本路径> -4 -n -x socks5://localhost<沙盒内 socket 路径>`）、§3.3、§5 G4。

**实测复现**（本机 Debian 13，`curl 8.14.1`，libcurl 对 `CURL_IPRESOLVE_V4`/`V6` 的地址族过滤逻辑同样存在于 Debian 12 的 `7.88`）：

- `curl -m 1 -x socks5://localhost/tmp/test.sock http://1.1.1.1/` → 正常尝试连接 `* Trying /tmp/test.sock:0...`。
- `curl -4 -m 1 -x socks5://localhost/tmp/test.sock http://1.1.1.1/` → **立刻退出 7**（`curl: (7) Could not connect to server`），完全不发起 `connect()`。
- 实测以下写法**全部同样退出 7**：`-s4`、`-6`、`-x socks5h://localhost/...`（带 `-4`）、`--socks5-hostname localhost/...`（带 `-4`），无论 `-4` 放在 `-x` 前还是后。

**对照上游 `ip.sh@625a7750`**：

- `get_opts` 处理 `-x`（`:2201-2209`）后立刻调用 `get_ipv4`（`:562` `curl $CurlARG -s4 --max-time 2 "$p"`）和 `get_ipv6`（`:602` `curl $CurlARG -s6k --max-time 2 "$p"`）。两处全部因 `-4`/`-6` 直接退出 7 → `IPV4work=0 && IPV6work=0` → `ERRORcode=8`（`ERROR: The specified proxy parameter is invalid or not working!`）立即退出。
- 即便跳过 `get_opts`，全脚本 30 处走代理的 `curl` 调用中有 **26 处**传了 `-$1`（`-4`）或 `-s4`（MaxMind `:706,732`、Scamalytics `:833`、IPRegistry `:866,873`、ipapi `:927`、AbuseIPDB `:994`、IP2Location `:1044`、IPWHOIS `:1169`、ipdata `:1185`、TikTok `:1320-1321,1338-1339`、Disney+ `:1368,1389,1401,1408`、Netflix `:1455-1456`、YouTube `:1494`、PrimeVideo `:1543`、Reddit `:1589`、OpenAI `:1632-1633,1637`）。
- **测试陷阱**：§5 G4 如果测试脚本只跑 `curl -x socks5://localhost/...` 而不带 `-4`，本地测试会通过，发到 TEST beta 实跑会必败。

**可选解决路径（定稿前须二选一）**：

1. **推荐：保留 Unix socket relay + 在只读运行目录放薄 `bin/curl` 包装（置于沙盒 `PATH` 最前）+ 改用 `socks5h://` 并在 `relay.go` 解析 IPv4**
   - 核实 `ip.sh@625a7750` 全部 58 处 `curl` 均走 `PATH`，无 `/usr/bin/curl` 硬编码。
   - 包装脚本（约 20 行 `/bin/sh`，模式 `0755`）只在参数包含本次 relay URL 时介入：过滤掉 `-4`/`--ipv4` 及组合短选项（如 `-s4` → `-s`），见到 `-6`/`--ipv6`/`-s6k` 直接退出 7（IPv4 模式本不测 IPv6），再 `exec /usr/bin/curl`；不含 relay URL 的直连请求（`upload.check.place`、`google.com`、`iso3166.json` 等）原样透传 `/usr/bin/curl`。
   - **为什么必须配套改 `socks5h://` + `relay.go` 解析 IPv4**：去掉 `-4` 后若仍用 `socks5://`，双栈 Runner 上 `curl` 可能把目标域名解析成 IPv6（`ATYP=4`）送进代理，偏离 `-4` 语义。改用 `socks5h://localhost<socket>` 后，`curl` 不做本地解析而是直接经 Unix socket 发 `ATYP=3` 域名（已在本机 `curl 8.14.1` 实测确认），由 Agent 的 `relay.go` 在 Runner 侧用 `net.DefaultResolver.LookupIP(ctx, "ip4", host)` 解析成 IPv4 再经上游 SOCKS5 拨号，精确保持“域名在 Runner 解析 + 强制 IPv4”，且不改上游 `ip.sh` 的 26 处调用、不在宿主机开任何网络端口。
   - 安全边界不退化：包装脚本仅是兼容垫片，不是安全边界；即使恶意载荷直接调 `/usr/bin/curl`，systemd 沙盒与 Unix socket 边界依然完整成立。
   - G4 真实测试须明确用 `curl -4 -x ...` 和 `curl -s4 -x ...` 验证，直接覆盖该问题。
2. **备选（需重新权衡 §8 第 3 项）**：放弃 Unix socket，relay 监听非 `127.0.0.1` 的回环地址（如 `127.0.0.2:0`）+ `IPAddressAllow=127.0.0.2/32`。无需 `curl` 包装，但如 §8 已指出的，监听 `0.0.0.0` 的本机服务（3x-ui 面板、sshd 等）经 `127.0.0.2` 仍可达，削弱 G3（仅 `127.0.0.1` 专属服务如 Xray API 仍被挡住）。

### B2：`akastr-agent.service` 配了 `UMask=0077`，不显式 `os.Chmod` 生产必报 `Permission denied`

**代码依据**：`internal/layout/layout.go:68` 写死 `UMask=0077`。

**问题**：§3.3 只写了对 socket `chmod 0666`，未要求对运行目录（`0755`）和脚本副本（`0644`）显式 `os.Chmod`。在 `UMask=0077` 下：
- `os.MkdirAll(runDir, 0o755)` 实际创建 **`0700`**；
- `os.WriteFile(scriptPath, contents, 0o644)` 实际创建 **`0600`**。

`BindReadOnlyPaths` 虽然由 PID 1（root）挂载成功，但目录和文件的 inode 权限不变；无 `CAP_DAC_READ_SEARCH` 的 `DynamicUser` 无法遍历运行目录或读取脚本。且开发机 shell 默认 `umask 0022`，本地 `go test` 会全部通过，发到 TEST beta 才会暴露。

**改法**：
- 明确要求显式 `os.Chmod(runDir, 0o755)`、`os.Chmod(scriptPath, 0o644)`（若采用 B1 方案 1，另加 `bin/` `0o755` 与 `bin/curl` `0o755`）、`os.Chmod(socketPath, 0o666)`；父目录 `StateDir/ipquality` 保持 `0700`（防止宿主机其他非 root 账号接触 `0666` socket）。
- §5 真实沙盒测试应在测试内临时设 `umask 0077`（或在 `os.Stat` 校验权限位的同时覆盖 `0077` umask），确保该问题不会静默复发。

---

## 2. 需修正的设计缺陷与安全/可靠性缺口

### D1：`BindReadOnlyPaths` 的沙盒目标路径未定死，选不存在的路径会在宿主机留下空目录（违反 G6）

**Spec 位置**：§3.3“沙盒用 `BindReadOnlyPaths=<运行目录>:<沙盒内固定路径>` 看见这一个目录”。

**核实**（`systemd.exec(5)` `BindReadOnlyPaths=`）：
- 目标路径不能位于 `InaccessiblePaths=`（`/tmp`、`/var/tmp`）或 `ProtectHome=yes` 下，否则单元启动直接失败。
- 若目标路径在宿主机不存在（例如 `/run/akastr-ipquality` 或 `/akastr-ipquality`），systemd 在 mount namespace 内 `mkdir_p` 建挂载点时直接作用于宿主机 `/` 或 `/run` 文件系统，**单元退出后该空目录会永久留在宿主机上**，违反 G6。

**改法**：
- Spec 直接约定挂到 Debian 12/13（`base-files`）必然已存在且 `ip.sh` 不使用的固定路径，例如 **`/mnt`**（`BindReadOnlyPaths=<运行目录>:/mnt`，不触碰宿主机文件系统，也不在宿主机创建新目录）；并在 G6 测试中检查宿主机无新增残留目录。
- **实现注意点（Unix socket 108 字节路径上限）**：生产路径 `/var/lib/akastr-agent/ipquality/<36字节UUID>/relay.sock` 为 79 字节，安全；但 `go test` 中 `t.TempDir()` 加长测试名加 UUID 极易超过 Linux `UNIX_PATH_MAX`（107 字节有效长度）导致 `net.Listen("unix", ...)` 报 `invalid argument`。测试里应用短前缀临时目录（如 `os.MkdirTemp("/tmp", "ak-iq-*")`），同时注意 `relay.URL()` 应返回**沙盒内路径**（如 `/mnt/relay.sock`）而非 `listener.Addr().String()`（宿主机路径）。

### D2：`IPAddressDeny=localhost` 挡不住经节点自身网卡 IP 访问 `0.0.0.0` 服务（G3 与 §8 存在缺口）

**Spec 位置**：§2 G3（“连不上本机任何 TCP/UDP 端口（含 Xray API、3x-ui 面板、Agent 的探测口）”）、§8 第 3 项（“绑在 0.0.0.0 的本机服务（3x-ui 面板等）经这个地址仍可达，绕过节点防火墙对公网的限制”）。

**核实**：
- Xray API 固定监听回环（`internal/modules/routing/xray.go:96`），`IPAddressDeny=localhost`（屏蔽 `127.0.0.0/8` 与 `::1/128`）确实能挡住它和 Agent 探测口。
- 但监听在 `0.0.0.0` 的本机服务（如 3x-ui 面板、sshd），沙盒内进程可通过 `ip addr` 拿到节点自身网卡的公网/内网 IP 直接发起连接；Linux 对本机地址走 `local` 路由表经 `lo` 进入，直接命中 `inet akastr_firewall` input 链第一条 `iif "lo" accept`（`internal/modules/firewall/render.go:269`），绕过防火墙。

**改法（二选一）**：
- **推荐**：IPQuality 沙盒启动时通过 `net.InterfaceAddrs()` 枚举节点非回环单播地址，追加 `--property=IPAddressDeny=<addr>/32`（IPv6 为 `/128`；若 `/etc/resolv.conf` 巧合指向本机某非回环 IP 则排除）。systemd 的 cgroup BPF 对 egress 检查目的 IP、对 ingress 检查源 IP，拒绝节点自身 IP 不影响正常访问外网（需在真实沙盒测试覆盖本机非回环地址或用实测确认），约 10 行代码就能让 G3 与 §8 自洽。
- 若不追加，则需把 G3 与 §8 改写为准确范围（只屏蔽回环 `127.0.0.0/8` 与 `::1`，不宣称屏蔽经网卡 IP 访问的 `0.0.0.0` 服务）。

### D3：`systemd-run` 创建/启动 unit 失败会被误判为 `script_failed`，且 stderr 丢弃导致日志无原因

**Spec 位置**：§3.5（“沙盒起不来、探测发现屏蔽不生效、Sweeper 未完成，都回 `script_start_failed`，Agent 日志写明原因（不写脚本输出、不写登录）”）。

**代码核实**：
- 现有 `diagnostics/module.go:176-214` 仅把 `exec.Cmd.Start()` 失败判为 `start_failed`。一旦 `/usr/bin/systemd-run` 拉起成功但 PID 1 建/挂/启 unit 失败（挂载失败、动态用户失败、D-Bus 失败、脚本权限不足等），`systemd-run` 会把错误写到 stderr 后以非零退出，`reached(probe)` 为假。
- 现有 `script/provider.go:123` 把 `Stderr` 设为 `io.Discard`，`interpretScriptOutput` 见无输出且 `processError != nil` 会返回 **`script_failed`** 而非 `script_start_failed`，且日志完全没有原因。

**改法**：
- IPQuality 的沙盒入口命令在探测通过且确认脚本可读（`test -r`）后、紧接 `exec /bin/bash ...` 之前，向 stderr 输出一行固定内部启动标记；Go 侧的 stderr writer 在见到标记前保留最多 512 字节，见到标记后立刻停止保留并丢弃后续全部 stderr（绝不把脚本输出写进日志）。
- 退出后：`reached(probe)` 为真 → `script_start_failed`；未见到启动标记 → `script_start_failed` 并记录那段启动错误；见到启动标记后才进入 `interpretScriptOutput`。

### D4：Sweeper 未完成时接单并立刻回 `script_start_failed`，会在重启/崩溃恢复时误杀排队检测

**Spec 位置**：§3.4（“Sweeper 完成前到来的检测回 `script_start_failed`（与诊断等 `swept` 同理）”）。

**代码核实**：
- `internal/transport/client.go:127-134` 中，Sweeper（`module.Cleanup`）与 `runControlLoop` 并发启动；重启、更新或崩溃恢复后，Cloud 在 `hello.accepted` 会立刻派发排队中的 `ipquality.execute`。
- 正常启动时 `systemctl stop akastr-ipquality-*.service` 需几十毫秒，崩溃恢复有残留单元时最长需 `TimeoutStopSec=5s`，存在明显竞态窗口。
- `diagnostics` 是无状态 `Queries`，只能立即回 `sandbox_unavailable`；而 `ipquality_runner` 是 `Commands`，已有 `Handler.Accepting() bool`（`internal/modules/ipqualityrunner/handler.go:61`，`changeip/handler.go:63` 即用它等待 IPv4 上报确认），且 Cloud 侧对 60 秒未接单的检测会 `requeue` 给其他空闲 Runner（`AkastrCloud/backend/features/ipquality/runs.ts:78-85`），而一旦接单并返回 `script_start_failed` 会直接把检测判失败（`runs.ts:130`）。

**改法**：
- 建议 `Handler.Accepting()` 在 `swept` 未关闭前返回 `false`（不接单、不误杀排队检测；Sweeper 完成后下一轮 offer 自动接单，若 `systemctl` 永久故障则 60 秒后由 Cloud 改派）；同时在 `Provider.Run` 建运行目录前保留 `swept` 检查作为保底（未关闭回 `script_start_failed`），杜绝任何路径下与 Sweeper 并发操作 `StateDir/ipquality` 或 `akastr-ipquality-*` unit。
- 明确 **Sweeper 执行顺序**：必须先 `systemctl stop akastr-ipquality-*.service` 成功，再 `os.RemoveAll(filepath.Join(stateDir, "ipquality"))`；停单元失败时返回错误等待重试，不删目录也不关闭 `swept`。
- 明确 **`Provider.Run` 顺序**：先完成 `pinnedScript()` 与 preflight（`observeProxyIPv4`），通过后再创建运行目录与 relay（`proxy_preflight_failed`/`stale_expected_ipv4` 不必落盘）；退出清理顺序严格为：**等 `stop()` 确认 unit 完全结束 → `relay.Close()` → `os.RemoveAll(runDir)`**（防止 `relay.Close()` 的 `wait.Wait()` 在 client 卡握手时阻塞或目录早于 unit 删除）。

---

## 3. 其他补充项与实施陷阱

### M1（G1 补漏）：建议隐藏 `/var/log/x-ui`，并评估 `ProtectProc=invisible`

- 核实确认：Agent 自身敏感文件权限均如 Spec 所述受 `0700`/`0600` 保护（`/etc/akastr-agent` 0700、`identity.json` 0600、`/var/lib/akastr-agent` 0700、`slots/{a,b}` 0700、`config.json` 0600）。
- 但 3x-ui 会把 Xray 访问日志副本写到 `/var/log/x-ui/3xipl-ap.log`（`internal/xray/accesslog/accesslog.go:45`、`docs/PROTOCOL.md:150`），含客户 email 与访问记录且权限不由我们管理。建议 §3.2 的 `InaccessiblePaths` 补全为 `-/etc/x-ui -/usr/local/x-ui -/var/log/x-ui`。
- 另外 Debian 12（systemd 252）与 Debian 13（systemd 257）均支持 `ProtectProc=invisible`，可隐藏宿主机其他进程的 `/proc/<pid>/cmdline` 且不影响 `ip.sh`（`ip.sh:1743` 的 `ss -tano` 读 `/proc/net/tcp` 且 `:1748` 在代理模式下覆盖 `smail[local]=0`，`kill $bar_pid` 只杀自身进程），建议在真实沙盒测试中一并确认加入。

### M2（§5 DNS 验收表述修正）

- §5 末句写“Runner 节点的 DNS 若不是 `127.0.0.53`，DNS 相关栏会空，验收时确认”，与实际行为不符：
  - 若 `/etc/resolv.conf` 指向**非回环地址**（如 `1.1.1.1`、`8.8.8.8`、服务商内网 DNS），`IPAddressDeny=localhost` 不拦截，**DNS 完全正常，不会空**。
  - 若 `/etc/resolv.conf` 指向**其他回环地址**（如 `127.0.0.1` 本地 dnsmasq/unbound、`127.0.0.54`、`::1`），**所有域名解析都会失败**，不只是 DNS 相关栏空，连 `ipinfo.check.place`、`upload.check.place` 与 `raw.githubusercontent.com` 都会失败，整次检测拿不到报告。
- 建议改写为：验收时检查 TEST 的 `/etc/resolv.conf`，确认 nameserver 是 `127.0.0.53` 或非回环地址（不能是 `127.0.0.1` 等其他回环地址）。

### M3（防踩坑）：不要把 `systemd-run`/`systemctl` 加进 `RunnerCommands`；`New` 不做写盘副作用

- `scripts/verify-debian-runtime-dependencies.sh` 在无 systemd 的 Debian 12/13 容器内校验 `RunnerCommands`，`provider_test.go` 的 `TestNewRejectsMissingRuntimeDependency` 也会替换 `PATH`；应像 `diagnostics` 一样固定使用 `/usr/bin/systemd-run`、`/usr/bin/systemctl`，不要改动 `RunnerCommands`。
- `app.Prepare` 在更新候选激活前调用 `BuildRuntime` → `ipqualityrunner.New`（`internal/app/app.go:47`），所以 `ipqualityrunner.New` 必须保持只读校验，不提前建 `StateDir/ipquality` 或调 `systemctl`。

### M4（可选纵深加固）：`relay.go` 拒绝非公网目标，防沙盒借目标机 SOCKS5 打目标机本机

- 现有 `script/relay.go:86-110` 不校验 SOCKS5 目标地址。数据源被攻破后，沙盒虽打不到 Runner 本机，但仍可经 `relay.sock` 让目标节点的 SOCKS5 代理尝试连接**目标节点**的 `127.0.0.1`（如目标机 Xray API / 3x-ui 面板）。
- 若采用 B1 方案 1（`relay.go` 负责把域名解析成 IPv4），只需顺手用已引入的 `internal/netpolicy.IsPublicIPv4` 拒绝非公网目的 IP（仅 G4 本地测试放行回环），约 5 行代码即可顺带堵住目标机 SSRF 路径。

### M5（共用沙盒包接口、运行编号、资源与文档小项）

- **共用包接口**：`Stdout`/`Stderr` 应由调用方传入 `io.Writer`（`diagnostics` 各 256 KiB 截断；`ipquality` stdout 2 MiB 判 `script_output_too_large`、stderr 走启动标记 + 丢弃）；返回状态需区分 `start_failed`、`sandbox_unavailable`（`reached(probe)`）、`timed_out`、`cancelled`（父 `ctx` 取消）与 `completed`（带 `waitErr`），确保 `diagnostics` 行为零变化；`probeAndRun` 用 `shift; exec "$@"` 执行调用方传入的 `Command []string`，避免 shell 拼接或 systemd 变量展开风险。
- **运行编号**：建议直接定为 `offer.CommandID`（与 `diagnostics` 用 `request_id` 一致，天然 UUID 且能把 unit 名、运行目录、Agent 日志与 Cloud 记录一一对应；测试中为空时兜底 `protocol.NewUUID()`）。
- **资源上限评估**：Debian 13 上 `DiG 9.20.29` 实测单进程 3 线程、`RssAnon` ≈ 3 MB、`RssFile` ≈ 13 MB（同 cgroup 共享），50 路并行 `bash + dig` 约 206 任务、约 250 MB 匿名内存，`MemoryMax=512M`、`TasksMax=512` 合理（Debian 12 BIND 9.18 多核机器线程数略多，按 §3.2 实跑记峰值复核即可）。
- **§3.6 文档同步补两处**：除 `PROTOCOL.md`、`ARCHITECTURE.md`（含 §4 `internal/module` 的 `Cleanup` 清单补上 IPQuality、新增共用沙盒包、`ipqualityrunner/script` 描述与 §7）和包注释外，`docs/INSTALLATION.md:196`（“诊断临时单元”）与 `internal/install/uninstall.go:17` 注释也应同步提及 IPQuality 临时单元。

---

## 4. §6 命名与 §8 不采纳清单核对

- **§6 命名**：`akastr-ipquality-<运行编号>.service` 与 `/var/lib/akastr-agent/ipquality/<运行编号>/` 与现有 `akastr-diagnostics-<id>.service` 及 `StateDir/{xui,firewall,connection_records}` 命名风格一致、无冲突，可按表提交主人确认（若 D1 采用 `/mnt`，其仅为沙盒内部挂载视图，不在宿主机新增路径，无需入表）。
- **§8 不采纳清单**：除第 3 项（非 `127.0.0.1` 回环地址）与 B1、D2 直接关联、需随最终选型同步校准理由外，其余 6 项理由均充分成立。

---

## 5. 定稿前建议明确的四点

1. **B1 选型**：确认采用“保留 Unix socket + 只读运行目录薄 `bin/curl` 包装 + `socks5h://` 交 `relay.go` 解析 IPv4”（推荐），还是退回非 `127.0.0.1` 回环 TCP relay 并放宽 G3。
2. **D1 / B2**：定死沙盒内固定挂载点（如 `/mnt`），明确对目录、脚本、包装脚本、socket 全部显式 `os.Chmod`，并在真实测试覆盖 `umask 0077` 与 `curl -4`/`-s4`。
3. **D2 / M1 / M4**：确认是否一并屏蔽本机非回环网卡 IP、将 `/var/log/x-ui` 加入 `InaccessiblePaths`（及 `ProtectProc=invisible`），以及在 `relay.go` 拒绝非公网目的 IP。
4. **D3 / D4**：确认用 stderr 启动标记区分 `script_start_failed` 与 `script_failed`（并记录沙盒启动错误但不记录脚本输出），以及用 `Handler.Accepting()` 等待 `swept` 避免启动/恢复竞态误杀排队检测。
