-- GridBot 数据库一次性瘦身（由 deploy/shrink-db.sh 调用，运行前必须先停服务）。
--
-- 背景：旧版本的旧策略每个周期（2 秒）都写一行 pnl_history，每次风控拒绝都写一行 events，
-- 一个机器人一天能多出 40MB+，磁盘被撑满、写盘越来越慢。代码已经改成限流，这里清理已经堆积的历史。

-- 1) 盈亏快照降采样：每个交易对每分钟只留最早的一行；每个交易对最新的一行永远保留（重启后靠它接着算累计盈亏）。
--    按 created_at 的前 16 个字符（到分钟）分组：库里的时间是 Go 的字符串格式
--    （"2026-12-05 10:42:08.288 +0000 UTC m=+888.7"），SQLite 的 strftime 解析不了，会得到 NULL。
DELETE FROM pnl_history
WHERE id NOT IN (SELECT MIN(id) FROM pnl_history GROUP BY symbol, substr(created_at, 1, 16))
  AND id NOT IN (SELECT MAX(id) FROM pnl_history GROUP BY symbol);

-- 2) 风控拒绝的刷屏事件：每个交易对只保留最近 20 条，其它类型的事件一条不动。
DELETE FROM events
WHERE event_type = 'risk_reject'
  AND id NOT IN (
    SELECT id FROM (
      SELECT id, ROW_NUMBER() OVER (PARTITION BY symbol ORDER BY id DESC) AS rn
      FROM events WHERE event_type = 'risk_reject'
    ) WHERE rn <= 20
  );

-- 3) 把空出来的空间还给磁盘（VACUUM 需要临时多占一份数据库的空间），并清空 WAL。
VACUUM;
PRAGMA wal_checkpoint(TRUNCATE);
