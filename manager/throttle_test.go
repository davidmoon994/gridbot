package manager

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gridbot/risk"
	"gridbot/store"
)

func TestShouldRecordPnL(t *testing.T) {
	t0 := time.Date(2026, 12, 19, 8, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		name     string
		recorded bool
		last     time.Time
		lastR, r float64
		now      time.Time
		want     bool
	}{
		{"第一次一定写", false, time.Time{}, 0, 0, t0, true},
		{"2 秒后、盈亏没变：不写", true, t0, 5, 5, t0.Add(2 * time.Second), false},
		{"59 秒后、盈亏没变：不写", true, t0, 5, 5, t0.Add(59 * time.Second), false},
		{"满 1 分钟：写", true, t0, 5, 5, t0.Add(time.Minute), true},
		{"盈亏一变就立刻写（重启后要靠最新一行接着算）", true, t0, 5, 5.01, t0.Add(time.Second), true},
	} {
		if got := shouldRecordPnL(c.recorded, c.last, c.lastR, c.r, c.now); got != c.want {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}
}

func newTestManager(t *testing.T) (*Manager, *store.Store) {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "m.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return New(risk.NewEngine(risk.DefaultLimits()), st), st
}

// 一天（43200 个 2 秒周期）只应该写下一千多行，而不是 4 万多行；累计盈亏变化的那一刻必须立刻记下来。
// 这里只计数、不真的写库：测试要验证的是限流决策，写上千次库在慢磁盘上要跑好几分钟。
func TestRecordPnLIsThrottled(t *testing.T) {
	m, _ := newTestManager(t)
	type row struct {
		realized float64
		at       time.Time
	}
	var rows []row
	m.writePnL = func(symbol string, realized, positionQuote float64, at time.Time) error {
		rows = append(rows, row{realized, at})
		return nil
	}
	tr := &Trader{Symbol: "ETHUSDC"}
	t0 := time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC)
	realized := 0.0
	changeAt := map[int]time.Time{}
	for i := 0; i < 43200; i++ { // 一天的周期数
		now := t0.Add(time.Duration(i) * 2 * time.Second)
		if i == 1000 || i == 20000 { // 当天发生两次止盈，累计盈亏变化
			realized += 0.5
			changeAt[i] = now
		}
		m.recordPnL(tr, realized, 100, now)
	}
	// 每分钟 1 行 → 1440 行，再加两次盈亏变化各立刻写 1 行
	if len(rows) < 1400 || len(rows) > 1500 {
		t.Fatalf("一天应写 1440 行左右，实际 %d 行（修复前是 43200 行）", len(rows))
	}
	if last := rows[len(rows)-1]; last.realized != 1.0 {
		t.Errorf("最新一行必须是最新的累计已实现盈亏 1.0（重启后靠它接着算）: %v", last.realized)
	}
	for i, at := range changeAt { // 盈亏变化的那一刻必须立刻写下来，不能等到下一分钟
		found := false
		for _, r := range rows {
			if r.at.Equal(at) {
				found = true
			}
		}
		if !found {
			t.Errorf("第 %d 个周期累计盈亏发生变化，应当立刻写入", i)
		}
	}
}

// 写库路径本身：写入后能按“某个时间点”读回窗口盈亏基准（24 小时/一周等窗口盈亏靠它）。
func TestRecordPnLRoundTripThroughStore(t *testing.T) {
	m, st := newTestManager(t)
	tr := &Trader{Symbol: "ETHUSDC"}
	t0 := time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC)
	m.recordPnL(tr, 0, 100, t0)
	m.recordPnL(tr, 0.5, 100, t0.Add(10*time.Second)) // 盈亏变化：立刻写
	m.recordPnL(tr, 0.5, 100, t0.Add(12*time.Second)) // 12 秒、没变化：不写
	pts, err := st.PnLHistory("ETHUSDC", 10)
	if err != nil || len(pts) != 2 {
		t.Fatalf("应写入 2 行（第一次 + 盈亏变化），实际 %d 行 err=%v", len(pts), err)
	}
	if pts[0].RealizedPnL != 0.5 {
		t.Errorf("最新一行应是 0.5: %v", pts[0].RealizedPnL)
	}
	if v, ok, _ := st.RealizedPnLAsOf("ETHUSDC", t0.Add(11*time.Second)); !ok || v != 0.5 {
		t.Errorf("盈亏变化之后的时间点应读到 0.5: %v %v", v, ok)
	}
}

