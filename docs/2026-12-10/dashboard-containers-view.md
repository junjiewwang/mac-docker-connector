# Dashboard：增加“容器”视图（设计与实施记录）

来源：用户在按名字访问功能上线后提出“分析设计页面，完善页面可以查看”。前半部分是实施前的
分析与设计（依据是当时的 `desktop/dashboard.go`、`desktop/dashboard_html.go` 与在线页面
`http://127.0.0.1:2521/`），后半部分“实施进展”记录用户说“开始实施”之后的落地情况；
描述旧页面的段落保留作历史对照。

## 现状

页面三个页签：Routes（默认）、Configuration、VM Links。

### 分析

1. **回答的问题已经变了**。首页回答的是“这些网段的路由对不对”，而按名字访问上线后，
   用户更常问的是“有哪些容器、怎么访问它们”。页面上没有任何容器层的信息。
2. **顶部八张卡里四张是同一件事**：Local IP、Peer IP、TUN 接口、接口名称都是隧道本身，
   各占一张卡；而真正影响能不能访问的两个状态完全看不到：
   - VM 端用的是什么数据面（`netstack` 还是 `tun`）、是否健康；
   - 容器名解析是否在跑。
   `dashboard.go`、`dashboard_html.go` 里没有一处引用 `container-dns` 或 `dataplane`。
3. **新配置只能手改文件**。Configuration 页的 “DNS & 代理” 区只有 hosts 一项；
   `container-dns`、`container-dns-port` 没有入口。
4. **一处可疑的提示**：Route Verification 把 `192.168.252.2` 报成 1 条 Extra，
   而它就是隧道自己的地址（建 `utun0` 时自带的主机路由）。同一块里还显示“所有路由均已正确配置”
   和 “100% healthy”，三个说法互相打架。是否是误报要看 `verifyRoutes` 的判定，本次没有深查。
5. **没有“清单”类数据在 Mac 端落地**：dashboard 每次都现场算，没有缓存；
   容器清单每 10 秒已经同步到 Mac 端进程内存里（`containerDNSService`），可以直接复用。

## 设计

### 1. 新页签“容器”（侧边栏第四项）

- **摘要条**：运行中容器数、可按名字访问的数量、解析服务状态
  （运行中 / 未启用 / 启动失败及原因）。
- **表格**：容器名 | Compose 服务 / 项目 | 地址 | 可用的名字 | 状态。
  - “可用的名字”列出 `<容器名>.docker` 与 `<服务>.<项目>.docker`，点击复制。
  - 状态：`可解析` / `host 网络无地址` / `未在路由网段内`。
- 顶部一个搜索框，按名字、服务名、地址过滤。
- 空态要说清楚为什么空：没启用（给出配置行）、VM 端没挂 socket、隧道没连上。

### 2. 首页卡片精简

- 四张隧道卡合成一张“隧道”（`192.168.252.2 ↔ 192.168.252.1`，`utun0`）。
- 腾出的位置放两张状态卡：“数据面”（名称 + VM 端健康）、“容器名解析”（后缀 + 状态 + 数量），
  点击跳到容器页。

### 3. 配置页补入口

- “DNS & 代理” 区加 `container-dns` 后缀和 `container-dns-port` 端口两项，
  走现有 `addConfigLine` / `removeConfigLine` 的做法，保存后配置文件监听会自动生效。

### 4. 数据来源（Mac 端只读接口）

- `GET /api/containers`：直接读进程内的清单快照（`containerState`，由 DNS 服务发布），
  不再打 VM；未启用时按状态字段给空态文案（实施时收口，见“已确认的范围”）。
- `GET /api/container-dns/status`：是否启用、后缀、端口、resolver 文件路径与是否在、
  最近一次同步时间与是否成功。
- 数据面状态：代理 VM 的 `/api/dataplane/status`，取名称和计数。

## 不在本次范围

- 改 `verifyRoutes` 的判定（“Extra”那条先确认是不是误报，另议）。
- 容器的启停、重建等写操作：dashboard 只读展示容器。
- K8s Service 名解析。

## 实施顺序（已按此执行）

- S0 go 指令升 1.25 并单独回归。
- S1 状态源 + 两个只读接口 + 单测。
- S2 整页按新结构重写、三个页签（含去掉 VM Links 与 `vm-link` 配置）。
- S3 首页卡片精简、配置页两项入口（用户确认要做）。
- S4 构建、本机核对、文档更新；需要用户在 Mac 上重新部署才能看到。

## 范围调整（用户决定）

- 功能范围包含：容器页签及数据接口、首页卡片精简、配置页入口；实现手段是整页重写。
- 用户要求前端**参考 Kiri 的写法重构**（`kiri/crates/kiri/src/ui/`），S2 改为在新结构里实现。

## 前端重构方案：参考 Kiri UI 的写法

### Kiri 的做法（依据 `index.html` 行号，已抽查核实）

| 方面 | 做法 | 位置 |
| --- | --- | --- |
| 组织 | 单文件三段式；静态 HTML 只有骨架，内容全由 JS 渲染；无模块语法，状态集中在 `const ui = {...}` | 骨架 2872–2941，`ui` 3157 起 |
| 样式 | `:root` 里的 design tokens：颜色、语义色、表面、文字、字体；字号只有四档；深色为默认，浅色走 `prefers-color-scheme` 和 `data-theme` 两路 | 10–29、51、31–44 |
| 渲染 | 声明式：数据 → 模板函数拼字符串 → `table()` / `setHTML()` 落 DOM，`morph()` 增量更新、相同即跳过；每个视图一个 `renderX()`，`render()` 分发 | `table` 5881，`render` 8840–8842，`containerRow` 6932 |
| 安全 | 插值一律 `esc()`；纯文本用 `textContent` | 3155 |
| 交互 | 内容区一个事件委托，靠 `data-*` 指令 | 约 10460 起 |
| 状态 | 空态 `renderEmpty()` / `noMatch()`、加载态、`toast("error")` 各一套 | 5844、6078、9026 |
| 图标 | path 字典（`icons.js` 的 `PH`），`data-ph` 占位或内联，`fill: currentColor` | 14793、9258 |
| 数据 | 宿主 IPC 推送，页面不轮询；个别轮询在 `document.hidden` 时暂停、回前台补拉 | 2951、10092、8101 |
| 国际化 | 英文原文即 key，`lang/<tag>.json` 字典，`tr()` | 3103 |

### 可照搬的与不可照搬的

照搬的是**组织方法**，不是技术栈：

- 照搬：token 化的样式；单一状态对象 + `render()` 分发 + 每视图一个 `renderX()`；
  行是返回字符串的纯函数；统一 `table()`、`setHTML()`、`esc()`、`toast`、空态/加载态/错误态；
  事件委托；图标 path 字典。
- 不照搬：Tauri 的 IPC 推送（本项目是浏览器里的 HTTP，用 `fetch` 轮询，
  保留“页面不可见时暂停、回前台补拉”）；40 种语言；列宽拖动、多选、整页详情。

