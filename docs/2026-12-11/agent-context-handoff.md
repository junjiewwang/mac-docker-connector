# Agent 上下文归档：netstack 数据面、网桥网关、Kiri 部署脚本

> 2026-12-11。这份文件是给下一个接手的 agent 的完整上下文：项目是什么、现在在哪、做过什么、
> 决定了什么、还有什么没解决、怎么动手。细节不在这里重复，每节都指向写了细节的文档。
> 事实都是写入时核对过的（见“现状”的核对时间）。不含任何密钥或口令。

## 先读这三条

1. **用户的工作规则**（最高优先级）：
   - 只有用户明确说出“**开始实施**”才改代码；否则只讨论方案。已两次按这个节奏执行。
   - 实施时要有记录文档（`docs/日期/` 下），记需求、进展、未完成、遗留；做完要更新。不能含敏感信息。
   - 每个断言要有来源；没有来源就说“不知道”。
   - 代码要符合设计原则：先分析现有逻辑再动手，复用而不是新建，消除重复和无用代码。
   - **不要替用户提交代码**。本仓库所有新改动都未提交。
2. **不要在 Mac 上起第二个 docker-connector 实例**，它会改到活 VM 的策略，除非命令行里带着
   Mac 配置里那些 route 行。原因见 `docs/2026-12-10/lessons-learned.md` 13b。
3. **读 `docs/2026-12-10/lessons-learned.md`**：252 行，是这个项目里踩过的坑，分成三组
   （netstack 数据面、探针与网桥网关、部署与流程）。接手后先读它的目录。

## 项目是什么

`mac-docker-connector` 让 macOS 宿主机访问 Docker 容器：Mac 端（`desktop/`，brew 装的 root 服务）
通过一条 UDP 隧道控制 VM 端连接器（`docker/`，容器里跑，叫 `desktop-connector`）。
容器引擎是 **Kiri**（`docker context kiri`，本机 socket，arm64，4 CPU）。

- **数据面**两种：`tun`（内核 TUN 设备转发，默认）和 **`netstack`**（用户态协议栈 gVisor，
  在连接器进程里终结 TCP/UDP/ICMP 再本地拨号，不需要 `NET_ADMIN` 和 `/dev/net/tun`）。
  Kiri 的转发防火墙会丢掉内核转发的跨网段流量，所以要 netstack。背景见 `netstack-dataplane.md`。
- **隧道地址**：Mac 端 `192.168.252.1/24`，VM 端 `192.168.252.1/24` 的另一端；
  Mac 端 dashboard 监听 `127.0.0.1:2521`（与 UDP 隧道同端口）；VM HTTP API 在 netstack 下是
  `127.0.0.1:2522`（容器内），经 `/api/vm/*` 反向代理可从 Mac 访问。
- **控制流**：Mac 读自己的配置 → 生成“期望状态”（路由 + `iptables A+B` 网段对）→ 推给 VM →
  VM 的 reconciler 收敛。**Mac 每 30 秒重推一次**，所以直接改 VM 的期望状态撑不过半分钟。

## 现状（2026-12-11 约 11:00 核对）

| 项 | 状态 |
| --- | --- |
| 分支 / HEAD | `feat/netstack-dataplane`，HEAD `cd116c5`（dashboard 重写 + 双栈隧道），基于 `master` 的 `dccb336` |
| 未提交改动 | 31 项（15 个已跟踪文件被修改 + 16 个新文件/目录），`git status --short` 可见 |
| VM 容器 | `desktop-connector`，镜像 `desktop-connector:netstack`，netstack service 模式，运行正常 |
| VM 数据面 | 期望状态 9 条路由（与 Mac 配置一致）；网关在运行，没有网段对，所以没打开任何网桥 |
| Mac 端 | 装入 brew Cellar 的二进制与 `build/docker-connector-desktop`（12-10 21:39 构建）逐字节相同；dashboard 已在提供“网桥网关”面板的脚本（`/static/views.js` 里有 `gatewayPanel`） |
| Mac 配置 | `/opt/homebrew/etc/docker-connector.conf`：9 条 route，**没有启用的 `iptables` 行**（原有一行是注释） |
| 残留测试资源 | 只有 `dcn-test`（172.17.0.3，HTTP 8000、UDP 9000 回显，python:3.13-alpine）保留着当靶子；其余已清理 |
| Kiri 上的镜像标签 | `desktop-connector:netstack`（在用）、`:netstack-rollback`（脚本的回滚点，`alpine 3.10` 那个）、`:netstack-before-gateway`（昨天手打的） |

