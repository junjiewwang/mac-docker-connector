# 页面布局区域化重构（2026-12-11）

## 需求

用户截图指出：三个页签的「数据面信号带」和右侧「诊断栏」一模一样，
希望按设计原则（高内聚低耦合、可扩展、健壮性）重新设计页面布局。

用户已明确「开始实施」。

## 取证（改前的来源）

- `desktop/dashboard/index.html:43-49`：`.signal #signal`、`.view #view`、
  `.diagnostics #diagnostics` 三区固定骨架，只有 `#view` 是 `role="tabpanel"`。
- `desktop/dashboard/app.js:39-45`：结构性渲染时三块一起 `setHTML`；
  `views.signal()` 与 `views.renderDiagnostics()` 是无参函数，直接读全局 `ui`，
  不含 `ui.tab`。
- `desktop/dashboard/app.js:73-97`：`structureKey()` 把 `tab` 与全局数据混在一个键里，
  切页签触发三区整块重建。
- `desktop/dashboard/app.js:22-37`：`preserve()` 只保存 `view` / `diagnostics`
  两个 `scrollTop`。
- `desktop/dashboard/core.js:120-131`：`patchLive()` 用
  `document.querySelectorAll('[data-live]')` 扫全文档。
- `desktop/dashboard/views.js` 593 行同时承担顶栏、诊断栏、3 个页签、拓扑数据、
  表单片段；`views.js:183-229` 用顺序拼接硬编码 5 个诊断面板。
- `desktop/dashboard/app.css:165-166`：`.view` 与 `.diagnostics` 各自
  `counter-reset: section`，两列都从 `01 /` 起始编号。
- `desktop/dashboard/app.css:154`：`.workspace` 为 `2.1fr / .95fr` 双列，右列常驻；
  `app.css:391-397` 在 ≤1180px 把右栏堆到主视图下方。

## 设计

- 保留的资产：`patchLive()` 无感刷新、`setHTML()` 幂等、`preserve()` 焦点/滚动保留、
  `esc()` 转义、`normalized()` 变更门、`prefers-reduced-motion`、aria 语义、
  拓扑 tooltip 与无布局位移约束。
- 新增区域注册表：每个区域声明 `id / key() / render() / scroll / mount()`；
  `render()` 与 `preserve()` 遍历注册表，按各自的 key 决定是否重建。
- `structureKey()` 拆为按区域的三份键；切页签只重建需要的区域。
- 诊断面板改为数据驱动注册表（面板声明 `tabs` / `attention`），
  与折叠抽屉策略组合；抽屉状态不进结构键。
- 模块按职责拆分；`liveValues()` 仍是唯一数据源，但 `patchLive` 按区域限定作用域。
- 统一 `counter-reset` 到 `.workspace`，消除重复编号。

## 最终模块分层

| 模块 | 职责 |
| --- | --- |
| `core.js` | `ui` 状态、`setHTML`/`patchLive`/`esc`/格式化/CIDR helper |
| `model.js` | 派生选择器 `consistency()`、`subnetOptions()`、`liveValues()` 与共享常量 |
| `primitives.js` | 复用 HTML 片段 `panel()`、`flags()`、`flowNode()`、`selectField()` 等 |
| `signal.js` | 全局信号带（应用级，与页签无关） |
| `diagnostics.js` | 诊断面板注册表、页签映射、健康摘要、折叠抽屉状态同步 |
| `views.js` | 三个页签视图 + `topologyData()`/拓扑骨架 |
| `regions.js` | 区域注册表：各自的 key、markup、scroll、mount 生命周期 |
| `app.js` | 编排、actions、combobox、事件委托 |

依赖单向：`app.js → regions.js → (views/signal/diagnostics/model/primitives) → core.js`；
`topology.js` 仍独占 Cytoscape，无循环依赖。

## 实施进展