### 本项目的做法

1. **文件拆出来**：现在页面是 `dashboard_html.go` 里一个 2264 行的 Go 原始字符串。
   改为 `desktop/dashboard/` 下的真实文件（`index.html`、`app.css`、`app.js`），用 `//go:embed` 打进二进制，
   编辑器才有语法高亮，CSS/JS 也才好读。
2. **先立核心，再做容器页**：token、`ui`、`render()`、`table()`、`esc()`、事件委托、`toast`、
   三态、`fetch` 封装（不可见时暂停）。
3. **全部重写**（用户决定，取代原先“只接线”的想法）：Routes、Configuration 都按新结构重写；
   **VM Links 页去掉**。
4. **“容器”页按 Kiri 的列表样板写**：`renderContainers()` → `table(COLUMNS, rows.map(containerRow))`，
   行上有“复制名字”按钮（`data-c`），顶部搜索框过滤，空态按原因给不同的文案和指引。
5. **数据接口**：即 S1 的两个只读接口（`/api/containers`、`/api/container-dns/status`）。

### 用户已决定（2026-12-10）

- `desktop/go.mod` 的 `go` 指令升到 `go 1.25`。
- 全部重写：Routes、Configuration 都按新结构重写；**VM Links 页去掉**。
- **首页卡片精简、配置页入口也做**（用户后补确认，取代原先“本轮只做第 1 项”）。
- 后续只用 netstack，`vm-link` 用不上：Mac 侧的 `vm-link` 配置、全局状态、
  `/api/config/vm-link` 接口一并删除；VM 侧 tun 数据面的链路代码暂留。
- 不做多语言，文案保持中文。

### 已确认的范围

- 页面与相关 JS/SSE 去掉；后端 `/api/vm/*`、`/api/vm/status` 保留（VM 健康检查与
  `/api/vm/dataplane/status` 要用）；`/api/config/vm-link` 删除。
- `/api/containers` 只读 Mac 进程内的清单快照，不打 VM；空态由状态字段驱动。

## 实施进展（2026-12-10，用户说“开始实施”后）

- [x] `desktop/go.mod` 升到 go 1.25；修正 `fmt.Errorf` 非常量格式串（新版 `go vet` 要求）。
- [x] `desktop/container_state.go`：`containerState` 单一状态源（`byName` 索引 + 清单快照 +
      时间戳/错误）与独立的 `dnsRuntime`；`currentContainerState` 用 `atomic.Pointer` 发布。
- [x] `desktop/dashboard_containers.go`：`/api/containers`、`/api/container-dns/status`、
      `PUT /api/config/container-dns`；单测覆盖状态、空态、锁不阻塞、配置保存。
- [x] `desktop/dashboard/` 真实文件（`index.html`、`app.css`、`api.js`、`core.js`、
      `views.js`、`app.js`，ES Modules）+ `desktop/dashboard_embed.go` 的 `//go:embed`；
      删除 2264 行的 `dashboard_html.go`；`/static/` 静态资源路由。
- [x] 三个页签（Routes、Configuration、Containers）；首页 4 张隧道卡合 1 张，
      加“数据面”“容器名解析”两张状态卡；配置页加 `container-dns` 与 `container-dns-port` 入口。
- [x] 删除 Mac 侧 `vm-link` 全链路；README / README-ZH / GUIDE 的期望状态示例改为 `routes`。
- [x] 验证：`go vet ./...`、`go test -race -count=2 ./...`、ES Module 语法检查、
      构建 `build/docker-connector-desktop`；本机 2530 端口起临时实例，静态资源与接口 200，
      三个页签在浏览器中渲染无 JS 报错，`<b onmouseover=...>` 配置值经 `esc()` 转义未成标签。

## 未完成任务

1. 用户部署：`bash deploy/deploy-desktop.sh --skip-build`（Mac 端服务属 root，需用户执行），
   部署后按 `handoff-dashboard.md` 5.5 验收三个页签、复制名字、解析结果与回归。
2. 清理 `/opt/homebrew/etc/docker-connector.conf` 里 6 行 `vm-link`（删解析后会报
   `unknown action` 警告，不影响功能）。
3. VM 侧 tun 数据面链路代码（`link_*.go`、`VMLinks` 等）随“确认删除 tun”再清理。

## 遗留问题

- `verifyRoutes` 把 `192.168.252.2` 报成 1 条 Extra 是误报（本机隧道地址的主机路由），
  本轮未修；新页面不再显示“所有路由均已正确配置”这类与 Extra 矛盾的文案。
- `client_connected` 在客户端消失后不清；`sessions` 等全局 map 仍无锁（未扩大使用）。
- VM 端 netstack 重启后偶发约 20–25 秒不可达，未定位（见 `netstack-dataplane.md`）。
- 前端 `setHTML` 用 `innerHTML` 是刻意的：视图插值一律经 `esc()`，只有视图里的字面量是 HTML。

## 第二轮：按 `frontend-design` 重做视觉 + netstack 控制台（2026-12-10）

### 需求与决定

用户要求“根据 frontend-design 优化前端页面”，先梳理 netstack 后端能力再设计页面。
按技能的设计四问定的方向：**“仪表化技术海图”**——深墨蓝 + 单一信号色、编辑式编号排版、
大号等宽数字、不对称布局；记忆点是**“链路剖面图”**，把 `netstack.handle()` 的判定链
（入站 → 完整性/分片 → 目的策略 → ICMP 中继 → 本地拨号 → 回包）逐级点亮并挂上计数，
让“丢在哪一步”一眼可见。

用户决定：① 内嵌字体文件（离线可用）；② 诊断栏**常驻**（不新增第 4 页签，三页签不变）；
③ 深色为主、保留浅色 token；④ 不给后端加配置字段；⑤ 不做跨刷新历史。
因此 MTU/超时/边界作为“源码常量与既有实测”静态展示，速率只由前端 15s 采样的
累计计数差值算出，刷新页面后重新采样。

### 后端能力依据

- `docker/internal/dataplane/dataplane.go:26-71`：`Dataplane`/`Reporter` 与 10 个累计计数。
- `docker/internal/dataplane/netstack.go:270-298` 的判定链、`:78-95` 的超时常量、
  `:336-390` 的 TCP/UDP 会话、`:300-315` 的 echo 中继。
- `docker/internal/dataplane/destinations.go:10-48`：默认拒绝的前缀策略。
- `docker/vm_http_server.go:132-160`：`/api/dataplane/status` 的
  `dataplane/stats/destinations/echo_socket/echo_relay_off/time`；
  `docker/auto_reconciler.go:142-157` 的收敛状态；`/api/vm/health` 的 mode/version。
- 观测缺口：计数是累计值，无历史、无会话明细、无配置值 API，`dropped` 不细分原因。

### 实施进展

- [x] 内嵌 3 个 latin 子集 woff2（Space Grotesk 可变 400–700、IBM Plex Mono 400/600，
      共约 42 KB）与 `desktop/dashboard/fonts/LICENSE.txt`（SIL OFL 1.1），无 CDN 依赖。
