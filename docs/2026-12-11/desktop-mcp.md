# desktop 的 MCP（命令行 stdio）实施记录（2026-12-11）

## 需求

用户希望给 `desktop` 加一个 MCP，方便：设置路由放行、查询容器 IP 与可访问域名、
打通不同子网的容器连接，用于本地开发测试验证。

## 决定（用户确认）

- SDK 用官方 `github.com/modelcontextprotocol/go-sdk`，钉死 `v1.9.1`。
- 传输只做命令行（stdio）：`docker-connector mcp`，由 IDE 拉起。
- 不加鉴权：MCP 进程只连本机 `127.0.0.1` 的守护进程 API。
- 不做 HTTP 传输端点（曾讨论过，最终放弃）。

## 取证

- 守护进程状态是进程内全局（`desktop/main.go` 的 `routes`/`iptables` map），唯一合法写入口
  是 dashboard 的 HTTP API；另一个进程不能安全地改这些状态，所以 MCP 只做 API 的适配层。
- 生效链路：写配置 → fsnotify → 2 秒防抖 → `loadConfig` → `syncDesiredStateAsync`
  PUT `/api/desired-state`（`desktop/service.go`、`desktop/config.go`、
  `desktop/vm_desired_state.go`）。写入后必须等，再回读。
- 容器清单是 container-dns 每 10 秒同步的内存快照（`desktop/container_dns.go`、
  `desktop/dashboard_containers.go`），响应自带 `stale`。
- 可解析域名只有 `<容器名>.<后缀>` 与 `<service>.<project>.<后缀>`（`desktop/container_state.go`）。
- 子网对只有“添加 `+`”和“删除”两个 HTTP 入口，没有创建 `-` 断开规则的接口；
  POST 原本不校验 CIDR 与重叠。
- CodeBuddy 的 `~/.codebuddy/mcp.json` 同时支持 `command/args`（stdio）与
  `url` + `transportType: "streamable-http"` 两种形态。

## SDK 调研结论（模块代理实测）

| 项 | 官方 go-sdk | mark3labs/mcp-go |
|---|---|---|
| 版本 / 日期 | v1.9.1 / 2026-12-07 | v1.8.0 / 2026-12-07 |
| `go` 指令 | 1.25.0 | 1.25.5 |
| 协议 | 2026-07-28、2025-11-25、2025-06-18、2025-03-26、2024-11-05 | README 写 2025-11-25；源码含 2026-07-28 |
| 单工具 server 体积（darwin/arm64） | 7,390,018 B | 5,738,162 B |
| handler | 泛型 + 强类型入参/出参 | builder，参数是 map |

跨 SDK、跨协议矩阵实测互通：官方 client 以最新协议与强制 `2025-11-25` 两种方式连两个 SDK
的 server 都能 `tools/list` 与 `tools/call`，非法入参在 handler 之前被拒。
注意事项：SDK 的 `MCPGODEBUG` 兼容开关会滚动删除（v1.7 的已在 v1.9.0 删除，
v1.9.0 的将在 v1.11.0 删除），因此版本钉死并配冒烟测试。

## 设计

```
IDE(Agent) ──stdio/JSON-RPC──► docker-connector mcp ──HTTP 127.0.0.1:<port>──► 守护进程 API
```

- MCP 进程不持有状态，每个工具是一次对守护进程 API 的调用；页面、工具和其它客户端走同一条校验、写入、热加载路径。
- 写工具统一“写后验证”：`awaitEffect` 轮询回读，默认 15 秒（`wait_sec` 可调），
  返回 `{changed, effective, detail, waited_ms}`；`changed=false` 表示原本就是这样（幂等）。
- 子网对的状态如实呈现：`untested` 表示还没有真实流量，不等于不通。
- 安全边界（非鉴权）：只连回环；删除类工具的 `confirm` 是 schema 必填；
  不暴露原始配置文件读写；每个工具带注解。

## 实施进展

- [x] **DRY 下沉（前置）**
  - `desktop/subnets.go`：候选子网合并的唯一实现 `subnetOptions()` + `GET /api/subnets`；
    来源优先级 网关已打开(0) / 网关可达(1) / VM Docker 网桥(2) / 已生效放行网段(3) / 当前规则(4)。
    VM 侧结果缓存 10 秒，VM 不可达时沿用上一份并返回 `vm_error`；发现结果保留到下次配置重载。
  - 前端 `desktop/dashboard/model.js` 的 `subnetOptions()` 改为消费 `/api/subnets`，删除 JS 里那份合并逻辑。
  - `handleAPIConfigIptables` 的 POST 复用 `normalizeCIDRString` 并新增 `validateSubnetPair`
    （与 VM `NewSubnetPair` 同一规则：须为 CIDR，不得相同或包含）。
  - 容器状态文案由守护进程下发（`/api/containers` 的 `status_labels`），前端删掉自己的映射表。
  - `/api/config/discover` 空结果返回 `[]` 而不是 `null`。
