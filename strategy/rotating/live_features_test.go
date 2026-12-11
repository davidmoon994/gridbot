package rotating

import (
	"context"
	"fmt"
	"math"
	"strings"
	"testing"
)

// 同一个真实账号上的两个机器人用不同的订单号前缀：互相的对账不能认领或撤销对方的挂单。
func TestIDPrefixIsolatesBotsOnSameAccount(t *testing.T) {
	ex := newFakeEx("ETHUSDC", 2000)
	ctx := context.Background()
	cfgA, cfgB := baseCfg(), baseCfg()
	cfgA.IDPrefix, cfgB.IDPrefix = "rg11111-", "rg22222-"
	a := New(cfgA, Env{})
	if _, err := a.Initialize(ctx, ex); err != nil {
		t.Fatal(err)
	}
	nA := len(ex.openEntries())
	if nA != 6 {
		t.Fatalf("A 应挂 6 张基础单, got %d", nA)
	}
	b := New(cfgB, Env{})
	if _, err := b.Initialize(ctx, ex); err != nil {
		t.Fatal(err)
	}
	var cntA, cntB int
	for _, o := range ex.openEntries() {
		switch {
		case strings.HasPrefix(o.ClientOrderID, "rg11111-E"):
			cntA++
		case strings.HasPrefix(o.ClientOrderID, "rg22222-E"):
			cntB++
		default:
			t.Errorf("出现了不属于任何机器人的订单号: %q", o.ClientOrderID)
		}
	}
	if cntA != 6 || cntB != 6 {
		t.Fatalf("B 初始化后 A 的单应原样保留: A=%d B=%d, want 6/6", cntA, cntB)
	}
	// 订单号总长不能超过交易所的 36 字符上限
	for _, o := range ex.openEntries() {
		if len(o.ClientOrderID) > 36 {
			t.Errorf("订单号超长: %q", o.ClientOrderID)
		}
	}
}

func TestIDPrefixValidationAndDefault(t *testing.T) {
	c := baseCfg()
	if got := c.WithDefaults().IDPrefix; got != "rg" {
		t.Errorf("默认前缀 = %q, want rg", got)
	}
	for _, bad := range []string{"r", "bad prefix", "rg/1", "rg--", strings.Repeat("a", 17), "中文"} {
		c.IDPrefix = bad
		if err := c.Validate(); err == nil {
			t.Errorf("前缀 %q 应被拒绝", bad)
		}
	}
	for _, ok := range []string{"rg", "rg73291-", "Bot7-"} {
		c.IDPrefix = ok
		if err := c.Validate(); err != nil {
			t.Errorf("前缀 %q 应合法: %v", ok, err)
		}
	}
}

// 真实账号没有金库：Env.Capital 让引擎按自己的台账算容量口径净值。
func TestCapacityEquityFromCapital(t *testing.T) {
	e := New(baseCfg(), Env{Capital: 1000})
	e.st.RealizedNet, e.st.Banked = 10, 4
	e.st.Lots = []*Lot{
		{Dir: DirLong, EntryPrice: 2000, Qty: 1},  // 价格 2010 → +10
		{Dir: DirShort, EntryPrice: 2000, Qty: 2}, // 价格 2010 → -20
	}
	e.mu.Lock()
	got := e.capacityEquity(2010)
	e.env.MergeProfit = true
	merged := e.capacityEquity(2010)
	e.mu.Unlock()
	if math.Abs(got-(1000+6-10)) > 1e-9 {
		t.Errorf("落袋利润不并入时 = %v, want 996", got)
	}
	if math.Abs(merged-(1000+10-10)) > 1e-9 {
		t.Errorf("落袋利润并入时 = %v, want 1000", merged)
	}
	if New(baseCfg(), Env{}).hasEquity() {
		t.Errorf("既没有 Equity 也没有 Capital 时不应有净值口径")
	}
}

// 用 Capital 驱动停机线：占用保证金达到资金的 20% 就停止开新单并撤掉入场单。
func TestStopLineWithCapitalStopsAndCancelsEntries(t *testing.T) {
	cfg := baseCfg()
	cfg.StopLineRatio = 0.2
	h := newHarness(t, cfg, Env{Capital: 100}) // 20% = 20U，每笔约 6U 保证金 → 最多 3~4 笔
	for p := 1994.0; p > 1940 && !h.e.st.Stopped; p -= 5 {
		h.tick(p)
	}
	if !h.e.st.Stopped || h.e.st.StopKind != "line" {
		t.Fatalf("应触发停机线, stopped=%v kind=%q lots=%d", h.e.st.Stopped, h.e.st.StopKind, len(h.lots()))
	}
	if n := len(h.lots()); n < 2 || n > 4 {
		t.Errorf("停机时持仓笔数 = %d, want 2~4", n)
	}
	if n := len(h.ex.openEntries()); n != 0 {
		t.Errorf("停机后入场单应全部撤掉, 还剩 %d", n)
	}
	if len(h.ex.openTPs()) != len(h.lots()) {
		t.Errorf("每笔持仓的止盈单应保留: TP=%d lots=%d", len(h.ex.openTPs()), len(h.lots()))
	}
}

