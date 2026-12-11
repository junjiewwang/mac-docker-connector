#!/bin/bash

# ============================================================
# Docker Connector — 部署到 Kiri 的容器
# ============================================================
# 在 macOS 上运行，一条命令把连接器容器部署（或更新）到 Kiri：
#   1. 给当前镜像打一个回滚用的标签
#   2. 用 docker/ 构建镜像（构建失败就停在这里，不动正在运行的容器）
#   3. 按正在运行的容器的配置替换容器（读不到配置时用下面的默认值）
#   4. 等健康检查通过；不通过就回滚
#
# Kiri 的 Docker 是本机的一个 socket（docker context），所以不需要 ssh，
# 也不需要在 VM 里装服务。替换容器期间隧道中断约 10 秒，
# Mac 端会在之后 30 秒内重新推送期望状态。
#
# 前置条件:
#   - docker 命令可用，且有指向 Kiri 的 context（默认叫 kiri）
#
# 用法:
#   bash deploy/deploy-kiri.sh [选项]
#
# 选项:
#   --skip-build        跳过构建，用已有的镜像
#   --rollback          回滚到上一次部署前的镜像
#   --reprobe=DURATION  复测间隔，传给连接器的 -gateway-reprobe（默认 60s）
#   --context=NAME      docker context（默认: kiri）
#   --status            查看容器、健康检查和数据面状态
#   --logs              查看最近 80 行日志
#   --dry-run           仅显示将执行的命令，不实际执行
#   --help              显示帮助
#
# 示例:
#   bash deploy/deploy-kiri.sh                  # 构建 + 替换
#   bash deploy/deploy-kiri.sh --skip-build     # 只替换
#   bash deploy/deploy-kiri.sh --reprobe=15s    # 换一个复测间隔
#   bash deploy/deploy-kiri.sh --rollback       # 回滚
#   bash deploy/deploy-kiri.sh --status
# ============================================================

set -euo pipefail

# 默认配置
CONTEXT="kiri"
NAME="desktop-connector"
IMAGE="desktop-connector:netstack"
ROLLBACK_TAG="desktop-connector:netstack-rollback"
REPROBE=""
SKIP_BUILD=false
DRY_RUN=false
ACTION="deploy"

# 健康检查：VM HTTP API 在 netstack 数据面下监听 127.0.0.1:2522
HEALTH_URL="http://127.0.0.1:2522/api/health"
STATUS_URL="http://127.0.0.1:2522/api/dataplane/status"

# 没有正在运行的容器时，按 netstack service 模式的部署方式启动
# （主机是 198.19.248.254，挂载 daemon 的 socket 以按容器名访问）
DEFAULT_CMD=(desktop-connector -addr=192.168.252.1/24 -port=2521 -host=198.19.248.254 \
    -mode service -dataplane netstack -docker-socket /var/run/docker.sock)
DEFAULT_NETWORK="host"
DEFAULT_BINDS=('/var/run/docker.sock:/var/run/docker.sock:ro')
DEFAULT_CAPS=()
DEFAULT_RESTART="always"

# 项目路径（自动检测）
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
PROJECT_ROOT="$(cd "${SCRIPT_DIR}/.." && pwd)"
DOCKER_DIR="${PROJECT_ROOT}/docker"

# 颜色、日志和 run_cmd（--dry-run 时只打印）是三个部署脚本共用的
source "${SCRIPT_DIR}/common.sh"

# ============================================================
# 解析命令行参数
# ============================================================
parse_args() {
    for arg in "$@"; do
        case "$arg" in
            --skip-build)   SKIP_BUILD=true ;;
            --rollback)     ACTION="rollback" ;;
            --reprobe=*)    REPROBE="${arg#*=}" ;;
            --context=*)    CONTEXT="${arg#*=}" ;;
            --status)       ACTION="status" ;;
            --logs)         ACTION="logs" ;;
            --dry-run)      DRY_RUN=true ;;
            --help|-h)      ACTION="help" ;;
            *)              log_error "未知参数: $arg"; show_help; exit 1 ;;
        esac
    done
    if [ -n "$REPROBE" ]; then
        case "$REPROBE" in
            *s|*m|*h) ;;
            *) log_error "--reprobe 要带时间单位，如 15s、2m"; exit 1 ;;
        esac
    fi
}

# ============================================================
# 显示帮助
# ============================================================
show_help() {
    awk 'NR > 1 { if (NR > 4 && /^# ={10,}$/) exit; print }' "$0"
    exit 0
}

# d 在 Kiri 上执行一条 docker 命令（dry-run 时只打印）
d() {
    run_cmd docker --context "$CONTEXT" "$@"
}

# dq 执行一条会输出一长串的 docker 命令：真实执行时静默，dry-run 时仍然打印出来
dq() {
    if [ "$DRY_RUN" = true ]; then
        d "$@"
    else
        d "$@" >/dev/null
    fi
}