- [x] `index.html`/`app.css` 重写：@font-face、深色为主 + 浅色 token、40px 网格与微光背景、
      顶栏 + 侧栏 + 信号带 + 主区/诊断栏 2.1:0.95 不对称布局、CSS counter 编号小节、
      分级字号、两处动效（首次淡入、轮询呼吸点）与 `prefers-reduced-motion` 全关。
- [x] `views.js`：`signal()`（数据面、活跃 TCP/UDP 会话、入出站包每秒、sparkline）与
      `renderDiagnostics()`（链路剖面、目的策略芯片、能力状态、已知边界；tun 分支单独呈现）。
- [x] `core.js` 加 `fmt/rate/sparkline` 与 `ui.history`（上限 40 个内存采样）；
      `api.js` 加 `/api/vm/reconcile/status` 与 `/api/vm/health`；
      `app.js` 改为渲染信号带与常驻诊断栏，计数采样、aria 同步、脉冲。
- [x] 可访问性：`role=tablist/tab/tabpanel`、`aria-selected`、方向键切页、
      `aria-live` 播报、`:focus-visible` 焦点环、状态文字不靠颜色单独表达、响应式断点。
- [x] 验证：`go vet`、`go test -race -count=2`、构建、ES Module 语法；本机 2530 端口
      临时实例中 3 个字体与 6 个静态资源 200；浏览器实测信号带、6 节点剖面、
      12 个放行前缀、`raw` echo、收敛时间、速率与 sparkline、三页签、转义与无 JS 报错。

### 未完成

- 用户部署 `bash deploy/deploy-desktop.sh --skip-build` 后按 `handoff-dashboard.md` §5.5 验收。
- 第 4/5 项按用户决定不做：后端配置字段、跨刷新历史。

### 遗留

- 验证副作用（已处置）：临时实例用**空配置**启动会向同一个 VM 推空期望状态，短暂清空
  netstack 放行前缀；已改为复制线上 12 条 route 再验证，收尾核对 `destinations` 恢复 12 个，
  按 IP 与按名字访问均 200。以后起第二个实例必须带上与线上一致的配置。
- 计数采样间隔不固定（切页/手动刷新也会采样），速率是相邻两次采样的瞬时值。
- `setHTML` 的 `innerHTML` 是刻意的：所有插值经 `esc()`，仅视图字面量是 HTML。

## 第三轮：局部滚动、无感刷新、配置折叠与一致性视图（2026-12-10）

### 决定

用户就四个问题拍板：① 用细滚动条，且要**局部页面内容滚动**；② 旧功能**先折叠**，
后端代码删除单独决定；③ 一致性比较要把 `/api/status` 的 Mac 内核路由校验并进
「路由管理」同一行。另确认：诊断栏目的策略与路由管理不重复（同一条数据链的
期望端与生效端），但要消除界面上 CIDR 列两遍的问题。

### 依据

- 「DNS & 代理」「导出与令牌」按代码分三类：`hosts` 走 VM `legacyControls.apply()`
  → legacy iptables DNAT + `DNSServer` 绑隧道地址 53（`docker/legacy.go`、`dns_server.go:39-47`），
  netstack 模式只有 `LocalPorts=[2522]`、无 tun0 承接；`proxy` 是 Mac 侧端口转发
  （`desktop/proxy.go:67-105`）；`expose`/`token` 是外部机器经 Mac 接入隧道
  （`desktop/expose.go`、`desktop/service.go:364-370`），`pong` 只在该路径生效。
  本机配置无 `hosts`/`proxy`/`expose`/`token` 行 → 当前均为空。
- 全局滚动条来自 `.app {height:100vh}` + `.main {overflow:auto}`（旧 `app.css:86,123`）。
- 刷新感来自 `load()` 每 15s 无条件 `render()` → 计数变化触发 `setHTML` 整块替换
  → `.signal`/`.panel` 的 `fadeUp` 每轮重播；另有播报重设、错误 toast 重复。
- 同一 CIDR 的三个消费者：Mac 内核路由（`desktop/net_darwin.go:30`）、
  VM 期望状态 → netstack 放行前缀（`auto_reconciler.go:201-216`）、
  `routedNetworks` 给容器名选地址（`vm_http_server.go:200-213`）。

### 实施进展

- [x] S1 配置页「高级 / 旧功能」折叠区（默认收起）：子网互通、DNS & 代理、
      导出与令牌移入，补方向文案与“仅 tun 可用/当前未配置”说明；后端代码未动。
- [x] S2 固定 App shell：`html/body overflow:hidden`、`.app 100dvh` 网格，
      `.main overflow:hidden`、`.workspace` 固定，`.view`/`.diagnostics` 各自
      `overflow-y:auto` + 细滚动条 + `overscroll-behavior:contain`；窄屏单列由
      `.workspace` 单独滚动，避免嵌套滚动条。
- [x] S3 无感刷新：`normalized()` 去时钟字段后与上一轮比较，无变化就不 render；
      结构签名 `structureKey()` 区分“只改数字”与“要改结构”；`data-live` 键控
      `patchLive()` 只写变化的文字和 sparkline 的 `points`；`fadeUp` 收进一次性
      `.app.is-entering`；`announcer` 与错误 toast 去重；结构重建时保留两栏
      `scrollTop` 与焦点/光标；计数只在变化时采样。
- [x] S4 一致性：`consistency()` 汇总配置/系统路由/VM 生效三态；
      「路由管理」表格加「系统路由」「VM 生效」两列与摘要；诊断栏「目的策略」
      改为摘要 + 差异 + 最近收敛 + 跳转按钮，链路剖面第 3 节点也可点；
      `/api/config` 改为常驻拉取。
- [x] S5 验证：`go vet`、`go test -race`、构建、浏览器实测（见下）。

### 验证

- 无全局垂直滚动条：`innerWidth - documentElement.clientWidth = 0`；
  `html/body` 均 `overflow:hidden`；`.view` 586/802、`.diagnostics` 586/1235
  为各自局部滚动。
- 字体、静态资源、三页签、转义、一致性列与折叠区浏览器实测；控制台 0 错误。
- 无感刷新由 CDP `MutationObserver` 实测：观察 49.6 秒（≥3 次轮询），
  `#signal`/`#view`/`#diagnostics` 三个容器上的变更数为 **0**（无整块重建、
  无动画重播）；全部 36 次变更都是 `data-live` 文本节点、时钟、状态点 class
  与 sparkline 的 `points` 属性。首轮曾因 `/api/status` 用 map 生成路由数组导致
  顺序抖动、每轮结构重建；`structureKey()` 改为排序后的签名后达标。
- 一致性视图：表格 5 列（含「系统路由」「VM 生效」），摘要
  `配置 12 · VM 生效 12 · 系统路由 12/12 正常`；诊断栏 12 个前缀芯片已收敛为
  摘要 + 跳转，剖面第 3 节点与按钮均可跳到路由管理。
