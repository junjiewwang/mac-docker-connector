# VM 端用户态转发数据面（`-dataplane netstack`）

## 需求

Mac 经 docker-connector 隧道按容器 IP 直达容器时，VM 端现在的做法是内核 `tun0`：
数据包由内核转发，会被引擎的转发防火墙拦下（Kiri 上实测 `forward` 链默认丢弃，
`--internal` 之外的新连接一律不通）。需要在 VM 端提供一种不依赖内核转发的数据面：
用户态协议栈终结 TCP/UDP/ICMP，再由进程自己以本地连接访问容器 IP。本地发出的
包不经过 `forward` 链，任意端口、任意协议可达，且不需要 `NET_ADMIN` 和 `/dev/net/tun`。

约束与决定：

- 范围只做 VM 端 `docker/`；Mac 端 `desktop/` 不改（隧道线上协议不变）。
- 新代码进 `docker/internal/` 子包，现有平铺的 `package main` 文件先不搬迁。
- 默认数据面仍是 `tun`，行为与现在一致；`netstack` 显式启用。
- `go.mod` 从 1.13 升级（gVisor 声明的下限是 1.22.0）。

## 设计

- `internal/tunnel`：隧道线上协议。UDP 数据报分类为心跳（`0x00`）、控制包
  （`0x01` + 3 字节长度头 + 按 MTU 分片）、IP 包；负责控制包重组与心跳保活。
  只依赖 `net.PacketConn`。
- `internal/dataplane`：`Dataplane` 接口，`tun` 实现保持现有行为；`netstack` 实现由
  TCP/UDP 转发（`Dialer` 可注入）、ICMP 中继（`EchoSocket` 可注入）、本机地址转发
  （隧道地址上的 HTTP API）、目的策略（`Policy`，默认拒绝）组成。
- `internal/infra`：命令执行的唯一实现，取代 5 份重复封装。
- 控制面（`AutoReconciler`）加后端接缝：`netstack` 时不写 iptables 和内核路由，
  只把期望状态里的网段交给目的策略。
- `main.go` 只做装配。

## 实施进展

- [x] S1a 记录文档、分支、`go.mod`、`Dockerfile`
- [x] S1b 命令封装收敛
- [x] S1c `internal/tunnel` 与单测
- [x] S2 `internal/dataplane` 与单测
- [x] S3 `main` 装配、`-dataplane`、控制面后端接缝
- [x] S4 实机端到端验证、文档更新（见下）；`docker/README.md` 已补 “Data plane” 一节
- 代码只在本地工作区（分支 `feat/netstack-dataplane`），**未提交**。

## 实机验证（Kiri，arm64，2026-12-10）

三种形态都用 `docker build` 出的镜像跑过，测试容器与临时卷已清理。

| 形态 | 启动 | 结果 |
| --- | --- | --- |
| `-mode service -dataplane netstack`（无 `NET_ADMIN`/`tun`） | 正常 | Mac 经隧道访问 `192.168.252.1:2522` 的 health / `desired-state` / `dataplane/status` 正常；容器 HTTP 200；UDP 有回包；关闭端口约 2–6 ms 内拒绝；ping 容器有应答；20 MB 文件 5 次 50–98 MB/s，哈希一致 |
| `-mode container -dataplane netstack -allow …` | 正常 | 允许的目的地 TCP/UDP/ping 通；未允许的目的地 TCP 超时、UDP 与 ping 无应答；未监听的 2522 端口被拒绝 |
| 默认 `tun`（带 `NET_ADMIN`、`/dev/net/tun`） | 修复后正常 | 无 panic，health 与期望状态接口正常；经 `tun` 访问容器超时（与本文件开头记录的转发链行为一致，非本次引入；未在 master 上重测基线） |

自动化测试：

- macOS：`GOTOOLCHAIN=go1.25.5 go test -race -count=2 ./...` 四个包全过；
  `go vet` 在 darwin、linux/arm64、linux/amd64 干净。
- Linux（Kiri 内 `golang:1.25-alpine` 容器，带与不带 `NET_RAW` 各一次）：四个包全过。
  ICMP 套接字的分支只在 Linux 上走到，所以必须有这一轮。

