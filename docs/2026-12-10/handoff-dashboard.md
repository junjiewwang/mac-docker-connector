# 交接：重写 Mac 端 Dashboard 前端（含“容器”页签）

> 写给接手的人。目标：把 `desktop/` 的 dashboard 前端整体重写，并新增“容器”页签。
> 本文是入口，细节看“文档清单”。时间基准：2026-12-10。

## 当前状态（2026-12-10 实施后，先看这里）

用户说“开始实施”后已完成，改动**未提交**，基线提交是 `2b0682a`。
下文 §2、§4 描述的是实施前的状态，读的时候按这里更正：

- `desktop/go.mod` 已是 `go 1.25`；`desktop/dashboard_html.go` 已删除。
- 前端在 `desktop/dashboard/`（`index.html`、`app.css`、`api.js`、`core.js`、`views.js`、`app.js`，
  ES Modules），`desktop/dashboard_embed.go` 用 `//go:embed` 内嵌，`/static/` 分发静态资源。
- 页签只剩 Routes、Configuration、Containers；VM Links 页与 Mac 侧 `vm-link` 配置、
  `vmLinks` 全局、`/api/config/vm-link` 均已删除（用户决定后续只用 netstack）。
  后端 `/api/vm/*`、`/api/vm/status` 保留。
- 新增 `desktop/container_state.go`（`containerState` + `dnsRuntime` + `atomic.Pointer` 发布）、
  `desktop/dashboard_containers.go`（`/api/containers`、`/api/container-dns/status`、
  `PUT /api/config/container-dns`）、`desktop/dashboard_containers_test.go`。
- 首页 4 张隧道卡合 1 张，另有“数据面”“容器名解析”两张状态卡；配置页有
  `container-dns` / `container-dns-port` 入口。
- 已验证：`go vet ./...`、`go test -race -count=2 ./...`、构建
  `build/docker-connector-desktop`、本机 2530 端口临时实例的页面/静态资源/接口与三个页签、
  `esc()` 转义。**仍需用户执行 `bash deploy/deploy-desktop.sh --skip-build` 并按 §5.5 验收。**
- 第二轮（同日）：按 `frontend-design` 重做视觉与 netstack 控制台——内嵌字体、
  “仪表化技术海图”深色为主（保留浅色 token）、信号带与**常驻诊断栏**（链路剖面、
  目的策略、能力状态、已知边界），三页签不变；详见 `dashboard-containers-view.md`
  的“第二轮”一节。第三轮（同日）：局部滚动 + 细滚动条、无感刷新（归一化比较与
  `data-live` 补丁）、配置页旧功能折叠、路由三态一致性视图；详见同一文档“第三轮”。
  仍未部署，改动未提交。

## 0. 一句话目标

把 Mac 端的 dashboard 页面（`http://127.0.0.1:2521/`）按 Kiri UI 的**组织方法**重写：
真实文件 + 编译期内嵌、样式 token、单一状态对象、`render()` 分发、每视图一个 `renderX()`、
统一 `table()`/`esc()`/三态/提示条、事件委托；新增“容器”页签展示容器和它们可用的名字；
**去掉 VM Links 页**；不做多语言。

## 1. 工作方式（用户的要求，必须遵守）

- **只在用户明确说出“开始实施”后才改代码**；之前只讨论方案。每个断言先有来源（实测或代码行），
  没有就说“不知道”。
- 实施时维护记录文档：需求、进展、未完成、遗留，放 `docs/` 下，不含敏感信息。
  `docs/` 是本地记录目录，**不要提交**。
- 代码遵循设计原则：高内聚低耦合、复用现有做法、清掉无用代码、消除重复。
- **不要替用户提交代码**。本仓库全部工作都未提交，在分支 `feat/netstack-dataplane` 的工作区里。
- **没有 sudo**。Mac 端的二进制属于 root、服务是 root 服务：替换与重启由用户执行
  （`bash deploy/deploy-desktop.sh --skip-build` 用 `build/` 下已构建的二进制）。
  接手者能做的是：构建到 `build/docker-connector-desktop`，然后请用户部署。
- 验证 VM 端时用 `docker --context kiri`。不要拿别的 Kiri 实例或 `tests/e2e.sh` 去动默认实例。
- 构建失败不部署；重建镜像后重新验证。

## 2. 仓库与环境事实

- 仓库：本机 `mac-docker-connector` 工作区根目录，分支 `feat/netstack-dataplane`，
  基于提交 `dccb336`。**所有改动都未提交**（`git status` 可见约 18 个改动 + 若干新文件）。