- [x] S1：新增 `regions.js`，区域声明 `id/key()/render()/scroll/mount()`；
      `render()` 按区域键 diff，`preserve()` 从注册表读取可滚动元素；
      删除 `structureKey()` 与 `ui.structKey`；`patchLive(values, root)` 按区域限定作用域；
      拓扑挂载由 view 区域的 `mount()` 负责，去掉 `ui.tab === 'config'` 的硬编码。
- [x] S2：新增 `diagnostics.js`，5 个面板以数据声明 `tabs / visible / attention / render`；
      页签映射：路由=`目的策略+链路剖面`，配置=`链路剖面+能力状态+网桥网关+已知边界`，
      容器=`目的策略+能力状态+网桥网关`；右侧改为 52px 可折叠 rail，展开 330px，
      健康摘要 `netstack / VM 在线 / 策略已收敛` 常驻；`ui.diagOpen`/`diagUserSet`
      不入任何区域键，折叠状态由 `syncDiagnosticsDrawer()` 无重建同步；
      `aria-expanded`/`aria-controls`、异常数徽标与状态点、异常自动展开；
      `counter-reset` 统一到 `.workspace`，两列编号不再重复。
- [x] S3：`views.js` 从 593 行降到 320 行；派生状态、公共原语、信号带、诊断面板、
      区域注册表分别拆成 ES Modules；清除未使用的 `PAIR_STATE_CLASS` /
      `PAIR_STATE_LABEL` 与过期注释；≤1180px 时诊断区改为全宽可折叠段。
- [x] 修复实测发现的回归：抽屉改变 `.view` 宽度后 Cytoscape 画布会自动 resize，
      但 zoom/pan 不重算导致拓扑偏左；`topology.js` 增加 `ResizeObserver` +
      `reflow()`（`cy.resize()` + 确定性 `preset` fit），`destroy()` 断开观察。
- [x] 全量回归：JS 语法、`go vet`（两模块）、`go test -race`（两模块）、构建、浏览器验收。

## 验证证据（本地预览：真实前端模块 + 现网 API 快照 + 注入 1 条 iptables 规则）

- 三个页签诊断面板集合各不相同（见上），信号带保持 5 格应用级信息；
  折叠 rail 52px 时 `#view` 宽 1474px，展开后 330px；拓扑图只在配置页挂载。
- 抽屉关闭/展开后 cytoscape 画布宽 658→519，节点中心与容器中心偏差 0.25px，
  zoom 1.5703→1.2148，确定性重排生效；console 0 错误、0 警告。
- 面板编号：视图 `01/02`，诊断 `03/04`（同一 `counter-reset` 连续编号），不再重复。
- 43.7 秒内约 3 轮未变更数据轮询，`signal`/`view`/`diagnostics` 三区
  MutationObserver 结构变更数均为 0，抽屉展开状态与 `aria-expanded` 保持。
- 注入网关异常后：配置页 `data-attention=true`、异常数 1、状态点为 caution 色、
  自动展开且 `aria-expanded=true`；路由页因网关面板不属于该页签而不误报。
- tooltip 仍为 `role=tooltip`、挂 body、fixed、0 可聚焦后代、`aria-describedby`，
  Escape 关闭；canvas 高 180px 不变。
- ≤1180px：`workspace` 单列 727px，诊断区宽 100% 且位于视图下方、`overflow:visible`。
- `go vet`、`go -C desktop test -race -count=1`、构建通过；
  构建产物内已含 `REGIONS` / `liveValues` / `syncDiagnosticsDrawer` / 内嵌 Cytoscape。

## 未完成 / 遗留

- 用户需部署后看实际页面：`bash deploy/deploy-desktop.sh --skip-build`。
- 诊断抽屉状态只在当前页面生命周期内保留，刷新后由异常条件重新决定（有意如此）。
- 新增 5 个同源 ES Module 请求；`//go:embed` 内嵌，无外部依赖。
- `liveValues()` 仍是唯一数据源（DRY），未拆成多份；`patchLive` 已按区域限定扫描范围。