- [x] **工具层**（`desktop/mcp.go`、`mcp_tools.go`、`mcp_read.go`、`mcp_write.go`、`mcp_probe.go`）
  - `docker-connector mcp [-host 127.0.0.1] [-port 2511]`；stdout 只有 JSON-RPC，诊断走 stderr。
  - 11 个工具：
    - 只读：`get_status`、`list_routes`、`list_subnets`、`list_containers`、`check_connectivity`
    - 写入：`allow_route`、`remove_route`、`connect_subnets`、`remove_subnet_pair`、
      `reprobe_subnet_pair`、`set_container_dns`
  - `check_connectivity` 按域名/容器名解析 → 判断 Mac 内核是否有路由承载该地址 → 从 Mac 发起 TCP 连接，
    指出断在哪一步（`resolve` / `route` / `connect`）并给下一步；不在容器里执行命令。
- [x] **测试** `desktop/mcp_test.go`
  - 模拟守护进程：写入先落“配置”，400 毫秒后才到 Mac 路由与 VM（模拟文件监听 + 同步）。
  - 每个工具的用例（幂等、未生效时如实报告、VM 不可达、守护进程拒绝、`confirm` 缺失、
    守护进程不在时的提示）。
  - `mcp.NewInMemoryTransports()` 走真实协议层：`tools/list` 名称与注解、结构化输出、schema 拦截。
  - 真实 stdio 冒烟：测试二进制自我拉起为 server 子进程，client 连接、列工具、调工具。

## 测试抓到并修掉的问题

- **产品缺陷**：`wait_sec` 用 `int` 无法区分“没传”和“传 0”，默认 15 秒的等待实际从未生效，
  写完立刻报“未生效”。改为 `*int`。
- **产品缺陷**：前端把 `/api/subnets` 的整个响应对象当成数组，页面加载报
  `TypeError: (list || []) is not iterable`。真实浏览器回归抓到。
- **我的编译错误**：handler 写成两个参数，而 `ToolHandlerFor` 要求三个
  （中间是 `*CallToolRequest`）；一度误判为 Go 泛型推断问题。
- 子网对固定为一种书写顺序（掩码归一化 + 地址序），同一条规则只有一种拼法。

## 验证证据

- `desktop`：`go vet` 通过；`go test -race -count=1 .` 通过（含 stdio 子进程用例）。
  新增用例 24 个，与写入等待相关的用例在 2.6 秒内跑完。
- 构建：`darwin/arm64` 13,281,042 → 16,755,538 B（+3,474,496 B，来自 SDK）；
  `windows/amd64`、`windows/386` 交叉编译通过。
  `linux/arm64` 构建失败是存量问题：`desktop/` 只有 `net_darwin.go`/`net_windows.go`，本就不支持 Linux。
- `docker-connector mcp -h`：stdout 0 字节，用法在 stderr，退出码 0。
- 真实环境端到端（真实 stdio 子命令 + 官方 client，连一个由新二进制启动的备用守护进程）：
  - `tools/list` 返回 11 个工具，只读 5 个注解 `readOnlyHint=true`。
  - `get_status`：`dataplane=netstack`、网关在运行、两个方向的状态与中文含义；
    `list_routes`：每条 `mac=ok`、`vm=effective`；
    `list_subnets`：9 个候选，来源含“网关已打开”（两座网桥，带网桥名标签）与“已生效放行网段”，`routed=true`。
  - `remove_route` 不带 `confirm`：在进守护进程之前被 schema 拦下
    （`required: missing properties: ["confirm"]`）。
  - 守护进程不在：`连不上 docker-connector（http://127.0.0.1:2599）：请确认服务已启动，端口是否正确（-port）`。
- 前端回归（真实前端 + 新后端同一实例）：控制台 0 错误；
  配置页“1 条规则 · 9 个候选网段”、来源“网关已打开 / 已生效放行网段”；
  下拉列表 9 项、分组保留，标签形如“网段 · 来源 · 网桥名”；拓扑正常挂载。