- 两个 Go 模块：
  - `docker/`：VM 端 `desktop-connector`，模块名 `desktop-connector`，`go 1.22.0`。
    测试：`cd docker && GOTOOLCHAIN=go1.25.5 go test -race -count=2 ./...`；
    `go vet` 在 darwin、`GOOS=linux GOARCH=arm64`、`amd64` 三种下都应干净。
  - `desktop/`：Mac 端 `docker-connector`，模块名 `docker-connector`，**目前 `go 1.13`**
    （本次要升到 `go 1.25`）。测试：`cd desktop && GOTOOLCHAIN=go1.25.5 go test -race ./...`。
    本机默认工具链是 go1.25.5。
- Mac 端构建（与 `deploy/deploy-desktop.sh` 一致）：
  `env GOOS=darwin GOARCH=arm64 CGO_ENABLED=0 go build -C desktop -o ../build/docker-connector-desktop .`
  （`-C` 必须是第一个 flag）。`build/` 被 git 忽略。
- Mac 端服务：`/opt/homebrew/opt/docker-connector/bin/docker-connector -config /opt/homebrew/etc/docker-connector.conf`，
  以 root 运行；日志 `/opt/homebrew/var/log/docker-connector.log`；配置文件属普通用户，可直接改。
- VM 端连接器（已在 Kiri 上运行）：
  `docker run -d --name desktop-connector --network host --restart always -v /var/run/docker.sock:/var/run/docker.sock:ro desktop-connector:netstack desktop-connector -addr=192.168.252.1/24 -port=2521 -host=198.19.248.254 -mode service -dataplane netstack -docker-socket /var/run/docker.sock`
  镜像是本地 `docker build docker/` 出来的。**`-addr` 必须与 Mac 端隧道网段一致**（Mac 端 `addr 192.168.252.1/24`）。
  注意 `-addr` 默认值仍是上游的 `192.168.251.1/24`，漏了会全不通。
- 隧道：Mac 端地址 `192.168.252.2`，VM 端 `192.168.252.1`；VM 的 HTTP API 在 `http://192.168.252.1:2522`
  （只经隧道可达）；Mac 的 dashboard 监听 `127.0.0.1:2521`（HTTP，与 UDP 隧道同端口）。
- Kiri 自带 `http://<容器名>.kiri.local/`（路由器 80/443，只到容器暴露的 HTTP 端口），与本功能无关，
  但别把它误判成本功能的验证结果（`<名字>.kiri.local:8080` 返回的是 Kiri 自己的界面）。

## 3. 已经完成并在运行的东西（不要动，要复用）

### 3.1 VM 端 netstack 数据面

`-dataplane netstack`：用户态协议栈终结 TCP/UDP/ICMP，无需 `NET_ADMIN` 和 `tun`。默认数据面仍是 `tun`。
详见 `netstack-dataplane.md`。

### 3.2 按容器名访问（刚上线）

- **Mac 端** `desktop/container_dns.go`：
  - 配置 `container-dns docker`（后缀）、`container-dns-port`（默认 53534）。
  - 在隧道地址 `192.168.252.2:53534` 上起 DNS（UDP+TCP），写 `/etc/resolver/docker`（带标记
    `docker-connector:container-dns`，停服务时移除）。
  - 每 10 秒向 VM 取清单（`syncContainers`），失败沿用上一份。
  - 关键类型：`containerRecord`（name/service/project/addresses/address）、`containerListing`、
    `names`（名字 → 地址的索引，`resolve` 带锁）、`containerDNSService`（正在运行的服务，
    全局 `containerDNSServiceRunning`，受 `containerDNSMu` 保护）、`reconcileDNS`（调度与 15 秒重试）。
  - DNS 报文是自写的极小编解码（`desktop/go.mod` 原来是 `go 1.13`，没引 `x/net`）。
- **VM 端** `docker/internal/dockerapi`：经 unix socket 调 Docker API（只读
  `GET /v1.24/containers/json`，带缓存）。`GET /api/docker/containers` 返回
  `{ok, error?, containers:[{name, service, project, addresses, address}]}`，
  `address` 是 VM 端按期望状态网段选出的那个。
- 名字规则：`<容器名>.docker`、Compose 的 `<服务>.<项目>.docker`；多副本返回全部 IP；
  `host` 网络的容器没有名字；TTL 10 秒。
- 已验证（2026-12-10 17:10 用户部署后）：`/etc/resolver/docker` 已写入，`dscacheutil` 能解析，
  ES 的 9300 端口按名字可连，应答的是容器本身。