func TestFeesAccumulateOnTakeProfit(t *testing.T) {
	cfg := baseCfg()
	cfg.MakerFeeRate = 0.0002
	h := newHarness(t, cfg, Env{})
	h.tick(1994) // 成交 1995 的买单，止盈价 2000
	h.tick(2001) // 止盈成交
	if h.e.st.Trips != 1 {
		t.Fatalf("应完成 1 趟止盈, got %d", h.e.st.Trips)
	}
	want := 0.0002 * (1995 + 2000) * 0.03
	if got := h.e.View(0).Fees; math.Abs(got-want) > 1e-9 {
		t.Errorf("累计手续费 = %v, want %v", got, want)
	}
	// 状态导出再导入后，手续费不能丢；旧状态里没有这个字段时按 0 处理
	b, err := h.e.ExportState()
	if err != nil {
		t.Fatal(err)
	}
	e2 := New(cfg, Env{})
	if err := e2.ImportState(b); err != nil {
		t.Fatal(err)
	}
	if got := e2.View(0).Fees; math.Abs(got-want) > 1e-9 {
		t.Errorf("恢复后的手续费 = %v, want %v", got, want)
	}
	old := New(cfg, Env{})
	if err := old.ImportState([]byte(`{"initialized":true,"origin":2000,"step":5,"qty":0.03,"dir":"long","lots":[],"entries":[]}`)); err != nil {
		t.Fatalf("旧格式状态应能导入: %v", err)
	}
	if old.View(0).Fees != 0 {
		t.Errorf("旧状态的手续费应为 0")
	}
}

// 真实账号的机器人停止时：只撤入场单，持仓和止盈单保留，引擎不进入冻结状态。
func TestCancelEntriesKeepsPositionsAndTPs(t *testing.T) {
	h := newHarness(t, baseCfg(), Env{})
	h.tick(1994) // 成交 1 笔
	if len(h.lots()) != 1 || len(h.ex.openTPs()) != 1 || len(h.ex.openEntries()) == 0 {
		t.Fatalf("前置条件不满足: lots=%d tps=%d entries=%d", len(h.lots()), len(h.ex.openTPs()), len(h.ex.openEntries()))
	}
	h.e.CancelEntries(h.ctx, h.ex)
	if n := len(h.ex.openEntries()); n != 0 {
		t.Errorf("入场单应全部撤掉, 还剩 %d", n)
	}
	if len(h.ex.openTPs()) != 1 || len(h.lots()) != 1 {
		t.Errorf("止盈单和持仓必须保留: tps=%d lots=%d", len(h.ex.openTPs()), len(h.lots()))
	}
	if h.e.st.Stopped {
		t.Errorf("CancelEntries 不应让引擎进入停机/冻结状态")
	}
}

// OKX 会把订单号里的非字母数字字符删掉。订单号必须本身就只含字母数字，
// 并且在“删掉非字母数字”之后依然互不相同（否则交易所会因订单号重复拒单）。
func TestClientIDsAreAlphanumericAndUnique(t *testing.T) {
	const prefix = "rg3k9x2ab"
	seen := map[string]string{}
	for _, kind := range []byte{'E', 'T'} {
		for _, dir := range []Direction{DirLong, DirShort} {
			for slot := -120; slot <= 120; slot++ {
				for seq := 1; seq <= 400; seq++ {
					id := clientID(prefix, kind, dir, slot, seq)
					for _, c := range id {
						if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z') {
							t.Fatalf("订单号 %q 含非字母数字字符 %q", id, c)
						}
					}
					if len(id) > 32 {
						t.Fatalf("订单号 %q 超过 OKX 的 32 位上限", id)
					}
					if prev, dup := seen[id]; dup {
						t.Fatalf("订单号重复: %q 同时是 %s 和 (%c,%v,%d,%d)", id, prev, kind, dir, slot, seq)
					}
					seen[id] = fmt.Sprintf("(%c,%v,%d,%d)", kind, dir, slot, seq)
				}
			}
		}
	}
	if id := clientID(prefix, 'T', DirLong, -5, 17); id[len(prefix)] != 'T' {
		t.Errorf("前缀之后第一个字符必须是类型位（对账靠它区分入场单/止盈单）: %q", id)
	}
}