- 收尾核对：VM 放行前缀仍为 12 个，`curl http://172.18.0.2:8080/` 200、
  按名字访问返回 `{"service":"springboot-jdk8u202-otel-demo"}`。

### 未完成

- 用户部署 `bash deploy/deploy-desktop.sh --skip-build`，部署后按
  `handoff-dashboard.md` §5.5 验收。
- 旧功能后端代码删除：等用户单独决定。

### 遗留

- 结构签名含容器清单/配置/前缀集合，这些确实变化时仍会重建对应面板（已保留滚动与焦点）。
- `ui.history` 仍在内存，刷新页面归零；速率是相邻采样的瞬时值。
- 验证时第二个 Mac 端实例必须带与线上一致的 12 条 `route`，否则会推空期望状态。

## 第四轮：Mac 端双栈隧道与客户端状态语义（2026-12-10）

### 需求

19:28 Mac 服务重启后隧道不自动恢复：Kiri 的 UDP 代发回退到 `[::1]:2521`，
Mac 只听 IPv4；VM 的单向心跳进不来，Mac 又从 `TmpPeer` 读回旧对端端口继续发包。
用户决定：① Mac 侧同时监听 IPv4/IPv6 回环；② 顺手修 `TmpPeer` 陈旧 `cli`；
③ `client_addr` 语义按建议保留「最后已知地址」，`client_connected` 改为真实活跃会话，
新增 `client_last_seen`。不做 VM 容器临时恢复，由用户重新部署 Mac 端验证自动恢复。

### 实施进展

- [x] `desktop/tunnel_socket.go`：`tunnelSocket` 抽象，回环 `host` 时
      `udp4 127.0.0.1:port` + `udp6 [::1]:port`（v6 失败降级为 v4），
      非回环保持单 socket；两路读 goroutine 汇入一个 channel，保持原有单线程处理；
      `write()` 按对端地址族选 socket，单 socket 部署自动回退。
- [x] `desktop/client_state.go`：`lastActivity`（任意入站数据报）+
      `clientIdle = 15s`，`clientConnected()`/`clientSession()`/`clearClient()`。
- [x] 接线：`main.go` 去掉 `conn`/`TmpPeer` 全局；`service.go` 的监听、读循环、
      TUN→UDP、`sendLegacyControls`、健康检查、诊断日志；`expose.go` 会话写；
      `config.go` 仅在在线时下发 controls；`container_dns.go` 的隧道就绪判定改 `tunnel != nil`。
- [x] `desktop/dashboard.go` 的 `ConnectorStatus` 加 `client_last_seen`，
      `getConnectorStatus` 用 `clientSession()` 填三个字段。
- [x] 单测 `desktop/tunnel_socket_test.go`：双栈绑定同端口、非回环单 socket、
      地址族分发写、fresh/stale/no-client 三态。
- [x] 实测（2530 端口临时实例，配置与线上同 12 条 route）：
      `netstat` 同时出现 `udp6 ::1.2530 *.*` 与 `udp4 127.0.0.1.2530 *.*`；
      启动状态 `connected:false, addr:''`；从 `::1` 发一个 0x00 后
      `connected:true, addr:'[::1]:63710'`；改从 IPv4 发心跳后日志出现
      `Client change from [::1]:63710 to 127.0.0.1:61212`；空闲 17 秒后
      `connected:false` 但 `addr` 与 `client_last_seen` 保留。

### 未完成

- 用户执行 `bash deploy/deploy-desktop.sh --skip-build` 重新部署 Mac 端，
  观察不重启 VM 容器时隧道是否自动恢复（预计 Kiri 代发落在 `::1` 的心跳被
  IPv6 socket 接收后自愈）。
- 验收：Mac 日志 `Client init/change`、`/api/vm/status` 为 true、
  `/api/vm/dataplane/status` 12 个前缀、`172.18.0.2:8080` 与
  `<容器名>.docker:8080` 均 200。

### 遗留

- `/tmp/desktop-docker-connector.peer` 旧文件仍在（root 所有），已不再读写，无害。
- `sessions` 等全局 map 仍无锁。

## 第五轮：容器页名册化（2026-12-10）

### 决定

用户就三点拍板：① 保留 `<table>` 语义并加 `.roster` 修饰；② 状态误判一起修；
③ 名字点击芯片即复制。并确认第四轮的双栈改动部署后**自动恢复成功**：
`netstat` 有 `udp6 ::1.2521` + `udp4 127.0.0.1.2521`，日志
`Client init => [::1]:60456`，`vm_reachable:true`，容器清单恢复到 10 个。

### 依据与根因

- 旧版面：4 个等宽 pill（`views.js` 旧 338-342）+ 5 列宽表，
  `word-break: break-all` 把容器名/IP 从词中折断，每个名字一个「复制」按钮
  共 18 个，行高失控；技能里点名的「均匀网格 + 无排版层次」。
- 状态误判根因：VM 镜像 `58fa388c5c7d02` 建于 16:49（容器内二进制同时间），
  早于本仓库给 `/api/docker/containers` 加 `address` 字段的源码；
  线上响应缺 `address`，Mac `containerState.replace()` 把有地址的行标成
  `not-in-routed-network`，但地址用 `Addresses[0]` 兜底 → 摘要 `可按名字访问 0`
  与 `可解析的名字 17` 并列矛盾、满屏琥珀徽章。
- 修法选在能安全读到数据的一端：前端用 `ui.dataplane.destinations`
  （VM 生效的放行前缀）推导每行状态，兼容新旧镜像，不在 goroutine 里读无锁全局 map。

### 实施进展

- [x] `views.js`：摘要改成不对称「46px 大数 + 定义行 + 口径说明」；
      表格 4 列 `.roster`（`table-layout: fixed`、明确列宽、粘性表头、
      `overflow-wrap:anywhere` 不再断词）；行内主/副两层（容器名 +
      `服务 / 项目`）；状态「符号 + 文字」；名字芯片点击即复制、
      `aria-label`/`title`；搜索栏带「显示 X / 共 Y」与清除按钮；分层空态。
- [x] `app.js` 加 `clear-search`；`core.js` 的 `table()` 支持 class 参数。
- [x] `app.css` 加 `.manifest-*`、`.roster*`、`.name-chip`、空态样式。
- [x] 状态推导 `containerStatus()` + `ipInPrefix()`，用有效前缀而非
      `/api/containers.status`（后者保留为兼容字段，视图不再采用）。
- [x] 验证：Node 渲染真实线上数据（roster 类、18 个芯片、0 个复制按钮、
      9 个「可解析」+ 1 个「host 网络无地址」、无 `break-all`）；
      本地静态预览截图 1600×773；`#view` 滚动 400px 后 `thTop === viewTop`
      证明粘性表头；注入 `<img onerror>` / `<b>` 名字均被 `esc()` 转义；
      `go vet`、`go test -race -count=2`、构建通过；线上按 IP/按名字访问仍 200。

### 未完成

