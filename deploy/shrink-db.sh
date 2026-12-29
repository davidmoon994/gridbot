#!/usr/bin/env bash
# GridBot 数据库一次性瘦身（在 VPS 上运行）。
#
# 背景：旧版本里，旧策略每个周期（2 秒）都写一行盈亏快照，每次风控拒绝都写一行事件，
# 一个机器人一天能多出 40MB+，磁盘被撑满、写盘越来越慢。代码已经改成限流，
# 这个脚本清理已经堆积的历史数据（具体做什么见同目录的 shrink-db.sql）。
#
# 做什么：停服务 → 逐个数据库瘦身（主库 + bots/*.db）→ 完整性检查 → 重新启动服务。
# 不管成功还是中途出错，只要运行前服务是启动的，退出时都会把它重新启动。
#
# 用法：sudo bash /opt/gridbot/deploy/shrink-db.sh
# 可用环境变量覆盖：APP_DIR（默认 /opt/gridbot）、SVC（默认 gridbot）、RUN_USER（默认 gridbot）
set -euo pipefail

APP_DIR="${APP_DIR:-/opt/gridbot}"
SVC="${SVC:-gridbot}"
RUN_USER="${RUN_USER:-gridbot}"
HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
SQL="$HERE/shrink-db.sql"

say() { printf '\n\033[1;33m== %s\033[0m\n' "$*"; }
die() { printf '\n\033[1;31m错误：%s\033[0m\n' "$*" >&2; exit 1; }

[ "$(id -u)" -eq 0 ] || die "请用 sudo 运行"
command -v sqlite3 >/dev/null 2>&1 || die "需要 sqlite3：sudo apt install -y sqlite3"
[ -f "$SQL" ] || die "找不到 $SQL"

DBS=()
for f in "$APP_DIR/gridbot.db" "$APP_DIR"/bots/*.db; do [ -f "$f" ] && DBS+=("$f"); done
[ "${#DBS[@]}" -gt 0 ] || die "在 $APP_DIR 下找不到任何数据库"

fsize() { stat -c %s "$1"; }
show() {
  df -h "$APP_DIR" | tail -1
  for db in "${DBS[@]}"; do printf '  %6s MB  %s\n' "$(( $(fsize "$db") / 1048576 ))" "$db"; done
}

say "瘦身前"
show

was_active=0
if systemctl is-active --quiet "$SVC"; then was_active=1; fi
say "停止服务 $SVC"
systemctl stop "$SVC"
# 无论后面成功还是出错，都把服务拉起来，不能让机器人一直停着
trap 'if [ "$was_active" = 1 ]; then systemctl start "$SVC" || true; fi' EXIT

for db in "${DBS[@]}"; do
  say "处理 $db"
  size="$(fsize "$db")"
  avail=$(( $(df -Pk "$APP_DIR" | awk 'NR==2{print $4}') * 1024 ))
  need=$(( size + size / 5 + 52428800 ))   # VACUUM 要临时多占一份库的大小，再留 20% 和 50MB 余量
  if [ "$avail" -lt "$need" ]; then
    echo "  跳过：磁盘剩余 $(( avail / 1048576 ))MB，不够做 VACUUM（需要约 $(( need / 1048576 ))MB）。先腾出空间再运行本脚本。"
    continue
  fi
  sudo -u "$RUN_USER" sqlite3 "$db" < "$SQL"
  result="$(sudo -u "$RUN_USER" sqlite3 "$db" "PRAGMA quick_check;")"
  [ "$result" = "ok" ] || die "完整性检查没通过：$result。服务会被重新启动；请不要继续操作，把这段输出发给我。"
  echo "  完成：$(( size / 1048576 ))MB → $(( $(fsize "$db") / 1048576 ))MB，完整性检查 ok"
done

say "瘦身后"
show
echo
echo "完成。服务将自动重新启动（退出时执行）。"