# 只读的查询，dry-run 时也要真的问，否则显示不出当前状态
q() {
    docker --context "$CONTEXT" "$@"
}

# ============================================================
# 环境检查
# ============================================================
check_env() {
    log_step "检查环境..."
    if ! command -v docker &>/dev/null; then
        log_error "未找到 docker 命令"
        exit 1
    fi
    if ! q info --format '{{.ServerVersion}} {{.Architecture}}' >/dev/null 2>&1; then
        log_error "docker context \"${CONTEXT}\" 不可用。现有的 context:"
        docker context ls --format '  {{.Name}}' | sed 's/^ *//'
        exit 1
    fi
    log_info "Kiri ($(q info --format '{{.ServerVersion}} {{.Architecture}}'))，context \"${CONTEXT}\""
}

# ============================================================
# 镜像
# ============================================================
image_exists() {
    q image inspect "$1" --format '{{.Id}}' >/dev/null 2>&1
}

# 当前镜像就是这次部署之后的回滚点：每次部署前都重新打，
# 这样 --rollback 回到的是“上一次能跑的那个”
tag_rollback() {
    if image_exists "$IMAGE"; then
        d tag "$IMAGE" "$ROLLBACK_TAG"
        log_info "回滚点 ${ROLLBACK_TAG} → ${IMAGE} ($(q image inspect "$IMAGE" --format '{{.Id}}' | cut -c8-19))"
    else
        log_warn "${IMAGE} 还不存在（第一次部署没有回滚点）"
    fi
}

do_build() {
    if [ "$SKIP_BUILD" = true ]; then
        if ! image_exists "$IMAGE"; then
            log_error "--skip-build，但 ${IMAGE} 不存在；先不带这个参数跑一次"
            exit 1
        fi
        log_info "跳过构建 (--skip-build)，使用 ${IMAGE} ($(q image inspect "$IMAGE" --format '{{.Id}}' | cut -c8-19))"
        return
    fi
    log_step "构建镜像 ${IMAGE}（构建失败时脚本在这里停住，不动正在运行的容器）"
    d build -q -t "$IMAGE" "$DOCKER_DIR"
    if [ "$DRY_RUN" != true ]; then
        log_info "镜像已构建: ${IMAGE} ($(q image inspect "$IMAGE" --format '{{.Id}}' | cut -c8-19))"
    fi
}

# ============================================================
# 容器：按正在运行的容器的配置启动
# ============================================================
# 一项一行地读：docker 的 list 选项不经过引号处理，值里有引号也是原样
list_of() {
    local line
    while IFS= read -r line; do
        [ -n "$line" ] && printf '%s\n' "$line"
    done < <(q inspect "$NAME" --format "{{range .${1}}}{{println .}}{{end}}")
}

# 读容器的配置（启动参数、网络、挂载、能力、重启策略），没有容器时用默认值。
# 在动容器之前调用一次，替换和回滚都沿用这份配置。
read_config() {
    CMD=("${DEFAULT_CMD[@]}")
    NETWORK="$DEFAULT_NETWORK"
    BINDS=("${DEFAULT_BINDS[@]}")
    CAPS=(${DEFAULT_CAPS[@]+"${DEFAULT_CAPS[@]}"})
    RESTART="$DEFAULT_RESTART"
    if ! q inspect "$NAME" >/dev/null 2>&1; then
        log_info "没有名为 ${NAME} 的容器，按默认配置启动"
        return
    fi
    CMD=()
    BINDS=()
    CAPS=()
    local line
    while IFS= read -r line; do CMD+=("$line"); done < <(list_of Config.Cmd)
    while IFS= read -r line; do BINDS+=("$line"); done < <(list_of HostConfig.Binds)
    while IFS= read -r line; do CAPS+=("$line"); done < <(list_of HostConfig.CapAdd)
    NETWORK="$(q inspect "$NAME" --format '{{.HostConfig.NetworkMode}}')"
    RESTART="$(q inspect "$NAME" --format '{{.HostConfig.RestartPolicy.Name}}')"
    log_info "沿用容器 ${NAME} 的配置: ${CMD[*]}"
}

# --reprobe 给出时替换启动参数里的 -gateway-reprobe，没有就加在末尾
apply_reprobe() {
    if [ -z "$REPROBE" ]; then
        return
    fi
    local i found=-1
    for i in "${!CMD[@]}"; do
        case "${CMD[$i]}" in
            -gateway-reprobe=*) found=$i ;;
        esac
    done
    if [ "$found" -ge 0 ]; then
        CMD[$found]="-gateway-reprobe=${REPROBE}"
    else
        CMD+=("-gateway-reprobe=${REPROBE}")
    fi
}

run_flags() {
    FLAGS=()
    [ -n "$NETWORK" ] && FLAGS+=(--network "$NETWORK")
    local b c
    for b in ${BINDS[@]+"${BINDS[@]}"}; do
        FLAGS+=(-v "$b")
    done
    for c in ${CAPS[@]+"${CAPS[@]}"}; do
        FLAGS+=(--cap-add "$c")
    done
    [ -n "$RESTART" ] && FLAGS+=(--restart "$RESTART")
}

