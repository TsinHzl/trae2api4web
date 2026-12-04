#!/usr/bin/env bash
# start.sh — 一键启动 trae2api-web 服务（后台常驻，日志落 data/trae2api-web.log）
#
# 用法:
#   ./start.sh        # 已运行则先停止；二进制缺失时自动构建后启动
#   ./start.sh -f     # 强制重新构建后启动
#
# 前置: 仓库根目录需有 .env，内含 TW2A_ADMIN_PASSWORD（.env 已被 .gitignore 忽略）
set -euo pipefail
cd "$(dirname "$0")"

BIN=./trae2api-web
PID_FILE=./data/trae2api-web.pid
LOG_FILE=./data/trae2api-web.log
ENV_FILE=./.env

# 已成功解析的键名（只记键，不记值），用于凭据缺失时的诊断提示。
PARSED_KEYS=()

# load_env: 逐行字面量读取 KEY=VALUE，仅导出 TW2A_*；不做变量展开或命令替换。
# 兼容：UTF-8 BOM、CRLF、export 前缀、等号/值周围空格、成对引号、未加引号值的行内注释。
load_env() {
    local line key value first=1
    while IFS= read -r line || [[ -n "$line" ]]; do
        line="${line%$'\r'}"
        if [[ $first -eq 1 ]]; then
            line="${line#$'\xEF\xBB\xBF'}"   # 剥离 Windows 编辑器带入的 BOM
            first=0
        fi
        [[ "$line" =~ ^[[:space:]]*# ]] && continue
        [[ "$line" != *=* ]] && continue
        key="${line%%=*}"
        value="${line#*=}"
        # 键：去两侧空白，兼容可选的 export 前缀
        key="${key#"${key%%[![:space:]]*}"}"
        key="${key%"${key##*[![:space:]]}"}"
        if [[ "$key" == export[[:space:]]* ]]; then
            key="${key#export}"
            key="${key#"${key%%[![:space:]]*}"}"
        fi
        [[ "$key" == TW2A_* ]] || continue
        [[ "$key" =~ ^[A-Za-z_][A-Za-z0-9_]*$ ]] || continue
        # 值：先去两侧空白；成对引号只剥外层，值内空白保留
        value="${value#"${value%%[![:space:]]*}"}"
        value="${value%"${value##*[![:space:]]}"}"
        if [[ "$value" == \"*\" && "$value" == *\" ]] || [[ "$value" == \'*\' && "$value" == *\' ]]; then
            value="${value:1:${#value}-2}"
        else
            # 未加引号的值支持行内注释：KEY=value # note
            value="${value%%[[:space:]]#*}"
            value="${value%"${value##*[![:space:]]}"}"
        fi
        export "$key=$value"
        PARSED_KEYS+=("$key")
    done <"$ENV_FILE"
}

# missing_env_error: 凭据缺失时列出已解析到的键名，便于定位 .env 的实际内容。
missing_env_error() {
    echo "error: $ENV_FILE 未设置 $1" >&2
    if [[ ${#PARSED_KEYS[@]} -eq 0 ]]; then
        echo "       未解析到任何 TW2A_* 键，请检查行格式（支持 KEY=VALUE 或 export KEY=VALUE）" >&2
    else
        echo "       已解析到的键: ${PARSED_KEYS[*]}" >&2
        if [[ " ${PARSED_KEYS[*]} " == *" TW2A_API_KEY "* ]]; then
            echo "       检测到已废弃的 TW2A_API_KEY；请改为 TW2A_ADMIN_PASSWORD" >&2
        fi
    fi
    exit 1
}

# 密钥只从 .env 读；缺失直接退出，不使用任何内置默认值。
# 校验必须先于停止旧实例，避免配置错误导致服务被停掉且不再启动。
if [[ ! -f "$ENV_FILE" ]]; then
    echo "error: 未找到 $ENV_FILE，请创建并写入: TW2A_ADMIN_PASSWORD=<密码>" >&2
    exit 1
fi
load_env
if [[ -z "${TW2A_ADMIN_PASSWORD:-}" ]]; then
    missing_env_error TW2A_ADMIN_PASSWORD
fi

# running_pid: 优先读 pid 文件，其次按命令行兜底（覆盖手工启动的实例）；未运行输出空
running_pid() {
    local pid
    pid=$(cat "$PID_FILE" 2>/dev/null || true)
    if [[ -n "$pid" ]] && kill -0 "$pid" 2>/dev/null; then
        echo "$pid"
        return
    fi
    pgrep -f '^\./trae2api-web$' 2>/dev/null | head -n 1 || true
}

pid=$(running_pid || true)
if [[ -n "$pid" ]]; then
    echo "already running (pid $pid) — 先停止再重启" >&2
    ./stop.sh
fi

# 每次都强制重新构建：`//go:embed` 会把 admin.html 打进二进制，只有重建才能带上最新的
# 后端代码与 Web 前端代码（否则旧二进制会一直服务旧页面）。
if [[ ! -x "$BIN" ]]; then
    echo "note: 未找到可执行文件，首次构建。"
fi
echo "build $BIN ..."
CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o "$BIN" ./cmd/server

mkdir -p "$(dirname "$PID_FILE")"
nohup "$BIN" >"$LOG_FILE" 2>&1 &
pid=$!
echo "$pid" >"$PID_FILE"

# 健康检查：等待 /healthz 就绪（最多 10s）；进程提前退出则打印日志尾部
PORT="${TW2A_LISTEN:-:7864}"
PORT="${PORT##*:}"
for _ in $(seq 1 50); do
    if ! kill -0 "$pid" 2>/dev/null; then
        echo "error: 进程启动即退出，$LOG_FILE 尾部:" >&2
        tail -n 20 "$LOG_FILE" >&2
        rm -f "$PID_FILE"
        exit 1
    fi
    if curl -fsS -m 1 -o /dev/null "http://127.0.0.1:$PORT/healthz" 2>/dev/null; then
        # 启动成功后自动打开 admin 页面；无 GUI 环境（如 SSH）下静默忽略失败
        ADMIN_URL="http://127.0.0.1:$PORT/admin"
        echo "started (pid $pid) — http://127.0.0.1:$PORT"
        echo "web ui: $ADMIN_URL"
        if command -v open >/dev/null 2>&1; then
            open "$ADMIN_URL" >/dev/null 2>&1 || true
        elif command -v xdg-open >/dev/null 2>&1; then
            xdg-open "$ADMIN_URL" >/dev/null 2>&1 || true
        fi
        exit 0
    fi
    sleep 0.2
done

echo "error: 已启动 (pid $pid)，但 /healthz 未在 10s 内就绪，请查看 $LOG_FILE" >&2
exit 1