- 用户部署 `bash deploy/deploy-desktop.sh --skip-build` 后看实际页面。
- VM 镜像仍是旧构建；若以后重建镜像，`address` 字段会回来，前端推导结果不变。

### 遗留

- `/api/containers.status` 与前端推导并存，属兼容字段；将来 VM 镜像统一后可简化。

## 第六轮：部署脚本配置同步幂等（2026-12-11）

### 需求

`deploy/deploy-desktop.sh` 每次部署都无条件 `sudo sed -i ''` 改写
`/opt/homebrew/etc/docker-connector.conf` 的三个键；当前值与 `connector.env` 已一致，
属于无效改写。用户问“配置一致是不是就不需要更新”，并确认按方案实施。
不做「二进制哈希相同则整体跳过部署」：脚本语义仍是更新并重启服务。

### 依据

- 旧 `do_sync_config()` 对 addr/port/vm-http-port 各做一次 `sudo grep` + `sudo sed`
  （或追加）；macOS `sed -i ''` 替换文件 → fsnotify `Write`/`Rename` → 2 秒去抖
  `loadConfig` + `reconcileContainerDNS()`（`desktop/service.go:101-130`）。
- `loadConfig` 会逐条 `delRoute`/`addRoute`（12 条）、`noteConfig`、
  `syncDesiredStateAsync` 推 VM（`desktop/config.go:176-220`）；而同步发生在
  `do_stop_service` 之前，等于让旧服务白折腾一轮并多写一次 VM 控制面。
- `--build-only` 也在编译前先做配置同步，属于越界副作用。

### 实施进展

- [x] `do_sync_config()` 改为「先在临时文件算出目标内容，`cmp -s` 相同就跳过」：
      awk 只规范化 `connector.env` 管的三个键（缺失追加、不同替换、重复收敛），
      `route`/`vm-link`/`container-dns` 等行原样保留；读取不用 sudo，只有真正
      写回才 `sudo cp`，并打印 diff 计划；`--dry-run` 只展示不写入。
- [x] `do_sync_config` 调用移到 `--build-only` 提前返回之后，仅实际部署时执行。
- [x] 加 `CONNECTOR_CONF` 覆盖配置路径（测试用）；`show_help()` 改为按注释头
      边界动态输出，避免头部增删行后截断；脚本头补环境变量说明。
- [x] 验证：`bash -n`；隔离测试四个场景（一致 → 跳过且 mtime 不变、缺
      `vm-http-port` → 追加、`port` 值不同 → 替换、`addr` 重复 → 收敛）其余行不变；
      `--dry-run` 差异场景不写文件；`--build-only --dry-run` 无配置同步；
      线上 `/opt/homebrew/etc/docker-connector.conf` 未改动。

### 未完成 / 遗留

- 未做「二进制哈希相同则整体跳过部署」，按用户默认保留更新+重启语义。
- `sudo -n` 在本环境需要密码，真实 `sudo cp` 路径未实机执行；用去掉 main 的
  脚本副本 + 覆盖 `run_cmd` 在临时 conf 上验证了同样的写回逻辑。

## 第七轮：子网互通面板、下拉框与拓扑图（2026-12-11）

### 决定

① 下拉框候选**合并三源 + 来源标签**；② `+/-` 走**方案 A**（按现状如实标注，
不做单向，后端不变）；③ 拓扑图放在**配置页子网互通面板内**；④ 先把当时工作区
的并发改动分析并提交为基线，再实施。

### 取证要点

- 现状语义：`iptables A+B` → `Connect=true` → 网桥网关 `Pairs` 的无向网段对
  （`pairs.go:10-12` 明确 not directed）；`A-B` → `Connect=false`，在
  `reconcileDestinations` 与 tun 期望规则里均被 `continue` 跳过 → **是「断开」不是「单向」**。
  `canonicalPair()` 还会按地址排序丢掉方向，所以真正的单向需要后端改造 + VM 镜像重建，
  且 TCP 单向在网关的 SYN 检验模型下几乎不可用。
- 「VM 已生效的 docker 子网」严格来源当前为空：`/api/vm/docker/subnets` 返回
  `subnets:null`、`/api/config/discover` 返回 `networks:[]`；有值的是
  `destinations`（12 个已生效放行前缀，含非 Docker 网段）和
  `gateway.bridges[].address/destinations`、`gateway.pairs[].from/to/state`。

### 实施进展

- [x] 基线提交：`git commit` 收纳并发的网桥网关后端、gateway 面板、
      `deploy/common.sh`/`deploy-kiri.sh` 与幂等配置同步（提交前 `go vet`、
      `go test -race`、两端构建、JS/bash 语法均通过；记录了一个 flaky 测试）。
- [x] 「子网互通 (iptables)」移出高级折叠区（折叠区只剩 DNS & 代理、导出与令牌）；
      动作列改为 `+ 双向互通` / `− 断开互通` 徽章，面板头写清 netstack/tun 差异。
- [x] `core.js` 抽出 `ipInPrefix`/`canonicalCIDR`/`overlaps` 共用；
      `views.js` 的 `subnetOptions()` 合并 `gateway.bridges`、`discover.networks`、
      `destinations` 与当前规则，按来源优先级去重、标注来源；两个 `<select>`
      带相同/重叠网段禁用，A 变化时清空冲突的 B 并重建视图。
- [x] `topology()` 内联 SVG：节点=规则/网关对涉及的网段（≤8 环形、更多网格），
      `+` 画两向箭头并按 `gateway.pairs` 的方向状态着色，`-` 画虚线无箭头；
      箭头可点击复测（`gateway-reprobe`），图例、`<title>`、`role="img"` 齐全。
- [x] 验证：Node 渲染断言（面板 id、折叠区不含该面板、2 个 select、4 个来源标签、
      4 条方向箭头、1 条断开虚线、4 个复测热区、重叠禁用、`<img>/<b>` 注入被转义）；
      浏览器预览截图 1600×762；`go vet`、`go test -race -count=2`、构建；
      线上 `vm_reachable:true`、容器 IP 200。

### 未完成 / 遗留

- 用户部署后看实际页面；当前线上一条 iptables 规则都没有，拓扑显示空态。
- 方案 B（真单向）未做：需要后端有向网段对、方向化检验/转发、API mode 参数与
  VM 镜像重建，另行决定。
- `docs/2026-12-10/`、`docs/2026-12-11/` 仍是本地记录目录，未提交。

## 第八轮：拓扑小型化、hover 详情与规则编辑票（2026-12-11）

### 决定

用户反馈拓扑太大，决定：① 小节点 + hover 显示详情；② 详情用右侧常驻栏、
节点保留 `01…` 序号；③ `<optgroup>` 分组；④ 添加按钮简化成 `+` 并带提示；
⑤ 中间大 `+` 只作装饰、不提供 `-` 切换（方案 A 不变）；⑥ 面板与下拉框按
`frontend-design` 优化布局与样式。

### 实施进展