## 实机发现并已修复的问题

每条都有单测复现，并做过“撤掉修复 → 测试失败 → 恢复”的验证。

1. **启动即退出**（netstack）：`net.ParseCIDR` 返回的是 IPv4 映射地址，由它构造的前缀
   掩码后是 `::/N`，不含对端地址，报 `… must be an IPv4 address in ::ffff:192.168.252.1/24`。
   `tunnelAddresses` 改为 `Unmap()`，`NewNetstack` 对传入前缀做同样防御。
2. **默认 `tun` 在 service 模式崩溃**（回归，严重）：`main.go` 里 `dest` 是 `*Destinations`，
   `tun` 时为 nil；装进 `DestinationSink` 接口后不等于 nil，reconciler 走进用户态分支，
   对 nil 指针调 `SetDestinations`，进程 exit 2。`NewAutoReconciler` 把 nil 的
   `*Destinations` 归一为 nil。
3. **echo 状态误报**（netstack）：ICMP 套接字打开成功时，它的名称被当成“未中继的原因”
   写进日志和 `/api/dataplane/status`。修正后另报 `echo_socket`（`raw` 或 `ping`）。

## 未完成任务

- 切换默认数据面：需先在 Linux 原生 Docker 上验证，并在 Kiri 上日常使用一段时间；
  切换时保留 `-dataplane tun` 回退。
- [x] Mac 端 `client_connected` 残留已修：`client_state.go` 用「任意入站数据报 +
      15 秒新鲜度」判活，新增 `client_last_seen`，`client_addr` 保留最后已知地址供排障；
      不再从 `TmpPeer` 恢复对端。同时 Mac 端隧道改为 IPv4/IPv6 回环双栈监听
      （`desktop/tunnel_socket.go`），解决 Kiri 代发回退到 `::1` 后心跳进不来的问题。
- `sessions` 等 map 无锁并发访问另行处理。
- 是否提交、如何签名提交：等决定。
- 按容器名访问（用户提出，未实施，待定方案）：现状是 docker-connector 只解决“按容器 IP、任意
  端口”的访问，不做名字解析；VM 端的 DNS 服务是给 VM 解析 Mac 主机名用的（`hosts` 配置下发
  `host` 记录），方向相反。Kiri 自带的 `http://<容器名>.kiri.local/`（路由器 80/443）能按名字
  访问容器的 HTTP 服务，但只到容器暴露的端口，非 HTTP 端口和 UDP 不行。
  实测（2026-12-10）：`http://<容器名>.kiri.local/` 200；同一容器 9300（非 HTTP）按名字不通、
  按容器 IP 经隧道通；UDP 按名字无应答、按 IP 有。要“按名字访问任意端口”需要新增 Mac 侧
  名字解析（分域 resolver 或同步 `/etc/hosts`，都要 sudo），属于新需求。

## 遗留问题与已知边界

- 入站 IPv4 分片被丢弃（MTU 固定，出站 MSS 跟随）；IPv6 未实现。
- ICMP：有 `NET_RAW`（Docker 默认能力集包含，实机走的是 `raw`）时用 raw 套接字；
  没有时改用非特权 ping 套接字，它是否可用取决于内核的 `ping_group_range`，
  **未实测**；两者都拿不到时 ping 不通，TCP/UDP 不受影响。
- **重启后偶发约 20–25 秒隧道不可达（未定位）**：netstack 形态 `docker restart` 后
  24 次里 2 次（08:10:59、08:12:20），之后 22 次立即恢复；`tun` 6 次都立即恢复。
  两次窗口内 VM 侧日志没有任何错误，Mac 侧日志显示重启瞬间就登记了新客户端地址，
  没有写入错误；不可达期间 curl 是快速失败而非超时。证据不足以判断在 Kiri 的
  UDP 代发路径还是别处，与 netstack 的因果关系也未确立。
  下次出现时：两端都开 `-debug` 并持续轮询以抓现场。