`dcn-test` 是上一轮就有的测试靶子，不是这次新起的；`/tmp/testsrv.py` 是它的服务。

## 两轮工作，各一份记录

### 第一轮：网桥网关（2026-12-10）— `docs/2026-12-10/bridge-gateway.md`

**需求**：netstack 下，`iptables A+B` 网段对里的容器可以跨网段互访（TCP/UDP/ICMP），由连接器充当
各网桥的用户态网关。前提是 Kiri 对跨网段流量是**丢弃**，网关只在确认丢弃后才接管。

**用户决定**（照此实施，不要再问）：
1. 策略来源就是 `iptables A+B` 网段对。
2. 目标看到的来源地址是网关地址，可以接受。
3. 复测间隔可配置，默认 60 秒。
4. 在状态接口和 dashboard 上展示网桥网关与每个网段对的判定。
5. 本机连接默认绑到“来源网段的网关地址”。
6. 实施后 VM 侧只需要连接器容器自己。

**实现**（文件清单在记录里）：
- 不抽 `Link` 接口，每个网桥复用一个 `Netstack`，链路是绑在网桥上的原始套接字（`NET_RAW`）。
- 网段对策略是 `dataplane.Pairs`；每对有一个判定状态机 `untested / dropped / forwarded / rejected`：
  首个 SYN 暂扣 60 ms 看内核自己怎么处理，之后每 `-gateway-reprobe`（默认 60s）再测。
- 状态在 `GET /api/dataplane/status` 的 `gateway` 段；复测是 `POST /api/dataplane/gateway/reprobe`。
- dashboard 有“网桥网关”面板和“复测”按钮（代码已上线，**页面没有打开浏览器实测**）。

**实机结果**：TCP/UDP/ICMP 双向通、来源地址正确、64MB 下载 61–145 MB/s、“丢弃”和“转发”两种前提
判定都复现、撤掉网段对后恢复不通。**“拒绝”前提的判定没有在真机端到端跑通**（只有单测）。

### 第二轮：Kiri 部署脚本（2026-12-11）— `docs/2026-12-11/deploy-kiri.md`

`deploy/deploy-kiri.sh`：构建镜像并替换 Kiri 上的容器，约 3 秒。构建失败不替换、健康检查不过自动回滚、
启动参数从正在运行的容器读。公共函数抽到 `deploy/common.sh`；`docker/.dockerignore`；
基础镜像升到 `alpine:3.22`。部署、回滚、回归都实测过。

### 更早的（已被提交，供了解背景）

- `netstack-dataplane.md`：netstack 数据面的需求、验证、当前部署命令。
- `container-dns.md`：Mac 上按 `容器名.docker` 解析的 DNS（端口 53534，`/etc/resolver/docker`）。
- `handoff-dashboard.md`、`dashboard-containers-view.md`：dashboard 的交接与容器视图。

## 怎么动手：命令

```bash
cd <repo-root>

# 测试（在 docker/ 目录；desktop/ 是另一个模块）
cd docker && go test ./... -count=1 && cd ../desktop && go test ./... -count=1
# Linux 容器内（原始套接字的代码只能在 Linux 上测；带不带 NET_RAW 各跑一次）
docker --context kiri run --rm --net host --cap-add NET_RAW -v "$PWD":/src:ro -w /src \
  -e GOPROXY=https://goproxy.cn,direct golang:1.25-alpine go test ./... -count=1

# 部署到 Kiri
bash deploy/deploy-kiri.sh              # 或 --skip-build / --reprobe=15s / --rollback / --status / --logs / --dry-run

# Mac 端（要 sudo，由用户执行）
bash deploy/deploy-desktop.sh --skip-build   # 二进制先 env GOOS=darwin GOARCH=arm64 CGO_ENABLED=0 go build -C desktop -o ../build/docker-connector-desktop .

# 状态
docker --context kiri exec desktop-connector wget -q -O - http://127.0.0.1:2522/api/dataplane/status
curl http://127.0.0.1:2521/api/vm/dataplane/status        # 经 Mac 的反向代理
curl http://127.0.0.1:2521/api/config                      # Mac 的配置
```