- [x] `topology()` 缩到 `viewBox 360×160`、CSS 固定 `height:170px`，节点从
      116×34 矩形改为 `r=8` 小圆点 + `01…` 序号；连线/箭头/热区同步变细；
      与 180px 常驻详情栏并排，整块约 215px；图例压成一行 + 状态色点。
- [x] 节点/边带 `data-detail`/`data-node`/`data-edge`，`app.js` 用
      `mouseover`/`focusin`/`mouseout` 委托只改详情栏 `textContent` 与
      `.dim`/`.is-active` 类，不重建 DOM；节点 `tabindex=0` + `role=button`
      + `aria-label`，`<title>` 兜底；详情含来源、VM 生效、± 规则数、
      各方向检验状态与证据。
- [x] `selectField()` 改 `<optgroup>` 按来源分组，option 只写 CIDR（可选网桥名）；
      `.select-wrap` 自定义箭头与焦点/悬停态；`.pair-form` 编辑票用
      `1fr 28px 1fr 34px` 网格、顶部信号色细线，中间装饰 `+`、右侧方形
      `+` 按钮（title + aria-label），`.pair-meta` 合并候选/来源/禁用说明。
- [x] 面板头部补 `N 条规则 · M 个候选网段`；notice 压成一行 kicker；
      规则表改 `table.pair-table` 固定列宽 + 粘性表头 + `rosterEmpty` 空态；
      窄屏单列堆叠。
- [x] 验证：临时本地预览服务（真实前端模块 + 线上 API 快照 + 注入 3 条规则/
      4 个方向状态）实测截图 1600×773；`topoHeight 215.5`、`svgHeight 170`、
      4 个 optgroup、`+` 按钮 aria-label 正确；hover/focus 出详情且 3 条无关边
      dim、mouseout 复位；静态数据轮询下 MutationObserver 容器变更为 0；
      `go vet`、`go test -race -count=2`、构建通过；线上 `vm_reachable:true`、
      容器 IP 200。

### 未完成 / 遗留

- 用户部署后看实际页面；线上仍无 iptables 规则，拓扑显示空态。
- 方案 B（真单向）仍未做。

## 第九轮：可搜索下拉框与拓扑图布局修复（2026-12-11）

### 决定

① 只允许从列表选；② 搜索匹配 CIDR + 来源 + 网桥名；③ 保留来源分组；
④ 修拓扑显示（用户截图：2 节点退化成一条竖着的绿虚线、画布大片空白）。

### 取证

- 截图对应线上 `iptables 172.18.0.0/16 + 172.19.0.0/16`（1 条规则、2 节点），
  `gateway.pairs` 两方向分别 `dropped` / `untested`。
- 旧 `pos()` 在 n=2 时 `cos` 均为 0 → 两节点 x 相同、上下排列；方向箭头偏移
  仅 ±2 → 绿实线与灰虚线几乎重合。
- `viewBox 360×160` 配 `.topo svg {width:100%;height:170px}` 与默认
  `preserveAspectRatio` → 内容等比居中，宽容器里两侧大片留白。
- 原生 `<select>` 弹出层由系统渲染（截图里蓝色勾选/灰色分组头），CSS 改不了，
  也不支持输入搜索 → 必须换自定义 combobox。

### 实施进展

- [x] S0：`viewBox 400×160`；n=1 居中、n=2 水平（x=70/330）、3–8 环形、
      >8 网格；方向偏移 ±6、markerWidth 5、stroke 1.8；
      `.topo-grid` 左栏 `minmax(0,400px)` + 详情 180px，SVG `height:auto`。
- [x] S1：`selectField()` 改为 `<input role="combobox">` + 自定义
      `<ul role="listbox">`；`subnetOptions()` 导出供 app.js 复用；
      `.combo-list` 用 tokens 美化（信号色顶线、分组 kicker、两列选项、
      260px 最小宽、细滚动条、重叠禁用项）。
- [x] S2：`ui.combo`（open/query/active）不入 `structureKey()`；
      `patchCombo()` 只改弹出层；`comboCandidates()` 按 CIDR/来源/网桥名过滤；
      点击/输入/↑↓/Enter/Esc/Tab/外部点击委托；选中才写 `ui.forms`，
      A 变化时用 `overlaps()` 清冲突的 B。
- [x] 验证：本地预览（真实前端模块 + 线上 API 快照 + 注入 1 规则/2 方向状态）
      实测截图：节点水平 (70,80)/(330,80)、两方向线 y=74/86 分离、拓扑块 147px；
      输入 `172.19` / `br-a1b2` / `网关可达` 过滤正确、分组保留；
      ArrowDown→Enter 选中、B 中 `172.17.0.0/16` 被禁用；
      注入 `<img onerror>` 网桥名被 `esc()` 转义；
      轮询时弹出层保持展开且容器结构变更数 0；控制台 0 错误；
      `go vet`、`go test -race -count=2`、构建通过；线上 `vm_reachable:true`、
      容器 IP 200。

### 遗留

- 弹出层在 `#view` 局部滚动容器内，靠近容器底部时会被裁切（常规下拉行为）。
- 方案 B（真单向）仍未做。

## 第十轮：引入 Cytoscape.js 重做拓扑图（2026-12-11）

### 决定

用户截图反馈：实线箭头与虚线箭头同时存在、节点看不到、hover 后右侧文字把
整个布局挤变形。引入成熟开源图库代替手写 SVG；详情改用浮层 tooltip；
双向边用两条贝塞尔曲线 + 各自状态标签。

### 依据与根因

- 数据侧无问题：线上 `iptables 172.18.0.0/16 + 172.19.0.0/16` 一条规则、
  `gateway.pairs` 两方向 `dropped` / `untested`、`destinations` 9 个前缀。
- 旧 `.topo-detail` 是布局流里的网格列，hover 写入长 `textContent` 后高度变化，
  直接推动整页布局；两条方向边仅靠 ±6 的 viewBox 偏移，视觉上几乎重合；
  手写环形/网格坐标与 `r=8` 的小节点脆弱。
- 选型：Cytoscape.js core（MIT、无外部依赖、内置 `unbundled-bezier` / 边标签 /
  `preset` 布局）。tooltip 参考 Floating UI / Radix / WAI-ARIA APG 的原则：
  portal 到 body、fixed 定位、`role="tooltip"`、无可聚焦内容、Escape 关闭、
  不产生布局位移。未引入 `cytoscape-dagre`、`elk`、`popper` 等额外依赖。

### 依赖与分层

| 项 | 值 |
| --- | --- |
| 依赖 | Cytoscape.js core `3.35.1`（vendored ESM，默认导出） |
| 许可证 | MIT，Copyright (c) 2016-2026 The Cytoscape Consortium |
| 资产 | `desktop/dashboard/vendor/cytoscape.esm.min.mjs` 442194 B；`LICENSE.cytoscape.txt` 1082 B |
| 加载 | 运行时仅从同源 `/static/vendor/` 取；`//go:embed dashboard` 离线内嵌，无 CDN、无 npm 运行时依赖 |

