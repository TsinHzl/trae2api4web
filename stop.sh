#!/usr/bin/env bash
# stop.sh — 停止 trae2api-web 服务（SIGTERM 优雅关闭，最多等 10s，超时升级 SIGKILL）
#
# 用法:
#   ./stop.sh
set -euo pipefail
cd "$(dirname "$0")"

PID_FILE=./data/trae2api-web.pid

# is_ours: pid 为正整数、进程存活、且命令行确为本服务。
# 三者同时满足才认账，防止残留 pid 被系统复用后误杀无关进程。
is_ours() {
    local pid=$1 cmd
    [[ "$pid" =~ ^[1-9][0-9]*$ ]] || return 1
    kill -0 "$pid" 2>/dev/null || return 1
    cmd=$(ps -o command= -p "$pid" 2>/dev/null || true)
    [[ "$cmd" == "./trae2api-web" || "$cmd" == "./trae2api-web "* ]]
}

# 优先用 pid 文件；内容非法、进程已死或身份不符时按命令行兜底（覆盖手工启动的实例）
pids=""
candidate=$(cat "$PID_FILE" 2>/dev/null || true)
if is_ours "$candidate"; then
    pids="$candidate"
fi
if [[ -z "$pids" ]]; then
    pids=$(pgrep -f '^\./trae2api-web$' 2>/dev/null || true)
fi

if [[ -z "$pids" ]]; then
    rm -f "$PID_FILE"
    echo "not running"
    exit 0
fi

for pid in $pids; do
    echo "stopping pid $pid ..."
    kill -TERM "$pid" 2>/dev/null || true
done

for _ in $(seq 1 50); do
    alive=""
    for pid in $pids; do
        if kill -0 "$pid" 2>/dev/null; then alive="$pid"; fi
    done
    [[ -z "$alive" ]] && break
    sleep 0.2
done

for pid in $pids; do
    if kill -0 "$pid" 2>/dev/null; then
        echo "warn: pid $pid 未在 10s 内退出，发送 SIGKILL" >&2
        kill -KILL "$pid" 2>/dev/null || true
    fi
done

rm -f "$PID_FILE"
echo "stopped"