- 单测：`desktop/container_dns_test.go`（带 `-race`）、`docker/internal/dockerapi`、
  `docker/control_test.go`。

## 4. 现有 dashboard（要被重写的）

### 4.1 文件

- `desktop/dashboard_html.go`：一个 2264 行的 Go 原始字符串常量 `dashboardHTML`，整页 HTML+CSS+JS。
- `desktop/dashboard.go`（1146 行）：HTTP 处理函数与状态采集。

### 4.2 后端接口（`dashboard.go`，全部保留行为）

| 路径 | 作用 |
| --- | --- |
| `/` | 返回页面（`w.Write([]byte(dashboardHTML))`，约 173 行） |
| `/api/status` | 连接器状态 + 路由校验结果 |
| `/api/routes/verify`、`/api/routes/fix` | 校验 / 修复缺失路由 |
| `/api/config`、`/api/config/raw` | 读配置 / 读原始配置 |
| `/api/config/{route,iptables,expose,token,hosts,proxy,basic,discover,vm-link}` | 各配置项增删 |
| `/api/vm/status`、`/api/vm/*` | VM 状态；`/api/vm/*` 是反向代理（去掉 `/api/vm` 前缀打到 VM 的 HTTP API） |

### 4.3 现有页签与要保留的功能

- **Routes**（默认页签）：顶部状态卡（连接器、隧道、VM 等八张）、Route Verification 摘要
  （OK / Missing / Conflict / Wrong GW / Extra）、一键修复、Route Details 表。
- **Configuration**：基础配置、子网互通(iptables)、DNS & 代理、路由管理、导出与令牌、原始配置编辑器。
- **VM Links**：**去掉**（用户决定）。

### 4.4 旧 JS 里有参考价值的东西

已有 `esc`、`showToast`、`showConfirm`、`switchTab`、`fetchData`（轮询 `/api/status`）、
`loadConfigTab`/`renderConfig*`、VM 链路的 SSE（`/api/vm/links/stream`）、“差量更新”的
`updateRowCells`。**不要照搬无锁读全局变量的做法**（见第 6 节）。

## 5. 本次任务

### 5.1 用户的决定

1. `desktop/go.mod` 的 `go` 指令升到 **`go 1.25`**（为了 `//go:embed` 等新特性）。
2. **全部重写**（不是只接线）：Routes、Configuration 都按新结构重写；**VM Links 页不要了**。
3. 不做多语言，文案保持中文。

### 5.2 参考写法：Kiri UI

路径 `~/githubWorkspace/kiri/crates/kiri/src/ui/`，主文件 `index.html`（约 14800 行）。只读参考。
可照搬的方法（已核实行号）：

| 方面 | 做法 | `index.html` 位置 |
| --- | --- | --- |
| 样式 token | `:root` 里的颜色、语义色、表面、文字、字体；字号四档；深色默认，浅色走 `prefers-color-scheme` 与 `data-theme` | 10–29、51、31–44 |
| 状态 | 集中的 `const ui = {...}` | 3157 起 |
| 渲染 | `render()` 分发到 `renderContainers()` 等；行是返回字符串的纯函数 `containerRow()`；统一 `table()` 落 DOM，内容相同不重绘 | 8840–8842、6932、5881 |
| 安全 | 插值一律 `esc()` | 3155 |
| 交互 | 内容区一个事件委托，`data-*` 指令 | 约 10460 起 |
| 三态 | `renderEmpty()`、`noMatch()`、`toast("error")` | 5844、6078、9026 |
| 图标 | path 字典 `PH`，`fill: currentColor` | 9258、14793 |
| 轮询 | `document.hidden` 时暂停，回前台补拉 | 8101 |

**不照搬**：Tauri 的 IPC 推送（本项目是浏览器里的 HTTP，用 `fetch` 轮询）；多语言；
列宽拖动、多选、整页详情等重交互。

### 5.3 建议的落点

- `desktop/dashboard/` 下放真实文件（`index.html`、`app.css`、`app.js` 等），用 `//go:embed`
  打进二进制，`/` 的处理函数改为写出嵌入内容。
- 后端新增两个只读接口（细节可调整，语义不变）：
  - `GET /api/containers`：容器清单（容器名、Compose 服务/项目、地址、可用的名字）。
    数据直接取进程里已有的清单，不要再打 VM。提示：`containerDNSService` 目前只保留
    “名字→地址”索引，不保留每台容器的服务名/项目名；需要在 `syncContainers` 里把最近一次
    清单存下来（带锁或 `atomic.Value`），HTTP 处理函数与同步 goroutine 是并发的。
  - `GET /api/container-dns/status`：是否启用、后缀、端口、resolver 文件路径与是否存在、
    最近一次同步时间与是否成功。