- `views.js` 只产出纯数据 `topologyData()` 与 `topology()` 骨架（canvas +
  `sr-only` 列表 + 图例），不持有图实例。
- `topology.js` 是唯一 import Cytoscape 的模块，持有实例、样式表、`preset` 布局、
  tooltip 与事件，导出 `syncTopology()` / `destroyTopology()`。
- `app.js` 仅在结构性渲染（非轮询）时按 `stable(data)` 签名调用 `syncTopology()`，
  其余页签调用 `destroyTopology()`。

### 实施进展

- [x] 节点 `round-rectangle`、固定 128×34、CIDR 直接作为 `label`；`preset` 布局、
      `fit:true`、禁缩放/拖拽/框选，画布固定 180px。
- [x] 每个 `+` 规则生成两条独立 `unbundled-bezier` 边，各带状态标签
      （`已应答` / `内核转发` / `内核拒绝` / `未检验`）与三角形箭头；
      `−` 用直虚线、无箭头；点击边触发 `gateway-reprobe`。
- [x] tooltip 挂 `document.body`、`position:fixed`、`pointer-events:none`、
      textContent 写入、`aria-describedby`、Escape/滚动/resize 处理；删除旧 SVG
      hover 委托与 `.topo-detail` / `.topo-grid` 样式。
- [x] 浏览器验收发现并修掉 3 个真实缺陷：
      ① `elementsOf()` 漏传节点 `detail`，节点 hover 出空 tooltip；
      ② `control-point-distances` 之前给两个方向分别是 `-34` / `+34`，但该距离
         是相对 source→target 的法向，方向反了会把两条曲线都推到同一侧；
         统一为 `-34` 后两曲线控制点分别落在 y≈64 / y≈134；
      ③ 边没有 `renderedPosition()`，旧 `placeTooltip()` 抛
         `Cannot read properties of undefined (reading 'x')`，浮层停在上一节点位置；
         改为节点用 `renderedPosition()`、边用 `renderedMidpoint()`，并在图元素
         重建前 `hideTooltip()`；同时把已弃用的 `width:'label'` 换成固定宽度，
         消除控制台弃用告警。

### 验证（本地预览：真实前端模块 + 线上 API 快照 + 注入 1 规则/2 方向状态）

- 两条曲线 hit-test 分离：x=223 处 y≈68–80 命中 `a|...`、y≈116–132 命中 `b|...`；
  控制点 y≈64.1 / y≈134.0；边标签 `已应答` / `未检验`。
- 节点与两条边的 tooltip 均为 `role="tooltip"`、父节点 `BODY`、fixed、
  `pointer-events:none`、0 个可聚焦后代；三者 transform 各不相同
  （`371.343px` / `504.105px` / `505.895px`），说明按锚点定位生效；
  Escape 后 `hidden=true`、`display:none`、`aria-describedby` 移除。
- 布局零位移：`#view` 高 574.15625、scrollHeight 1360、canvas 高 180、
  bodyScroll 862，hover 前后完全一致；多轮未变更数据轮询下
  MutationObserver 容器结构变更数为 0。
- 全部 108 条网络请求都在 `127.0.0.1:2545` 同源，无外部 CDN 请求；
  `/static/vendor/cytoscape.esm.min.mjs` 442194 B 正常加载。
- 点击边触发 `POST /api/vm/dataplane/gateway/reprobe`，请求体长度 45
  （`{"from":"172.18.0.0/16","to":"172.19.0.0/16"}`）；mock 预览不实现 POST，
  返回 501 属预期，不是产品缺陷。
- `aria-label` 为 `子网互通拓扑图：01 ...；02 ...。…：已应答；…：未检验`，
  `sr-only` 列表给出等价文本；截图确认节点 CIDR 可见、上下两条曲线带各自
  状态标签、无右侧文字列。
- 控制台除浏览器自动化注入脚本的一条无来源 `getBoundingClientRect` 异常外，
  应用代码 0 错误、0 弃用告警；`js` 语法检查、`go vet`、`go test -race`、
  desktop 构建通过。

### 提交

- `d66e270 feat(dashboard): rework subnet interconnect panel with Cytoscape topology`
  （7 个文件，624 insertions / 29 deletions；按仓库惯例不含 `docs/` 日期记录目录，
  亦未推送远端）。

### 遗留

- 用户需执行 `bash deploy/deploy-desktop.sh --skip-build` 部署后看实际页面。
- 方案 B（真单向）仍未做；`+` 仍表示双向、`−` 表示 netstack 网关下不生效。

> 交接文档见 `handoff-dashboard.md`；本轮实施后的状态以其“当前状态”一节为准。

## 第十一轮：拓扑节点改小圆点 + 右侧子网索引栏（2026-12-11）

### 需求

拓扑图的节点改成小圆点，右侧用小圆点指向具体子网，优化展示。用户确认的两项：

1. **固定索引栏 + 引导线**：图内节点为小圆点，右侧固定宽度索引栏每行一个同色小圆点 +
   序号 + CIDR，低对比度引导线把图内圆点连到对应行。
   （引导线在用户看过效果后被否掉并删除，见下文「反馈修正」；索引栏与 hover 高亮保留。）
2. **圆点表示 VM 放行状态**：已放行用 `--signal` 实心，未生效用 `--text-faint` 空心；
   右侧索引栏同色。边状态色语义不变。

### 取证与约束

- 现状节点 `round-rectangle` 128×34、CIDR 直接作 label（`desktop/dashboard/topology.js:40-49`）；
  `preset` 坐标由 `desktop/dashboard/views.js:59-63` 给出；边样式与状态色在
  `topology.js:50-77`；tooltip 与 `ResizeObserver` 在 `topology.js:80-136,188-190`。
- 骨架是 `.topo` + `#topoCanvas` + `sr-only` 列表 + 图例（`views.js:106-124`），
  画布 180px（`app.css:338`），线上实测 506×180。
- **历史约束**：第八轮就是 `r=8` 小圆点 + 右侧 180px 常驻栏（本文档 474-505 行），
  第十轮因右侧文字列 hover 挤变形而删掉（557-635 行，验收明确「无右侧文字列」）。
  本轮右侧栏必须固定宽高、hover 只切类名不写文字，详情继续用浮层 tooltip。

### 设计规格

以下引导线部分已被「反馈修正」取代，保留作决策过程的历史记录；其余规格仍生效。

- 沿用「仪表化技术海图」深色基调与现有 token（`app.css:23-51`），不引入新字体/依赖，
  不动 vendored Cytoscape 与 `//go:embed` 资产。
- `.topo` 改两列 `minmax(0,1fr) 168px`：左列相对定位含画布与 `svg.topo-leaders`
  （绝对定位、`pointer-events:none`、`aria-hidden`），右列 `.topo-rail` 固定宽高、行 22px、超出滚动。
- 图内节点 `ellipse` 12px、2px 边框，旁 9px 序号；CIDR 标签去掉。边样式、`fit`、
  `minZoom/maxZoom` 不变。
