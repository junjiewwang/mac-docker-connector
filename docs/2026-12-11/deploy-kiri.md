# Kiri 上快速部署 docker-connector 容器的脚本：需求与实施记录

> 2026-12-11。用户要求分析并（随后说“开始实施”）在 `deploy/` 下做一个把连接器容器快速部署到 Kiri 的脚本，
> 同时：`docker/` 加 `.dockerignore`、升级基础镜像、把三个部署脚本的公共函数抽出来。**改动未提交。**

## 需求

1. `deploy/deploy-kiri.sh`：在 Mac 上一条命令构建镜像并替换 Kiri 上的 `desktop-connector` 容器。
2. `docker/.dockerignore`：构建上下文里不带无关文件（目录里有一个未被跟踪的 macOS 二进制、测试文件）。
3. 基础镜像从 `alpine:3.10` 升级。
4. 公共函数（颜色、日志、`--dry-run` 的 `run_cmd`）抽到 `deploy/common.sh`，三个脚本共用。

## 设计

- Kiri 的 Docker 是本机 socket，`docker --context kiri` 直接可用：不需要 ssh/scp，也不装 systemd 服务。
- **构建成功才替换**：先给当前镜像打回滚标签，再构建，构建失败脚本在这里停住（`set -e`）。
- **启动参数不手抄**：从正在运行的容器读出来（命令、网络、挂载、能力、重启策略），没有容器时才用文档里的默认值。
- 健康检查不过就回滚到回滚标签。
- `common.sh` 只放纯函数和颜色变量；`run_cmd` 读调用脚本的 `DRY_RUN`（默认 false）。

## 进展

| 步骤 | 状态 |
| --- | --- |
| `deploy/common.sh`，`deploy-desktop.sh`、`deploy-to-lima.sh` 改用公共函数 | 完成 |
| `deploy/deploy-kiri.sh` | 完成，已实测部署、回滚、状态、日志 |
| `docker/.dockerignore`、基础镜像升到 `alpine:3.22` | 完成，已实测 |
| 语法检查、`--dry-run`、真实部署、回归 | 完成 |

未做：`docker/compose.yaml` 没动（仍是旧的 container 模式写法），Kiri 对 compose 的支持没查过。

## 文件

| 文件 | 内容 |
| --- | --- |
| `deploy/common.sh`（新） | 颜色、`log_*`、`run_cmd`（读调用脚本的 `DRY_RUN`） |
| `deploy/deploy-kiri.sh`（新） | `--skip-build`、`--rollback`、`--reprobe=`、`--context=`、`--status`、`--logs`、`--dry-run` |
| `deploy/deploy-desktop.sh`、`deploy-to-lima.sh` | 删掉各自的公共函数，改为 `source common.sh`；其余逻辑没动 |
| `docker/.dockerignore`（新） | 排除 macOS 二进制、`*_test.go`、`README.md`、`.DS_Store` |
| `docker/Dockerfile` | `alpine:3.10` → `alpine:3.22` |

## 实现要点

- 回滚标签 `desktop-connector:netstack-rollback` 每次部署前指向当前镜像，所以 `--rollback` 回到的是
  “上一次在跑的那个”。
- 启动参数从正在运行的容器读（命令、网络、挂载、能力、重启策略），并在动容器之前读好，替换和回滚都用它；
  没有容器时用 netstack service 模式的默认值。
- **构建失败时脚本停在替换之前**（`set -e`）：上一轮实施里构建失败时验证过，运行中的容器没有被替换。
- 健康检查 15 秒不过就自动回滚。
- `--dry-run` 会打印将要执行的命令（包括替换容器那条），只读的状态查询照常执行。

## 验证结果（2026-12-11，Kiri）

| 场景 | 结果 |
| --- | --- |
| 真实部署 | 构建约 2 秒、健康检查通过，全程约 3 秒 |
| 容器配置 | 启动参数、host 网络、socket 挂载、`--restart always` 与部署前逐项一致 |
| 新基础镜像 | 容器内 `alpine 3.22.8`，`iptables 1.8.11` 在，静态二进制正常运行 |
| `.dockerignore` | 干净构建（`--no-cache`）的构建阶段里没有测试文件和 README；`desktop-connector` 那个文件是 `go build` 的产物，不在排除范围 |
| 回归 | Mac 经隧道访问容器 200；按名字解析正常；Mac 端在约 30 秒内推回期望状态 |
| `--rollback` | 回到上一个镜像（`alpine 3.10.9` 的那个），健康检查通过；再次部署回到新镜像 |
| 自动回滚 | 第一次真实部署时读配置有 bug，新容器没起来，脚本自动回滚到旧镜像并恢复健康（bug 已修，见教训） |
| `--dry-run`、`--status`、`--logs`、未知参数、未知 context | 输出与提示符合预期 |
| 两个现有脚本 | `bash -n` 通过；`--help` 能跑到退出（会经过 `source common.sh`）；`common.sh` 的 `run_cmd` 两种模式、退出码透传、重复引入都单独测过 |

## 未完成 / 遗留问题

1. `deploy-desktop.sh`、`deploy-to-lima.sh` 只做了语法和 `--help` 级别的回归：前者的完整流程要用 sudo、
   后者要 Lima 虚拟机，没有实跑。改动只是把函数定义换成了 `source`，逻辑没动。
2. 构建缓存不随 `.dockerignore` 的出现而失效：加规则之前命中的缓存层里仍带着测试文件。
   不影响镜像内容（最终阶段只拷二进制），源码一变缓存就重建。
3. 脚本不读容器的环境变量（当前部署没有用到）；以后如果用了 `-e`，要加到 `read_config` 里。
4. `docker/compose.yaml` 与现在的部署方式不一致，没有更新。
5. Kiri 上还留着两个旧镜像标签：`desktop-connector:netstack-rollback`（脚本的回滚点，现在是
   `alpine 3.10` 那个镜像）和上一轮手动打的 `desktop-connector:netstack-before-gateway`，不需要时可以删。

## 用法

```bash
bash deploy/deploy-kiri.sh                  # 构建 + 替换（约 3 秒，隧道中断约 10 秒）
bash deploy/deploy-kiri.sh --skip-build     # 只替换
bash deploy/deploy-kiri.sh --reprobe=15s    # 复测间隔
bash deploy/deploy-kiri.sh --status         # 容器、镜像、数据面状态
bash deploy/deploy-kiri.sh --logs
bash deploy/deploy-kiri.sh --rollback
bash deploy/deploy-kiri.sh --dry-run         # 只看命令
```

## 这一轮的教训

- **dry-run 的输出要逐行看**：读容器配置时值带着字面引号（`"desktop-connector"`），dry-run 里已经看得见，
  当时没在意，真实部署时新容器没起来。原因是不加引号的 `$(...)` 不做引号处理。改成按行读取。
- **`$(...)` 捕获 `run_cmd` 的输出会连日志行一起捕获**：需要输出时就别用 `run_cmd` 包一层去捕获。
- **带 `>/dev/null` 的命令在 dry-run 里也看不到**：最该先看的替换命令被静掉了。
- **bash 3.2 + `set -u` 下空数组不能直接展开**（`"${arr[@]}"` 报未定义），用 `${arr[@]+"${arr[@]}"}`。
- **验证排除规则要看对对象**：`/build/desktop-connector` 是构建产物，不是被排除的那个文件；
  命中缓存层的构建也不能用来判断规则是否生效，要用 `--no-cache`。