func TestPrunePnLHistoryKeepsLatestPerSymbol(t *testing.T) {
	_, st := newTestManager(t)
	now := time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC)
	old, recent := now.Add(-500*24*time.Hour), now.Add(-10*24*time.Hour)
	_ = st.RecordPnLSnapshot("A", 1, 10, old)
	_ = st.RecordPnLSnapshot("A", 2, 10, old.Add(time.Hour))
	_ = st.RecordPnLSnapshot("A", 3, 10, recent)
	_ = st.RecordPnLSnapshot("B", 7, 10, old) // B 只有一条很老的记录：它是最新的，必须保留
	n, err := st.PrunePnLHistory(now.Add(-pnlKeepFor))
	if err != nil || n != 2 {
		t.Fatalf("应删除 A 的两条旧记录: n=%d err=%v", n, err)
	}
	a, _ := st.PnLHistory("A", 10)
	b, _ := st.PnLHistory("B", 10)
	if len(a) != 1 || a[0].RealizedPnL != 3 || len(b) != 1 || b[0].RealizedPnL != 7 {
		t.Fatalf("清理后 A 只剩最近一条、B 的唯一一条要保留: a=%+v b=%+v", a, b)
	}
}

// 风控拒绝限流：同一类原因（数字不同也算同一类）10 分钟只记一次；窗口过后的下一条带上合并次数。
func TestRiskRejectIsRateLimited(t *testing.T) {
	m, st := newTestManager(t)
	for i := 0; i < 500; i++ { // 引擎每个周期都在重试，仓位占比还在微调
		m.onRiskReject("ETHUSDC", fmt.Sprintf("该交易对预计仓位占净值 %.1f%%，超过最大限制 50.0%%", 55+float64(i%20)/10))
	}
	evs, _ := st.RecentEvents("ETHUSDC", 100)
	if n := countType(evs, "risk_reject"); n != 1 {
		t.Fatalf("500 次同类拒绝应只记 1 条事件，实际 %d 条（修复前是 500 行数据库写入）", n)
	}
	// 不同类的原因、不同的交易对各自独立
	m.onRiskReject("ETHUSDC", "熔断保护生效中，暂停新开仓")
	m.onRiskReject("SOLUSDT", "该交易对预计仓位占净值 56.0%，超过最大限制 50.0%")
	evs, _ = st.RecentEvents("ETHUSDC", 100)
	if n := countType(evs, "risk_reject"); n != 2 {
		t.Errorf("不同原因应各记一条: %d", n)
	}
	if evs2, _ := st.RecentEvents("SOLUSDT", 100); countType(evs2, "risk_reject") != 1 {
		t.Errorf("不同交易对应各记一条")
	}
	// 窗口过后：下一条放行，并带上被合并的次数
	lim := newRejectLimiter(time.Minute)
	t0 := time.Now()
	if ok, _ := lim.allow("X", "原因 1", t0); !ok {
		t.Fatal("第一条应放行")
	}
	for i := 0; i < 7; i++ {
		if ok, _ := lim.allow("X", "原因 2", t0.Add(time.Duration(i+1)*time.Second)); ok {
			t.Fatal("窗口内应被合并")
		}
	}
	ok, sup := lim.allow("X", "原因 3", t0.Add(2*time.Minute))
	if !ok || sup != 7 {
		t.Errorf("窗口过后应放行并报告合并了 7 次: ok=%v suppressed=%d", ok, sup)
	}
	// Manager 层面：窗口过后的下一条事件里要带上合并次数。
	// 用可控时钟，不依赖真实时间：慢磁盘上一次写库就可能超过窗口，用真实时钟会随机失败。
	clock := time.Date(2026, 12, 19, 8, 0, 0, 0, time.UTC)
	m.now = func() time.Time { return clock }
	m.rejects = newRejectLimiter(time.Minute)
	for i := 0; i < 6; i++ {
		m.onRejectDefault("Z")
	}
	clock = clock.Add(2 * time.Minute)
	m.onRejectDefault("Z")
	zs, _ := st.RecentEvents("Z", 10)
	if len(zs) != 2 || !strings.Contains(zs[0].Message, "重复了 5 次") {
		t.Fatalf("窗口过后的事件应写明合并了 5 次: %+v", zs)
	}
}

func (m *Manager) onRejectDefault(symbol string) {
	m.onRiskReject(symbol, "该交易对预计仓位占净值 56.0%，超过最大限制 50.0%")
}

func countType(evs []store.EventRecord, typ string) int {
	n := 0
	for _, e := range evs {
		if e.EventType == typ {
			n++
		}
	}
	return n
}