- 引导线用 SVG 覆盖层，不往 Cytoscape 加假节点/假边：起点
  `cy.getElementById(cidr).renderedPosition()`，终点取栏内圆点 `getBoundingClientRect()`
  减画布 rect；在 `reflow()` 与栏滚动时重画；节点 >6 时关闭引导线。
- 数据只在 `topologyData()` 一处补 `effective`/来源/网桥名，节点配色与索引栏共用；
  `topology()` 只产 markup，`topology.js` 自己取栏与覆盖层，`regions.js`/`app.js` 不改。
- 联动：hover 双向高亮、Escape 清理；`esc()` 转义、`aria-label` 与 `sr-only` 等价文本保留。

### 实施进展

- [x] **S1**：`views.js` 的 `topologyData()` 补 `effective`/`source`/`bridge`；`topology()`
      产出 `.topo-host > .topo`（画布 + 索引栏 + `sr-only` + 图例 + `svg.topo-leaders`），
      索引栏 `<li>` 带 `data-cidr` 与 `title`（来源/VM 放行/规则数/方向检验），全部插值走 `esc()`；
      `app.css` 两列 168px、栏行 22px；`topology.js` 节点改 `ellipse` 12px + 9px 序号，
      `node.vm-effective` 用 `--signal`，其余空心 `--text-faint`。
- [x] **S2**：`topology.js` 新增 `railParts()`、`setActive()`、`drawLeaders()`；引导线是
      `.topo` 上的 SVG 覆盖层（`pointer-events:none`、`aria-hidden`），起点
      `renderedPosition()`、终点栏内圆点 rect 相对 `.topo` 的坐标，三次贝塞尔；
      `reflow()`（`ResizeObserver`）、栏 `scroll` 捕获、结构渲染后都会重画；
      节点 >6 或栏堆叠时不画；监听在 `destroy()` 里注销。
- [x] **S3**：hover 图内节点/栏行双向高亮（`.is-active`/`.dim` 类名，不改尺寸与文字）、
      Escape 清理；`aria-label`、`sr-only` 等价文本、右栏 `aria-hidden` 保留。
- [x] **实测发现并修掉一个缺陷**：`container-type: inline-size` 原本放在 `.topo` 自己身上，
      `@container` 里改不了容器自身的 `grid-template-columns`（只有栏高变了、两列没变）。
      改为外层 `.topo-host` 作为容器，`.topo` 成为后代；阈值 500px。

### 验证证据（本地预览：真实前端模块 + 线上 API 快照 + 注入 2 / 7 个节点）

- **两列布局**（1500×900、诊断抽屉收起）：画布 330×180、栏 168×180，
  2 条引导线端点分别落在栏内两个圆点（x=367，y=47/69）；S1 截图确认小圆点、
  `01/02` 序号、两条分离的曲线与状态标签。
- **抽屉展开**（`.panel-grid` 每列 433px）：容器查询生效，`.topo-host` 391px 时上下堆叠，
  画布 369px、栏两列 54px、引导线 0 条 —— 避开了 191px 画布压小边标签的问题。
- **零位移**：hover 栏行前后 `#view` 高 595.109375、`scrollHeight` 1371、
  `bodyScroll` 900、canvas/rail 高 180 完全一致；hover 时对应引导线 `is-active`、
  其余 `dim`，移出与 Escape 均清除。
- **7 节点**：7 行、引导线 0（`MAX_LEADERS`），栏列表 `clientHeight 148 / scrollHeight 154`
  可滚动，`.topo` 无横向溢出；7 秒未变更数据的轮询下 `MutationObserver` 结构变更数 0。
- **480px 窄屏**：单列堆叠、栏 110px 两列、引导线 0，`body.scrollWidth 480 == innerWidth`。
- **控制台/网络**：应用代码 0 错误、0 弃用告警（仅 IDE 注入的 3 条日志）；
  52 个成功请求全部在 `127.0.0.1:2546` 同源，含 vendored Cytoscape；
  9 个 `net::ERR_ABORTED` 是导航时上一页在途请求被取消（requestId 均早于成功批次）。
- `node --check` 两个 JS 模块、`go vet`、`go test -count=1 .`、`go build` 全部通过。
- 未引入新依赖；`prefers-reduced-motion` 段未改，新元素无动画/过渡。

### 反馈修正：去掉节点到标签的引导线（同日，已实施）

用户看了实际效果后反馈「你不用搞小圆点到标签的连线啊，看着太抓马了」，并明确
**hover 高亮保留**。删除的内容：

- `views.js` 的 `<svg class="topo-leaders">` 骨架；`app.css` 的 4 条覆盖层样式与
  `.topo` 上已无用的 `position:relative`。
- `topology.js` 的 `drawLeaders()`、`MAX_LEADERS`、`leaders`/`activeCidr` 状态、
  `setActive()` 里的路径类名切换、`reflow()`/`syncTopology()` 的重画调用、
  栏 `scroll` 监听；`railParts()` 简化为只取索引栏的 `findRail()`。

**保留**：12px 小圆点、右侧 168px 索引栏（序号 + CIDR + VM 放行配色）、两条边曲线与
状态标签、容器查询堆叠、tooltip、hover 双向高亮（只切 `is-active` 类名）、Escape 清理。
节点与子网的对应关系靠 `01/02` 序号和 hover 高亮，不再用连线。

验证（本地预览，2 节点/两列布局）：`svg.topo-leaders` 与 `.topo-leaders path` 均为 0；
hover 栏行仍使对应行 `is-active`、另一行不激活，移出与 Escape 清除；
hover 前后 `#view` 高、`scrollHeight`、`bodyScroll`、canvas/rail 高完全一致；
控制台 0 警告/错误；`node --check`、`go vet`、`go test -count=1 .`、`go build` 通过；
全 dashboard grep 无 `topo-leaders`/`drawLeaders`/`MAX_LEADERS`/`leaders` 残留。

### 未完成 / 遗留

- **需要部署后看实际页面**：资产靠 `//go:embed` 内嵌，须重新构建并部署 desktop 二进制
  （现网守护进程仍是旧内嵌资源）；本轮没有部署，也没有提交。
- 168px 栏宽、12px 圆点、22px 行高经实测可用并定稿；但内置浏览器截图工具拿不到
  滚动后/设备模拟后的画面，**两列布局的完整截图没有拿到**，上述结论来自 DOM 几何测量
  与类名状态，加上一张 S1 单列截图。
- 2 节点时没有重做像素级 hit-test（第十轮 616-617 行的方法）；S1 截图里两条曲线和
  状态标签是分离的，`tap edge[?reprobe]` 代码未改。
- 无引导线后，节点到子网的对应靠序号与 hover 高亮；7 节点时栏滚动仍能显示全部行
  （第十一轮实测 `clientHeight 148 / scrollHeight 154`）。
- 方案 B（真单向）仍未做；`+` 仍表示双向、`−` 表示 netstack 网关下不生效。