- **“容器”页签**（侧边栏项）：
  - 摘要条：运行中容器数、可按名字访问的数量、解析服务状态（运行中 / 未启用 / 启动失败及原因）。
  - 表格：容器名 | Compose 服务 / 项目 | 地址 | 可用的名字 | 状态；每行“复制名字”。
  - 搜索框按名字、服务名、地址过滤。
  - 空态按原因给指引：没启用（给出 `container-dns docker` 这行配置）、VM 端没挂 socket、隧道没连上。
- **VM Links 去掉的范围**：页面与相关 JS/SSE 去掉。后端 `/api/vm/*`、`/api/vm/status` 建议**保留**
  （数据面状态、VM 健康要用）；`/api/config/vm-link` 是否保留由接手者判断——配置里的
  `vm-link` 行是控制面的一部分，去掉接口后只能手改文件。**这是需要向用户确认的一点。**

### 5.4 已知问题与坑

- **Mac 端有无锁的全局 map**（`routes`、`sessions`、`tokens`、`iptables`、`vmLinks` 等），
  配置热加载时会写。**新代码不要在并发 goroutine 里遍历它们**（会 `concurrent map iteration and write`
  崩溃）。现有 `discoverDockerSubnets`、`handleAPIConfig*` 有此隐患，重写时别扩大。
  选地址放到 VM 端做就是这个原因。
- `client_connected` 已在第四轮修复：改为 15 秒内有任意入站数据报才算在线，
  新增 `client_last_seen`，`client_addr` 保留最后已知地址；见 `dashboard-containers-view.md` 第四轮。
- **Route Verification 把 `192.168.252.2` 报成 1 条 Extra**，同时显示“所有路由均已正确配置”和
  “100% healthy”，三种说法矛盾。`verifyRoutes`（`dashboard.go` 300 行起，Extra 判定在约 358–386 行）
  的判定没有深查，重写时不要照抄这个结论，先确认是不是误报。
- macOS 上 5353 是 mDNS 的端口；53 在所有地址上被系统通配占用。
- `desktop/config.go` 原本就没被 gofmt 格式化过，重写后格式化只动自己改的文件。
- zsh 里带空格的变量不分词；长任务用 `run_in_background` 而不是 `&`。

### 5.5 验收标准

1. `cd desktop && GOTOOLCHAIN=go1.25.5 go vet ./... && go test -race ./...` 通过。
2. 构建出的二进制经用户部署后：
   - `http://127.0.0.1:2521/` 打开正常，三个页签（Routes、Configuration、Containers）可用，
     VM Links 不再出现；
   - Routes：校验结果、一键修复与重写前行为一致；
   - Configuration：除 vm-link 外的各项增删可用，保存后配置热加载生效；
   - Containers：表格里能看到 10 个左右容器，名字可复制，
     `dscacheutil -q host -a name <容器名>.docker` 解析出的地址与表格一致；
   - 页面不可见时轮询暂停，回到前台恢复；
   - 所有插值过转义（用一个带 `<` 的容器名或路由做一次手工验证）。
3. 回归：隧道、按名字访问、按 IP 访问都不受影响
   （`curl http://172.18.0.2:8080/` 与 `curl http://springboot-jdk8u202-otel-demo.docker:8080/` 都返回
   `{"service":"springboot-jdk8u202-otel-demo"}`）。

## 6. 文档清单（都在 `docs/2026-12-10/`，未提交）

| 文件 | 内容 |
| --- | --- |
| `dashboard-containers-view.md` | 本次任务的页面分析与重构方案 |
| `container-dns.md` | 按名字访问的方案、进展、踩过的坑 |
| `netstack-dataplane.md` | netstack 数据面的需求、验证、遗留 |
| `lessons-learned.md` | 经验教训（部署参数、nil 接口、变异验证、`dig` 验报文等），**接手前建议通读** |

## 7. 第一步建议

1. 通读 `lessons-learned.md` 与 `dashboard-containers-view.md`。
2. 向用户确认第 5.3 节里“去掉 VM Links 的范围”那一点。
3. 等用户说“开始实施”，再按“先立核心与文件结构 → 后端两个接口 → 三个页签逐个重写 →
   构建并请用户部署 → 验收”的顺序做。