## 操作事故与教训（如实记录）

验证时我起了一个备用守护进程，配置只复制了真实配置里的 `route` 行，没复制
`iptables 172.18.0.0/16+172.19.0.0/16`。备用实例向 VM 推送的期望状态因此缺这个子网对，
VM 按它做了收敛；而真实守护进程当时没在运行，没人把正确状态推回去。
受影响窗口约 32 秒（VM `last_reconcile` 10:33:26Z → 10:33:58Z）。
已用“9 条路由 + 1 条 iptables”的备用实例恢复，停掉后复核：VM 期望状态为
9 条路由 + 该子网对，网关两个方向在、`last_error` 为空；真实配置文件未被改动。

教训：**凡会推送期望状态的验证实例，配置必须与真实期望状态完全一致**
（所有影响 `buildDesiredNetworkState` 的行：`route`、`iptables`），启动前先逐行比对；
更稳妥的做法是先确认真实守护进程在运行，或先只读地记下 VM 的期望状态以便事后比对。

## 真实环境验收（用户部署并在 CodeBuddy 配置之后）

配置：`~/.codebuddy/mcp.json` 里 `docker-connector` 为 `command` + `args: ["mcp","-port","2521"]`；
brew 安装的二进制已带 `mcp` 子命令；守护进程以 root 运行、监听 `127.0.0.1:2521`。

验证方法：改 → 用独立手段核实 → 复原 → 再核实，全程只动可逆的东西。

- **IDE 通道**：CodeBuddy 加载了 11 个工具；经 IDE 的 MCP 通道调用 `get_status`、
  `list_containers(query="redis")` 返回真实数据。
- **查询容器地址与域名**：`list_containers` 返回 14 个容器及两种域名形式；
  与系统解析器对照一致（`redis.customcol-verify.docker` → `172.20.0.3`）。
- **连通性**：`check_connectivity` 对 6379、4317 报通（延迟 2–3 ms），对 1 端口报
  `connection refused` 并给出下一步；与 Mac 上 `nc` 的独立实测逐项一致。
- **路由放行**：`allow_route 10.222.0.0/16` 约 2.3 秒后 `effective=true`；
  独立核实 Mac 内核路由 `10.222/16 → 192.168.252.1 via utun0`、VM 前缀 9 → 10、配置文件新增一行。
  重复调用 `changed=false`；不带 `confirm` 的删除被 schema 拦下；
  `remove_route(confirm)` 后三项全部复原。
- **打通子网（真实跨子网流量）**：打通前 `dcn-test`（172.17.0.3）→ `172.19.0.2:4317` 不通；
  `connect_subnets 172.17.0.0/16 + 172.19.0.0/16` 后 VM 网关登记两个方向、在 172.17 上开网桥，
  同一测试变为**通**；真实流量后状态由 `untested` 变为“内核丢弃 · 网关应答”；
  `remove_subnet_pair(confirm)` 后恢复为不通，网桥与网段对回到初始状态。
- **应被拒绝的输入**：重叠或相同的子网、非法 CIDR、未登记的网段对复测、
  改已有路由的 expose、端口 0 —— 全部被拒绝且未写入。
- **`set_container_dns`**：后缀不变时 `changed=false`、`effective=true`。
- **复原核对**：VM 期望状态、配置文件的 `route`/`iptables` 行（逐行一致）、
  Mac 路由、容器名解析均与初始状态相同。

验收中发现并修掉：`get_status.configured_routes` 原先数的是状态接口的条目数，
把隧道自己的地址（标为 `extra`）也算进去，报 10 而配置只有 9 条。
改为从配置计数，并新增 `mac_extra_routes` 单独报告这类条目。
19:26 重新部署后生效，经该二进制调 `get_status` 复核为 `configured_routes = 9`、`mac_extra_routes = 1`。
这次部署一度让守护进程起不来，见下面的“重新部署后 MCP 连不上”。

## 恢复后的全量验证（2026-12-11 19:50–19:57）

方法：用接入配置里原样的命令走 stdio（已安装的二进制、`mcp -port 2521`），每个调用带超时；
写入类按「改 → 独立核实 → 复原 → 再核实」执行，独立手段是配置文件、`netstat`/`route get`、
`docker inspect/exec/events`、守护进程与 VM 的状态接口（`curl`）。
本会话没有暴露 IDE 的 MCP 工具，所以 IDE 自己的通道没有直接调用；
间接证据是 IDE 拉起的 8 个客户端进程为正常状态（19:42–19:43 启动）。

