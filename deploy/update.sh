#!/usr/bin/env bash
# GridBot 升级脚本（在 VPS 上运行）。
#
# 流程：拉取指定分支/标签 → 静态检查与测试 → 编译到临时文件 → 备份数据库 → 优雅停止服务
#       → 替换二进制（保留上一版）→ 启动 → 健康检查 → 失败则自动回滚到上一版。
#
# 用法：
#   sudo bash <源码目录>/deploy/update.sh            # 升级到 main 的最新提交
#   sudo bash <源码目录>/deploy/update.sh v1.2.0     # 升级到某个标签（或分支名）
#   （源码目录：按部署指南是 /opt/gridbot/src；如果直接 clone 在 /opt/gridbot 则是 /opt/gridbot）
#   SKIP_TESTS=1 sudo -E bash .../update.sh                # 跳过测试（不推荐）
#
# 可用环境变量覆盖：APP_DIR（默认 /opt/gridbot）、SRC_DIR（默认自动探测：有 $APP_DIR/src/.git 用它，否则用 $APP_DIR）、
#                   SVC（默认 gridbot）、RUN_USER（默认 gridbot）、GO_BIN（默认 /usr/local/go/bin）、
#                   GOPROXY（默认 https://goproxy.cn,direct）、HEALTH_WAIT_SEC（健康检查最长等待秒数，默认 90）
set -euo pipefail

APP_DIR="${APP_DIR:-/opt/gridbot}"
if [ -z "${SRC_DIR:-}" ]; then
  if [ -d "$APP_DIR/src/.git" ]; then SRC_DIR="$APP_DIR/src"; else SRC_DIR="$APP_DIR"; fi
fi
SVC="${SVC:-gridbot}"
RUN_USER="${RUN_USER:-gridbot}"
GO_BIN="${GO_BIN:-/usr/local/go/bin}"
GOPROXY_VAL="${GOPROXY:-https://goproxy.cn,direct}"
TARGET="${1:-main}"
CONFIG="$APP_DIR/config.json"

say() { printf '\n\033[1;33m== %s\033[0m\n' "$*"; }
die() { printf '\n\033[1;31m错误：%s\033[0m\n' "$*" >&2; exit 1; }

as_run_user() { sudo -u "$RUN_USER" env PATH="$PATH:$GO_BIN" GOPROXY="$GOPROXY_VAL" bash -c "$*"; }

[ -d "$SRC_DIR/.git" ] || die "找不到源码目录 $SRC_DIR（请先按部署指南 git clone）"
[ -x "$GO_BIN/go" ] || die "找不到 Go：$GO_BIN/go"

# 磁盘空间预检：备份数据库要再占一份数据库大小，编译还要缓存。空间不够时现在就中止（服务还没动），
# 总比备份写到一半磁盘满、或者运行中的机器人因为写不进数据库而丢状态要好。
if [ -f "$APP_DIR/gridbot.db" ]; then
  db_kb=$(( $(stat -c %s "$APP_DIR/gridbot.db") / 1024 ))
  need_kb=$(( db_kb * 2 + 307200 ))                       # 数据库大小 ×2（备份+余量）再加 300MB
  avail_kb=$(df -Pk "$APP_DIR" | awk 'NR==2{print $4}')
  if [ "$avail_kb" -lt "$need_kb" ]; then
    die "磁盘剩余空间不足：可用 $((avail_kb/1024))MB，升级至少需要 $((need_kb/1024))MB（数据库 $((db_kb/1024))MB）。请先清理 $APP_DIR/backup、go 缓存或日志后再升级（服务未受影响）。"
  fi
fi

say "当前版本"
as_run_user "cd '$SRC_DIR' && git log -1 --format='%h %s (%cd)' --date=short"
OLD_COMMIT="$(as_run_user "cd '$SRC_DIR' && git rev-parse --short HEAD")"

say "拉取 $TARGET"
as_run_user "cd '$SRC_DIR' && git fetch --tags origin"
if as_run_user "cd '$SRC_DIR' && git rev-parse --verify --quiet 'origin/$TARGET' >/dev/null"; then
  as_run_user "cd '$SRC_DIR' && git checkout '$TARGET' && git merge --ff-only 'origin/$TARGET'"
else
  as_run_user "cd '$SRC_DIR' && git checkout --detach '$TARGET'"
fi
as_run_user "cd '$SRC_DIR' && git log -1 --format='%h %s (%cd)' --date=short"
NEW_COMMIT="$(as_run_user "cd '$SRC_DIR' && git rev-parse --short HEAD")"

