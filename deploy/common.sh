#!/bin/bash
# ============================================================
# Docker Connector 部署脚本的公共部分
# ============================================================
# 各部署脚本 source 这个文件。只放颜色和日志函数，以及
# run_cmd：DRY_RUN 为 true 时只打印命令，否则打印并执行。
# DRY_RUN 由调用脚本自己定义（默认 false）。
#
# 本文件不单独执行。
# ============================================================

# 防止重复引入
[[ -n "${_DEPLOY_COMMON_LOADED:-}" ]] && return
_DEPLOY_COMMON_LOADED=1

# 颜色输出
RED='\033[0;31m'
GREEN='\033[0;32m'
YELLOW='\033[0;33m'
BLUE='\033[0;34m'
CYAN='\033[0;36m'
NC='\033[0m' # No Color

log_info()  { echo -e "${GREEN}[INFO]${NC}  $*"; }
log_warn()  { echo -e "${YELLOW}[WARN]${NC}  $*"; }
log_error() { echo -e "${RED}[ERROR]${NC} $*"; }
log_step()  { echo -e "${BLUE}[STEP]${NC}  $*"; }
log_cmd()   { echo -e "${CYAN}  \$ $*${NC}"; }

# 执行或模拟命令：模拟时只打印，执行时打印后原样运行，
# 命令的退出码原样返回（set -e 的行为不变）
run_cmd() {
    log_cmd "$@"
    if [ "${DRY_RUN:-false}" != true ]; then
        "$@"
    fi
}