- 启动后的默认拒绝窗口：目的地要等 Mac 同步期望状态后才放开（秒级，实测未量到稳定值）。
- **`-addr` 必须与 Mac 端隧道网段一致**：默认值仍是上游的 `192.168.251.1/24`，而本机 Mac 端
  是 `192.168.252.0/24`。部署时漏了 `-addr=192.168.252.1/24`，连接器把自己当成 `.251.1`，
  发往 `.252.1` 的包全被当作“别处的目的地”拒绝（`in` 与 `denied` 同步增长、`out` 为 0），
  Mac 侧表现为一直超时。这是一次部署失误，不是代码缺陷；已在 `docker/README.md` 注明。
  排查时可用 `docker exec desktop-connector wget -qO- http://127.0.0.1:2522/api/dataplane/status`
  看计数，不必依赖隧道。

- 在 Kiri 上依赖引擎把 `host.docker.internal` 的 UDP 代发到 Mac 回环
  （Kiri PR libracoder/kiri#1329）。
- 用户态路径比引擎自己的发布端口路径慢一个数量级（原型实测约 75–81 MB/s、
  建连约 3.5 ms）。

## 当前部署（Kiri）

```bash
docker run -d --name desktop-connector --network host --restart always \
  -v /var/run/docker.sock:/var/run/docker.sock:ro \
  desktop-connector:netstack desktop-connector -addr=192.168.252.1/24 -port=2521 \
  -host=198.19.248.254 -mode service -dataplane netstack -docker-socket /var/run/docker.sock
```

`-docker-socket` 与 socket 挂载供按容器名访问的清单接口使用；没有它容器名解析拿不到容器。

镜像是本地 `docker build` 出来的（未推送到任何仓库）。另有一个测试靶子容器
`dcn-test`（`bridge` 网络，`172.17.0.3`，HTTP 8000、UDP 9000 回显），验证完可删。

## 不同网段的容器互通（2026-12-10 分析，未改代码）

- **docker-connector 现有机制**：Mac 配置 `iptables A+B`（`-` 为断开）→ 期望状态里的 `iptables_pairs`
  → VM 端在 filter/FORWARD 里加 `-i 网桥A -s A -o 网桥B -d B -j ACCEPT` 和反向规则
  （`docker/auto_reconciler.go` 约 278–300 行），网桥名取自 `docker network inspect`（`br-<id>`）。
- **在 Kiri 上不通，且有三层原因**：
  1. Mac 配置里那行 `iptables 172.17.0.0+172.18.0.0` 是注释掉的，期望状态里 pairs 为 0。
  2. `netstack` 模式下 reconciler 遇到目的 sink 就直接走 `reconcileDestinations` 返回，
     **pairs 被静默忽略**，`/api/reconcile/status` 里 `last_error` 为空。配置页上的“子网互通”在
     netstack 模式下没有任何效果，也没有任何提示。**这是一个待处理的产品缺口。**
  3. 就算写了规则也未必有用：Kiri 自己用 nftables 管转发，它的 forward 链只放行
     “replies, published ports, the same network”（`kiri/crates/kiri-init/src/linux/firewall.rs` 26–28 行的
     文档注释），并且“任一 drop 的链胜出”；Kiri 的网桥叫 `kiri0/kiri1/kiri2` 而不是 `br-<id>`，
     连接器按 `docker network inspect` 的名字生成的规则对不上。构建那条链的代码没有读，
     这一点只有文档注释与实测（跨网段容器互 ping 超时、能 ping 到对方网关）为据。
- **现在就可行且不需要特权的做法**：把需要互通的容器接到同一个 Docker 网络
  （`docker network connect`，或 Compose 里声明一个共享的 external network）。同网段内 IP 层可达
  （实测），还能用 Docker 自带的 DNS 按服务名互访。
- 未验证：原生 Linux Docker（非 Kiri）上 `iptables A+B` + `tun` 数据面 + `NET_ADMIN` 是否如设计般生效。
- **netstack 模式下怎么做到互通**：可行，见 `bridge-gateway.md`（原始套接字把用户态协议栈接到网桥上；
  探针已端到端验证，未实施）。
