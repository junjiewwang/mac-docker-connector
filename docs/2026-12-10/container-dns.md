# 按容器名访问：Mac 端分域解析（方案与进展）

## 实施进展（2026-12-10，用户已说“开始实施”）

- [x] D1 VM 端：`docker/internal/dockerapi`（unix socket 调 Docker API，只读 `GET /v1.24/containers/json`，
  带缓存，失败时保留上一份好清单）、`GET /api/docker/containers`（每台容器另给 `address`：
  落在期望状态网段里的那个地址，由 VM 端选，Mac 端不碰无锁的 `routes`）、`-docker-socket`。单测全过，
  Kiri 真 daemon 上实测返回 10–11 个容器的名字、Compose 标签、地址。
- [x] D2 Mac 端：`desktop/container_dns.go`——清单同步（10 秒，失败沿用上一份）、名字索引、
  自写的极小 DNS 编解码（UDP+TCP，53 端口，绑隧道本端地址）、`/etc/resolver/<后缀>`（带标记，
  只动自己写的文件）、配置项 `container-dns`、启停与 15 秒重试的调度。`desktop/` 首次有了单测
  （`container_dns_test.go`，带 `-race`），5 个变异体全部被杀。
- [ ] D3 实机：VM 端已带 socket 挂载部署；Mac 端二进制已构建在 `build/docker-connector-desktop`，
  配置里已加 `container-dns docker`，**替换二进制与重启 root 服务需要 sudo，由用户自己部署**。

实施中偏离方案的两处：

- 没有引入 `x/net` 的 DNS 库：`desktop/go.mod` 还是 `go 1.13`，不想为一个编解码改模块和工具链，
  DNS 报文自己写了一个只覆盖本需求的实现。
- 地址不在 Mac 端选：Mac 的 `routes` 是无锁全局 map，新 goroutine 定期遍历它有崩溃风险，
  改由 VM 端按期望状态选好。

实测抓到并修掉的缺陷：

- DNS 回答回显了请求头的附加记录计数（EDNS 的 OPT），回复里却没有附加记录，`dig` 报
  “malformed message packet”。我自己的测试解析器没查这个计数，而且测试里构造的请求头把这个
  计数放错了位置，变异验证才暴露出来。教训：报文格式要用系统自带的解析库（`dig`）验，
  且每个计数字段都要核对。
- `Inventory` 在失败时把上一份好清单清空了（注释说保留）。单测抓到，已修。

- 用户第一次部署 Mac 端后名字仍不解析：53 端口被系统的通配监听占着（见“设计”里端口那条），
  改为默认 53534、`container-dns-port` 可配，并补了单测。`config.go` 原本就没格式化，
  没有顺手重排无关代码。

修复后临时实测（未入库）：Mac 上起非特权端口的解析服务对真实 VM 清单解析，`dig` 读到格式正确的
回复：容器名、Compose 服务名、NXDOMAIN、AAAA/TXT 空应答、TCP；解析出的地址可连到容器 8080。

## 需求

在 Mac 上用带后缀的名字访问容器的**任意端口、任意协议**（不只是 HTTP）：

- `<容器名>.docker`，例如 `springboot-jdk8u202-otel-demo.docker`
- `<服务名>.<项目名>.docker`（Compose 服务名），例如 `sink-http.dynamic-otlp-verify.docker`

用户已定：分域解析（不写 `/etc/hosts`）；名字带后缀；同时支持 Compose 服务名。

## 现状与依据

- docker-connector 目前不解析容器名：VM 端的 DNS 服务（`docker/dns_server.go`）回答的是 Mac
  下发的 `host` 记录，是给 VM 解析 Mac 主机名用的，方向相反（`docker/legacy.go`）。
- Kiri 自带 `http://<容器名>.kiri.local/`，但只到路由器 80/443 能转发的端口；
  非 HTTP 端口和 UDP 按名字不通（实测，见 `netstack-dataplane.md`）。
- Mac 已有分域解析的先例：`/etc/resolver/kiri.local` 指向 `127.0.0.1:53535`（Kiri 写的）。
- 连接器镜像里**没有 docker CLI，也没挂 socket**；现有列网桥的代码靠 `docker network ls`，
  在 Kiri 上拿不到结果（期望状态里全是“未解析到当前 Docker bridge”）。
  但 `/var/run/docker.sock` 可以只读挂进容器，Docker API 的
  `/containers/json` 直接给出容器名、Compose 标签（`com.docker.compose.service`、
  `…project`）和每个网络里的 IP（实测）。
- Mac 端进程以 root 运行（brew 服务经 sudo 启动），能写 `/etc/resolver`、能监听 53 端口。

## 设计

### 1. VM 端：容器清单（`docker/`）

- 新增 `internal/dockerapi`：经 unix socket 调 Docker API（`net/http` + `http.Client` 的
  `DialContext` 拨 unix socket，不依赖 docker CLI）。只读，只需要 `GET /containers/json`。
  抽象成一个很小的接口，单测用 `httptest` 假服务。
- `LinkManager` 旁边加一个容器清单提供者，带短缓存（与 `RefreshCache` 的做法一致），
  输出：名字（去掉前导 `/`）、运行状态、Compose 服务名和项目名、各网络的 IPv4。
- 新增 `GET /api/docker/containers`（service 模式才有 HTTP API），返回 JSON 清单。
  没挂 socket 时返回空清单和原因，不算错误。
- 部署：连接器容器加 `-v /var/run/docker.sock:/var/run/docker.sock:ro`，并保持 `service` 模式。

### 2. Mac 端：解析器（`desktop/`）

