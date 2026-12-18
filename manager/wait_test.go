package manager

import (
	"context"
	"testing"
	"time"

	"gridbot/exchange"
	"gridbot/strategy"
)

// waitFor 轮询直到条件成立，最长等 60 秒。
// 这些测试用真实的定时器和真实的 SQLite：在慢磁盘上（每次写库要上百毫秒）
// “Sleep 300ms 再检查”这样的固定等待会随机失败，所以一律轮询真实条件，而不是赌一个固定时间。
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("等待超时（60 秒）: %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// waitGridInitialized 等引擎完成初始化：快照里已有网格间距。
// 注意：模拟盘的 K 线是随机的，网格中心有时离现价很远，这时一张买单都不会挂出，
// 所以只关心“已初始化”的测试不能要求必须有挂单。
func waitGridInitialized(t *testing.T, mgr *Manager, symbol string) strategy.Snapshot {
	t.Helper()
	var snap strategy.Snapshot
	waitFor(t, "网格引擎完成初始化", func() bool {
		s, ok := mgr.Snapshot(context.Background(), symbol)
		if !ok || s.Spacing <= 0 {
			return false
		}
		snap = s
		return true
	})
	return snap
}

// waitGridReady 等网格真正初始化完成：快照里已有间距，并且已经挂出了订单。
// 需要“最高那张买单”的位置来制造价格穿越的测试用它。
func waitGridReady(t *testing.T, mgr *Manager, ex exchange.Exchange, symbol string) strategy.Snapshot {
	t.Helper()
	var snap strategy.Snapshot
	waitFor(t, "网格初始化并挂出初始订单", func() bool {
		s, ok := mgr.Snapshot(context.Background(), symbol)
		if !ok || s.Spacing <= 0 {
			return false
		}
		oo, _ := ex.GetOpenOrders(context.Background(), symbol)
		if len(oo) == 0 {
			return false
		}
		snap = s
		return true
	})
	return snap
}