# 用 $IMAGE 启动容器；配置由 read_config 先读好。健康检查不过时返回 1
start_container() {
    apply_reprobe
    run_flags
    dq rm -f "$NAME"
    # 空数组在 bash 3.2 的 set -u 下不能直接展开
    dq run -d --name "$NAME" ${FLAGS[@]+"${FLAGS[@]}"} "$IMAGE" ${CMD[@]+"${CMD[@]}"}
    wait_health
}

wait_health() {
    if [ "$DRY_RUN" = true ]; then
        return 0
    fi
    local i
    for i in 1 2 3 4 5 6 7 8 9 10 11 12 13 14 15; do
        if q exec "$NAME" wget -q -O /dev/null "$HEALTH_URL" >/dev/null 2>&1; then
            log_info "健康检查通过: $(q exec "$NAME" wget -q -O - "$HEALTH_URL" 2>/dev/null | tr -d '\n ')"
            return 0
        fi
        sleep 1
    done
    return 1
}

# ============================================================
# 动作
# ============================================================
do_deploy() {
    read_config
    tag_rollback
    do_build
    log_step "替换容器 ${NAME}（隧道会中断约 10 秒）"
    if start_container; then
        show_hint
    else
        log_error "新容器 15 秒内没有通过健康检查，回滚"
        q logs --tail 20 "$NAME" 2>/dev/null || true
        rollback_container
    fi
}

# 回滚点必须是另一个镜像；回滚后它自己保持不变，可以反复回滚到它
rollback_container() {
    if ! image_exists "$ROLLBACK_TAG"; then
        log_error "没有回滚点 ${ROLLBACK_TAG}，请重新构建部署"
        exit 1
    fi
    local now before
    now="$(q image inspect "$IMAGE" --format '{{.Id}}')"
    before="$(q image inspect "$ROLLBACK_TAG" --format '{{.Id}}')"
    if [ "$now" = "$before" ]; then
        log_warn "回滚点就是当前镜像，没有更早的版本可回滚"
        exit 1
    fi
    read_config
    log_warn "回滚到 ${ROLLBACK_TAG} ($(echo "$before" | cut -c8-19))"
    q tag "$ROLLBACK_TAG" "$IMAGE"
    log_step "替换容器 ${NAME}"
    start_container || { log_error "回滚后的容器也没有通过健康检查"; exit 1; }
    show_hint
}

do_rollback() {
    rollback_container
}

do_status() {
    log_step "容器"
    q ps -a --filter "name=^${NAME}\$" --format 'table {{.Names}}\t{{.Image}}\t{{.Status}}'
    log_step "镜像"
    for tag in "$IMAGE" "$ROLLBACK_TAG"; do
        if image_exists "$tag"; then
            echo "  ${tag}  $(q image inspect "$tag" --format '{{.Id}}' | cut -c8-19)  $(q image inspect "$tag" --format '{{.Created}}' | cut -c1-19)"
        else
            echo "  ${tag}  不存在"
        fi
    done
    if ! q inspect "$NAME" >/dev/null 2>&1; then
        log_warn "容器 ${NAME} 不在"
        return
    fi
    log_step "数据面（期望状态由 Mac 端推送，重启后约 30 秒内到达）"
    q exec "$NAME" wget -q -O - "$STATUS_URL" 2>/dev/null || log_error "健康接口没有响应"
    echo ""
}

do_logs() {
    q logs --tail 80 "$NAME"
}

# ============================================================
# 收尾提示
# ============================================================
show_hint() {
    echo ""
    log_info "部署完成。"
    echo "  查看状态:  bash deploy/deploy-kiri.sh --status"
    echo "  查看日志:  bash deploy/deploy-kiri.sh --logs"
    echo "  回滚:      bash deploy/deploy-kiri.sh --rollback"
    echo ""
    log_info "Mac 端会在约 30 秒内重新推送期望状态；在那之前数据面里还没有路由。"
}

# ============================================================
# 主流程
# ============================================================
main() {
    parse_args "$@"

    echo ""
    echo -e "${GREEN}Docker Connector → Kiri 容器部署工具${NC}"
    echo -e "${GREEN}=====================================${NC}"
    echo ""

    if [ "$DRY_RUN" = true ]; then
        log_warn "DRY-RUN 模式：仅显示将执行的命令，不实际执行（只读的状态查询仍会执行）"
        echo ""
    fi

    case "$ACTION" in
        help)   show_help ;;
        status) check_env; echo ""; do_status ;;
        logs)   check_env; do_logs ;;
        rollback)
            check_env; echo ""
            rollback_container
            ;;
        deploy)
            check_env; echo ""
            do_deploy
            ;;
    esac
}

main "$@"