if [ -z "${SKIP_TESTS:-}" ]; then
  say "静态检查与测试（失败会中止升级，不影响正在运行的服务）"
  # -p 1：测试包逐个运行。小 VPS 上多个包同时跑会互相抢 CPU 和磁盘，带固定等待时限的测试会随机超时（不是代码错误）
  as_run_user "cd '$SRC_DIR' && go vet ./... && go test -count=1 -p 1 ./..."
fi

say "编译到临时文件"
as_run_user "cd '$SRC_DIR' && go build -o '$APP_DIR/gridbot.new' . && go build -o '$APP_DIR/feedcheck' ./cmd/feedcheck && go build -o '$APP_DIR/replay' ./cmd/replay"

was_active=0
if systemctl is-active --quiet "$SVC"; then was_active=1; fi
ensure_service_running() {
  if [ "$was_active" = 1 ] && ! systemctl is-active --quiet "$SVC"; then
    systemctl start "$SVC" || true
  fi
}
trap ensure_service_running EXIT

say "停止服务（保存机器人状态并 checkpoint SQLite WAL）"
systemctl stop "$SVC"

if [ -f "$APP_DIR/gridbot.db" ]; then
  say "备份数据库（服务已停止，含 API Key 明文；只保留最近 1 份）"
  as_run_user "mkdir -p '$APP_DIR/backup' && cp -p '$APP_DIR/gridbot.db' '$APP_DIR/backup/gridbot.db.$(date +%Y%m%d-%H%M%S)' && ls -1t '$APP_DIR'/backup/gridbot.db.* | tail -n +2 | xargs -r rm -f"
fi

[ -f "$APP_DIR/gridbot" ] && as_run_user "cp -p '$APP_DIR/gridbot' '$APP_DIR/gridbot.prev'"
as_run_user "mv '$APP_DIR/gridbot.new' '$APP_DIR/gridbot'"

say "启动服务"
systemctl start "$SVC"

LISTEN="$(grep -o '"listen_addr"[^,}]*' "$CONFIG" 2>/dev/null | sed 's/.*: *"\(.*\)"/\1/' || true)"
LISTEN="${LISTEN:-127.0.0.1:3000}"
# 配置里可能写成 ":8899" 或 "0.0.0.0:8899"，curl 需要具体主机名
case "$LISTEN" in
  :*) LISTEN="127.0.0.1$LISTEN" ;;
  0.0.0.0:*) LISTEN="127.0.0.1:${LISTEN#0.0.0.0:}" ;;
esac
# 启动时要先恢复网格、连接交易所，之后才开始监听端口，慢盘/慢网络下可能超过 20 秒，所以默认等 90 秒
HEALTH_WAIT_SEC="${HEALTH_WAIT_SEC:-90}"
ok=""
code=""
for _ in $(seq 1 "$HEALTH_WAIT_SEC"); do
  sleep 1
  if systemctl is-active --quiet "$SVC"; then
    code="$(curl -s -o /dev/null -w '%{http_code}' "http://$LISTEN/" || true)"
    case "$code" in 200|301|302|303|401) ok=1; break ;; esac
  fi
done

if [ -z "$ok" ]; then
  printf '\n\033[1;31m健康检查失败（等待 %s 秒，检查地址 http://%s/，最后返回码 %s），回滚到上一版 %s\033[0m\n' "$HEALTH_WAIT_SEC" "$LISTEN" "${code:-无}" "$OLD_COMMIT" >&2
  journalctl -u "$SVC" -n 30 --no-pager || true
  systemctl stop "$SVC" || true
  if [ -f "$APP_DIR/gridbot.prev" ]; then
    as_run_user "cp -p '$APP_DIR/gridbot.prev' '$APP_DIR/gridbot'"
    systemctl start "$SVC" || true
  fi
  die "升级失败，已尝试回滚。源码目录停在 $NEW_COMMIT，如需回退源码：cd $SRC_DIR && git checkout $OLD_COMMIT"
fi

# Go 构建缓存可再生成，不在每次更新后长期占磁盘。
as_run_user "cd '$SRC_DIR' && go clean -cache" || echo "警告：清理 Go 编译缓存失败，部署仍已成功。"

say "升级成功：$OLD_COMMIT → $NEW_COMMIT"
journalctl -u "$SVC" -n 15 --no-pager || true
echo
echo "回滚方法（如需）：sudo systemctl stop $SVC && sudo -u $RUN_USER cp -p $APP_DIR/gridbot.prev $APP_DIR/gridbot && sudo systemctl start $SVC"
echo "数据库是向后兼容的（只新增表），旧版二进制可以直接读取升级后的数据库。"