**握手与清单**：`initialize` 返回 `docker-connector 0.1.0`；`tools/list` 11 个工具，
只读 5 个注解 `readOnlyHint=true`、删除 2 个 `destructiveHint=true`，stdout 之外输出 0 字节。

**只读（全部与独立证据一致）**

- `get_status`：9 条配置 = 配置文件 9 条；9 个 VM 前缀 = VM 放行 9 个；`mac_extra_routes=1` = 状态接口 `extra=1`；
  后缀/端口/监听 = `/api/container-dns/status`；网段对两个方向的状态 = VM 网关。
- `list_routes`：9 条与配置、`netstat`（utun0）、VM 放行前缀、VM 期望状态逐条相同，每条 `mac=ok`、`vm=effective`。
- `list_subnets`：9 个候选，与 `/api/subnets` 的网段/来源/标签一致，`routed` 与路由一致。
- `list_containers(query="redis")`：2 个容器，地址与 `docker inspect` 相同，域名用系统解析器解析到同一地址。
- `check_connectivity`：按域名、按 IP 连 6379 均通（延迟 1–5 ms，与 `nc` 一致）；端口 1 报 `connection refused`
  并给出下一步；未知名称报错并指向 `list_containers`；端口 99999 被拒。

**写入（全部通过）**

- `allow_route`（测试网段 `10.77.0.0/16`，Mac 上无同前缀路由）：`wait_sec=0` 时 `changed=true, effective=false`
  （如实报未生效）；默认等待 2.35 秒后 `effective=true`；重复调用 `changed=false`；`10.77.0.9/16` 归一化为
  `10.77.0.0/16`；`/33` 被拒。独立核实：配置新增一行、`10.77/16 → 192.168.252.1 via utun0`、VM 前缀 9 → 10。
- `remove_route`：不带 `confirm` 被拒；未配置的网段 `changed=false`；带 `confirm` 后 2.6 秒报生效，
  三处复原，配置文件与基线逐字节相同。
- `connect_subnets`（172.17.0.0/16 + 172.19.0.0/16）：打通前 `dcn-test`（172.17.0.3）→ `172.19.0.2:4317` 不通，
  打通后连续 3 次通；VM 新开网桥 `kiri0`（172.17.0.1）、两个方向已登记；反序传参 `changed=false`；
  相同、重叠子网与非 CIDR 被拒。
- `reprobe_subnet_pair`：重检后第一条连接耗时 64.0 ms（对照 1–6 ms，`hold` 为 60 ms），结论不变；
  未登记的网段对、非 CIDR 被拒并给出下一步。只用 172.17 → 172.19 一个方向的真实流量验证，反方向只有单测覆盖。
- `remove_subnet_pair`：不带 `confirm` 被拒；带 `confirm` 后流量回到不通（3 次），网段对、网桥、期望状态与基线相同。
- `set_container_dns`：后缀不变 `changed=false, effective=true`；非法后缀被拒；改成 `dcverify` 后 2.04 秒报生效，
  `/etc/resolver/docker` 换成 `/etc/resolver/dcverify`、系统解析器随之改变；改回 `docker` 后 2.06 秒报生效并恢复。

**复原核对**：VM 期望状态（忽略时间戳）、VM 放行前缀与网段对、Mac 路由、解析器文件内容、
守护进程 `/api/config` 各字段均与基线一致。**配置文件没有逐字节复原**，见下面“与预期的出入”。

**与预期的出入（都是小问题，未改）**

- `reprobe_subnet_pair` 的返回文案有错别字：“已让两个方向的下一**条件**连接重新检验”
  （`desktop/mcp_write.go:352`，应为“下一条连接”）。
- `set_container_dns` 真改一次后，配置文件格式会变：`container-dns` 行被挪到文件末尾，并多出一行显式的
  `container-dns-port 53534`（原来没有这一行、取默认值），文件末尾换行丢失
  （`desktop/dashboard_containers.go:135-150`）。功能等价：`/api/config` 的 `container_dns` 与
  `container_dns_port` 与改之前相同。
- 重检是否生效在状态接口上看不出来：结论不变时 `since`/`evidence`/`state` 都不变，
  `testing` 只持续约 60 ms，网桥统计里没有扣包计数。

**没有验证的**

- IDE 自己的 MCP 通道（本会话未暴露该工具）。
- `set_container_dns` 的关闭/开启（空串后缀）路径：会移除解析器文件，扰动比改后缀大，没有执行。
- `allow_route` 的 `expose=true`、`list_containers` 的 `limit`、`list_subnets` 的 `refresh`。
- 守护进程不可达时的提示（需要停服务，没有做）。