临时给 VM 加网段对做验证：用 Mac 自己的接口 `POST/DELETE /api/config/iptables`
`{"subnet_a":"172.17.0.0/16","subnet_b":"172.20.0.0/16"}`，验证完删掉。不要手改用户的配置文件。

## 没解决的问题（按重要性）

1. **并发下个别 TCP 连接慢**：16 路以上并发下载，总有 1 到几路拖到 5–50 秒；全部成功、哈希一致，
   中位数 0.1–0.2 秒。**现有的隧道路径同样有**（16 路最大 13.5 秒，40 路 20.7 秒），同网段直连最慢 1.4 秒。
   已量到：卡住的流每 100 ms 只到 2 个段，容器通告的接收窗口约 151KB（窗口放大因子 10），
   在别的连接开始活动时才恢复。根因没定位，怀疑 gVisor TCP 发送侧。
   下一步：打开 gVisor 的 TCP 统计（重传、cwnd）对照一次卡住前后的值。
   复现方法：靶子 `dcn-target` 起 `testsrv.py`，客户端 16 个并发 `wget http://<靶子>:8000/mid.bin`。
2. **“内核拒绝”前提在真机上没跑通**：客户端表现对（0.9 ms 内失败而不是挂起），网关的判定没翻成
   `rejected`。模拟器发帧的方式几经修改，最后一版网关的 `kernel_errors` 计数仍是 0，原因没再追。
   Kiri 本身是丢弃不是拒绝，这条路径在现网用不上。
3. dashboard 的“网桥网关”面板没在页面上实测。
4. `deploy-desktop.sh`、`deploy-to-lima.sh` 改用公共函数后只做了语法和 `--help` 级别的回归。
5. 只在 Kiri（普通 Linux 网桥 + veth）上验证过，原生 Linux Docker 未测。
6. `docker/compose.yaml` 与现在的部署方式不一致（旧镜像、要 `NET_ADMIN`、container 模式）。
7. IP 分片不支持；50000 字节的 UDP 数据报不通。
8. 没再追的小现象：容器自己 netns 里抓不到帧；veth 上按协议号 `0x0800` 抓不到、`ETH_P_ALL` 才抓得到。

`bridge-gateway.md` 和 `deploy-kiri.md` 的“未完成 / 遗留问题”是权威列表，这里只做了汇总。

## 这次会话里我改动过、但你可能没预料到的

- `docker/internal/dockerapi/dockerapi.go`：TTL 判断 `>` 改成 `>=`，修一个偶发失败。不在两轮需求范围内，
  但不修的话 `go test ./...` 会随机红。
- Mac 的配置文件：验证时通过产品自己的接口加过一条网段对，验证完已删，文件恢复原样
  （文件后来的修改是用户自己 12-11 10:53 做的）。
- 上一轮写的一个测试漏了命令拦截，在 Mac 上触发过一次真实的 `sudo` 提示（卡在密码上，没有执行），
  测试已修。教训：测试里凡是会走到“跑外部命令”的路径，必须先 `captureCommands(t)`。

## 我不知道的事（接手后要自己查，别当已知）

- dashboard 的“网桥网关”面板在浏览器里长什么样没有看过：只知道线上已经在提供这份脚本。
- Kiri 对 docker compose 的支持情况。
- Kiri 的桥接实现为什么让“自己写出的帧不被自己读回”（三个网桥上实测如此，内核原因没查）。
- `desktop-connector` 容器显示“刚重启过”：不是我重启的，应是用户或别的 agent 用了脚本。
- 仓库里 `desktop/` 的全部改动细节（另一 agent 做的，已提交在 `cd116c5`），我只加了面板相关的三个文件改动。

## 文档索引

| 文档 | 内容 |
| --- | --- |
| `docs/2026-12-11/agent-context-handoff.md` | 本文件 |
| `docs/2026-12-10/bridge-gateway.md` | 网桥网关：研究、设计、实施记录、实测、遗留 |
| `docs/2026-12-11/deploy-kiri.md` | Kiri 部署脚本：需求、实现、实测、遗留 |
| `docs/2026-12-10/lessons-learned.md` | 全部教训（13d 是网桥网关实施那一轮） |
| `docs/2026-12-10/netstack-dataplane.md` | netstack 数据面与当前部署命令 |
| `docs/2026-12-10/container-dns.md` | 容器名解析 |
| `docs/2026-12-10/handoff-dashboard.md`、`dashboard-containers-view.md` | dashboard |
| `docker/README.md` | 连接器用法（含网桥网关一节） |