- **清单同步**：沿用现有“从 VM 的 HTTP API 取数据”的链路（`discoverDockerSubnets` 那样
  按 `peer:vm-http-port` 访问），定时轮询 `/api/docker/containers`，间隔默认 10 秒，
  失败保留上一份清单（VM 短暂不可达时名字仍可解析）。
- **DNS 服务**：UDP 和 TCP 都监听**非特权端口 53534**（`container-dns-port` 可配），绑在隧道的
  Mac 端地址上（`addr` 配置里对端地址 +1 得到的那个，本机是 `192.168.252.2`）。只回答 `.docker` 下的查询，
  不转发、不递归；其它名字不在它的职责内（`/etc/resolver` 只把 `.docker` 交给它）。
  - A：返回容器 IPv4；AAAA：空应答（NOERROR、无记录）；PTR/其它类型：NOTIMP。
  - 没有这个名字：NXDOMAIN。
  - TTL 取 10 秒，与轮询间隔同量级，容器重建换 IP 后最多旧 10 秒。
  - 绑隧道地址而不是 `127.0.0.1`：不和 Mac 上已有的本地 DNS 抢端口；
    隧道没起来时解析器不启动，`.docker` 查询超时，别的域不受影响。
  - 端口不用 53（实施中实测改掉）：Mac 上系统的解析器在所有地址上通配监听 `*.53`
    （UDP、TCP 都有），root 进程绑 `192.168.252.2:53` 也报 `address already in use`。
    53534 无需特权、UDP/TCP 都可绑（实测），`/etc/resolver` 的 `port` 行指向它，
    与 Kiri 自己的 `kiri.local`（`port 53535`）同一做法。
- **resolver 文件**：`/etc/resolver/docker`，内容
  `nameserver <隧道 Mac 端地址>` 加一行标记注释 `# docker-connector:container-dns`。
  启用时写、停用时删；文件已存在且没有标记时不覆盖，记日志并放弃（不动别人的文件）。
- **开关**：配置项 `container-dns docker`（值就是后缀，默认 `.docker`）；不写这项就不启用、
  不碰 `/etc/resolver`。启用需要隧道存在（`bind` 打开）。
- **名字规则**：
  - `<容器名>.<后缀>`：运行中的容器；多网络时选第一个落在已配置路由网段里的 IPv4，
    都不在就取第一个。`--network host` 的容器没有 IP，不出名字。
  - `<服务名>.<项目名>.<后缀>`：带 Compose 标签的容器；`--scale` 多副本时返回全部 A 记录
    （客户端轮询）。服务名和项目名里若本身带 `.`，按 Docker Compose 的规则照常拼。
  - 名字不区分大小写；只在 `.docker` 下生效，裸容器名不解析。
  - 与 Kiri 的 `<名字>.kiri.local` 互不影响。
- **访问路径不变**：解析出的是容器 IP，数据仍走隧道按 IP 转发。`netstack` 下任意端口可达；
  默认 `tun` 下仍受转发链限制。

### 3. 不在范围

- 裸容器名（无后缀）、把名字写进 `/etc/hosts`。
- VM 内解析容器名（Docker 自己的 DNS 已覆盖同一网络内的情况）。
- `docker-k8s`、`host-k8s` 的 Service 名解析（没有需求依据）。

## 实施顺序（每步可独立验证、可回退）

- S1 VM 端：`internal/dockerapi` + 清单提供者 + `/api/docker/containers`，单测。
- S2 Mac 端：清单同步 + DNS 服务 + resolver 文件管理 + `container-dns` 配置，单测。
- S3 实机：重建镜像并挂 socket；重装 Mac 端并重启服务（需 sudo，由用户执行或授权）；
  按“验证清单”逐项验证；更新 `docker/README.md` 与本文档。

## 验证清单（S3 用）

1. `dscacheutil -q host -a name springboot-jdk8u202-otel-demo.docker` 返回容器 IP。
2. `nc -z springboot-jdk8u202-otel-demo-elasticsearch.docker 9300` 通（非 HTTP 端口）。
3. `curl http://172.18.0.2:8080/` 与 `curl http://springboot-jdk8u202-otel-demo.docker:8080/`
   应答头和响应体一致（证明应答者就是容器，见经验教训第 5 条）。
4. `sink-http.dynamic-otlp-verify.docker` 解析到 `172.19.0.6`。
5. UDP：往 `dcn-test.docker:9000` 发包有回显。
6. 停止一个容器后 10 秒内该名字变成 NXDOMAIN；重新启动后恢复。
7. `dig @<隧道地址> nothing.docker` → NXDOMAIN；`dig @<隧道地址> example.com` → NOTIMP（不转发）。
8. 停掉 Mac 端服务后 `/etc/resolver/docker` 被移除；`ls /etc/resolver` 里 `kiri.local` 不受影响。
9. 默认 `tun` 数据面回归不受影响（解析照常，数据面行为与现状一致）。

## 风险

- Mac 端要重装并重启 root 服务，需要 sudo；docker-connector 二进制在 brew 的 Cellar 里、属 root，
  替换与重启由用户执行：`bash deploy/deploy-desktop.sh`（或 `--skip-build` 用 `build/` 下已有的二进制）。
- 旧配置解析器对不认识的 `container-dns` 行只在重载时打一条 `unknown action` 告警，无副作用；
  新二进制装上后即生效。
- Mac 端已知缺陷（`sessions` 等 map 无锁）在新增定时轮询后更容易暴露，实施时一并评估。
  本次新增代码没有读写那些无锁的 map（这是把选地址放到 VM 端的原因）。
- 没挂 socket 时功能静默为“无名字”，在 `/api/docker/containers` 的返回里有 `ok: false` 和原因。
- 系统级集成（`/etc/resolver/docker` 生效、`dscacheutil` 能解析）尚未在真机上验证，等 Mac 端部署后
  按下面的清单验证。