**验证期间的外部事件（如实记录）**：改后缀期间 `.docker` 域名有 24 秒不可解析
（19:55:32–19:55:56，守护进程日志）。其间 Docker 事件显示 19:55:35 `springboot-jdk8u202-otel-demo-traffic`
被停止又启动，19:56:10 另一个项目的 compose（`custom-opentelemetry-collector/scripts/verify`）
重建了 `customcol-verify-collector`。本次验证没有执行任何 stop/start/compose，
但没有证据证明或排除它与 DNS 窗口有关；两个容器之后都在运行。

**现场**：测试产生的临时文件已清理；`/tmp/dc-mcp-verify/base.conf` 是改动前的配置文件副本，留着供恢复格式用。

## 重新部署后 MCP 连不上（2026-12-11）

**现象**：19:26 执行 `--skip-build` 重新部署后，IDE 里 MCP 工具报连不上；2521 无监听，
launchd 每 10 秒拉一次服务、12 分钟内 61 次全部 `Killed: 9`，守护进程日志一行没写。

**根因**：`do_replace_binary` 对已安装的二进制原地 `cp`。当时有 9 个 `mcp` 客户端
（IDE 拉起）正映射着这个文件，覆盖后执行该文件的进程卡死在 dyld（`_dyld_start+0`，
状态 `UE`，`SIGKILL` 也结束不了），守护进程起不来，IDE 的工具调用因此报
「连不上 docker-connector」。与 `build/` 产物逐字节相同的另一个文件、以及 `.bak`
都能正常执行——问题在文件，不在代码和配置。取证过程与教训见 `lessons-learned.md` 第 13f 节。

**恢复（用户执行）**：先删掉已安装文件再重新拷贝（路径指向新 inode），重启服务。
复核：`launchctl` 为 `running`，`/api/vm/status` 返回 200，经该二进制走完整 MCP 通道
`initialize` 正常、11 个工具在、`get_status` 返回真实数据。

**修复（已实施，未提交）**：`deploy/deploy-desktop.sh` 新增 `stage_and_move`
（同目录临时文件 → `chmod` → `mv -f`，失败时清理临时文件），备份和替换都走它，
两处原地 `cp` 已删除。验证：

- `bash -n` 通过；`--dry-run` 退出码 0，备份和替换各打印 `cp`/`chmod`/`mv -f` 三条命令；
- 临时目录实测：正常路径 inode 变化、权限 755、无残留文件；权限非法、源文件缺失
  均返回非 0 且清掉了临时文件；文件被存活进程映射时替换后，旧进程仍在、新进程 0.24 秒启动成功；
- 修复后的脚本还没有在真实部署里跑过（现网已是修好的文件，没有必要为验证再部署一次）。

**遗留**：

- `do_stop_service` 里有一句 `sudo brew services list` 没走 `run_cmd`，所以 `--dry-run`
  也会要 sudo 密码并卡住。属既有问题，这次没改。
- 卡死在 dyld 的 `mcp` 进程有十几个（IDE 拉起的，以及排查时产生的），杀不掉，重启后消失，无害。
- 内核里卡住的确切机制、launchd 记录的 `Killed: 9` 由谁发出，没有定位到。

## 遗留

- 未在真实环境观察到“VM Docker 网桥”这一来源：当前 VM 的自动发现返回空列表，
  该来源的合并逻辑只有单测覆盖。
- 状态文案仍有一处跨进程重复：`pairMeaning`/`routeMeaning` 与前端
  `desktop/dashboard/model.js` 的 `PAIR_STATES`/`statusLabels` 各写一份。
  消除它需要守护进程下发文案（如 `/api/labels`）并让前端消费，未纳入本次范围。
- 没有创建 `-` 断开规则的 HTTP 入口，所以没有“设为断开”的工具；`connect_subnets`
  遇到已存在的断开规则会明确报错而不是改它。
- `list_containers` 的清单最多滞后约 10 秒，`stale` 已透传。
- `go get` 把 `golang.org/x/sys` 从 2021 年的伪版本升到 `v0.41.0`（`songgao/water` 依赖它）；
  darwin 测试与 Windows 交叉构建通过，但这是本次唯一被动升级的间接依赖。
- 配置文件里的端口以守护进程的实际监听为准（2026-12-11 19:42 复核为 2521 可达）。
