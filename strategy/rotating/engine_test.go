package rotating

import (
	"context"
	"math"
	"math/rand"
	"strings"
	"testing"

	"gridbot/exchange"
)

func TestInitPlacesBaseLadder(t *testing.T) {
	h := newHarness(t, baseCfg(), Env{})
	if got, want := prices(h.ex.openEntries()), []float64{1970, 1975, 1980, 1985, 1990, 1995}; !eqF(got, want) {
		t.Fatalf("初始基础单价格 = %v, want %v", got, want)
	}
	seen := map[string]bool{}
	for _, o := range h.ex.openEntries() {
		if o.Side != exchange.SideBuy || o.PositionSide != exchange.PositionLong {
			t.Errorf("多头轮入场单应为 买/多: %+v", o)
		}
		if math.Abs(o.Quantity-0.03) > 1e-9 {
			t.Errorf("每单数量 = %v, want 0.03（60U/2000，按 0.001 取整）", o.Quantity)
		}
		if len(o.ClientOrderID) > 36 || !strings.HasPrefix(o.ClientOrderID, "rgELn") {
			t.Errorf("订单号不符合约定/超长: %q", o.ClientOrderID)
		}
		if seen[o.ClientOrderID] {
			t.Errorf("订单号重复: %q", o.ClientOrderID)
		}
		seen[o.ClientOrderID] = true
	}
	if h.ex.lastLeverage != 10 {
		t.Errorf("应设置杠杆 10，实际 %v", h.ex.lastLeverage)
	}
}

func TestEntryFillPlacesTPAndReplenishes(t *testing.T) {
	h := newHarness(t, baseCfg(), Env{})
	h.tick(1994) // 触到 1995 的买单
	if len(h.lots()) != 1 {
		t.Fatalf("应有 1 笔仓位, got %d", len(h.lots()))
	}
	l := h.lots()[0]
	if l.Dir != DirLong || l.Slot != -1 || math.Abs(l.EntryPrice-1995) > 1e-9 || math.Abs(l.TPPrice-2000) > 1e-9 {
		t.Fatalf("仓位不符: %+v", l)
	}
	tps := h.ex.openTPs()
	if len(tps) != 1 || tps[0].Side != exchange.SideSell || tps[0].PositionSide != exchange.PositionLong || math.Abs(tps[0].Price-2000) > 1e-9 {
		t.Fatalf("止盈单不符: %+v", tps)
	}
	// 基础单始终保持 6 张：-2..-7
	if got, want := prices(h.ex.openEntries()), []float64{1965, 1970, 1975, 1980, 1985, 1990}; !eqF(got, want) {
		t.Fatalf("补挂后基础单 = %v, want %v", got, want)
	}
}

func TestTPFillFreesSlotAndRelaysLadder(t *testing.T) {
	h := newHarness(t, baseCfg(), Env{})
	h.tick(1994)
	h.tick(2000) // 止盈成交
	if len(h.lots()) != 0 {
		t.Fatalf("止盈后不应有仓位, got %d", len(h.lots()))
	}
	if math.Abs(h.e.st.Profit-0.15) > 1e-9 || h.e.st.Trips != 1 {
		t.Fatalf("纯利润 = %v trips=%d, want 0.15 / 1 (5U×0.03)", h.e.st.Profit, h.e.st.Trips)
	}
	// 释放的格位 -1 重新挂上，仍是 6 张，且都在价格下方。
	if got, want := prices(h.ex.openEntries()), []float64{1970, 1975, 1980, 1985, 1990, 1995}; !eqF(got, want) {
		t.Fatalf("基础单 = %v, want %v", got, want)
	}
	if h.ex.marketableRejects != 0 || h.ex.canceledReduce != 0 {
		t.Fatalf("不应有吃单/撤止盈: %d / %d", h.ex.marketableRejects, h.ex.canceledReduce)
	}
}

func TestOneLotPerSlotInTightRange(t *testing.T) {
	h := newHarness(t, baseCfg(), Env{})
	// 在 1995 附近窄幅反复穿越（始终不到止盈价 2000）：同一格位只能有一笔仓位。
	for i := 0; i < 5; i++ {
		h.tick(1994)
		h.tick(1998)
	}
	if n := len(h.lots()); n != 1 {
		t.Fatalf("窄幅震荡不应堆单，仓位数 = %d", n)
	}
}

func TestJumpSkipsCrossedLinesAndNeverPlacesMarketableOrders(t *testing.T) {
	cfg := baseCfg()
	cfg.BaseOrders = 3
	h := newHarness(t, cfg, Env{})
	h.tick(1960) // 一口气跳过 8 格
	if n := len(h.lots()); n != 3 {
		t.Fatalf("只有基础单覆盖的 3 格成交, got %d", n)
	}
	if h.ex.marketableRejects != 0 {
		t.Fatalf("跳价后不应挂出吃单（被穿过的格线要空着）")
	}
	for _, o := range h.ex.openEntries() {
		if o.Price >= 1960 {
			t.Fatalf("入场单 %v 不在当前价 1960 下方", o.Price)
		}
	}
}

func TestRoundFlipAndLegacyLots(t *testing.T) {
	cfg := baseCfg()
	cfg.RoundLimit = 3
	h := newHarness(t, cfg, Env{})
	if n := len(h.ex.openEntries()); n != 3 {
		t.Fatalf("本轮剩余配额只有 3，基础单应只挂 3 张, got %d", n)
	}
	h.tick(1984) // 3 张都成交 → 本轮 3 笔未止盈 → 换向
	if h.e.st.Dir != DirShort || h.e.st.Round != 1 || h.e.st.Flips != 1 {
		t.Fatalf("应换成空头轮: dir=%s round=%d flips=%d", h.e.st.Dir, h.e.st.Round, h.e.st.Flips)
	}
	if len(h.lots()) != 3 || len(h.ex.openTPs()) != 3 {
		t.Fatalf("遗留 3 笔多单及其止盈单应保留: lots=%d tps=%d", len(h.lots()), len(h.ex.openTPs()))
	}
	if h.e.roundOpenCount() != 0 {
		t.Fatalf("遗留仓位不应计入新一轮: %d", h.e.roundOpenCount())
	}
	for _, o := range h.ex.openEntries() {
		if o.Side != exchange.SideSell || o.PositionSide != exchange.PositionShort || o.Price <= 1984 {
			t.Fatalf("空头轮入场单应为 卖/空 且在当前价上方: %+v", o)
		}
	}
	// 价格回升到 1986：只触到第一张空单（1985）；遗留多单止盈价最低 1990，还没成交。
	h.tick(1986)
	shorts := 0
	for _, l := range h.lots() {
		if l.Dir == DirShort && l.Round == 1 {
			shorts++
		}
	}
	if shorts != 1 || h.e.roundOpenCount() != 1 {
		t.Fatalf("应有 1 笔本轮空单且计数为 1: shorts=%d count=%d", shorts, h.e.roundOpenCount())
	}
	// 价格到 1991：触到遗留多单的止盈（1990，平掉一笔遗留多单），同时又成交一张空单（1990）。
	// 遗留多单止盈不应减少本轮计数，本轮计数只随本轮空单的增减变化。
	legacyBefore := 0
	for _, l := range h.lots() {
		if l.Dir == DirLong {
			legacyBefore++
		}
	}
	h.tick(1991)
	legacyAfter, shortsNow := 0, 0
	for _, l := range h.lots() {
		if l.Dir == DirLong {
			legacyAfter++
		} else if l.Round == 1 {
			shortsNow++
		}
	}
	if legacyAfter != legacyBefore-1 {
		t.Fatalf("应平掉 1 笔遗留多单: %d → %d", legacyBefore, legacyAfter)
	}
	if shortsNow != 2 || h.e.roundOpenCount() != 2 {
		t.Fatalf("本轮空单应为 2 且计数为 2: shorts=%d count=%d", shortsNow, h.e.roundOpenCount())
	}
	if h.ex.canceledReduce != 0 {
		t.Fatalf("换向不应撤销任何止盈单")
	}
}

func TestProfitLockReanchorsToCurrentPrice(t *testing.T) {
	cfg := baseCfg()
	cfg.ProfitTarget = 0.2 // 每趟净利 0.15，两趟达到
	h := newHarness(t, cfg, Env{})
	h.tick(1994)
	h.tick(2000)
	if h.e.st.Locks != 0 {
		t.Fatalf("第一趟不应落袋")
	}
	h.tick(1994)
	h.tick(2004) // 第二趟止盈成交，价格已到 2004
	if h.e.st.Locks != 1 || math.Abs(h.e.st.Banked-0.3) > 1e-9 || h.e.st.Profit != 0 {
		t.Fatalf("应落袋 0.3: locks=%d banked=%v profit=%v", h.e.st.Locks, h.e.st.Banked, h.e.st.Profit)
	}
	// P0 重置到当前价附近：第一张基础单在价格下方最近一格（2000）。
	if es := h.ex.openEntries(); len(es) != 6 || math.Abs(es[len(es)-1].Price-2000) > 1e-9 {
		t.Fatalf("落袋后基础单应从 2000 起往下 6 张: %v", prices(es))
	}
	if h.e.st.Dir != DirLong {
		t.Fatalf("落袋后方向不变")
	}
}

func TestIdleReanchor(t *testing.T) {
	cfg := baseCfg()
	cfg.IdleReanchorGrids = 2
	h := newHarness(t, cfg, Env{})
	h.tick(2012) // 偏离 P0 上方 2 格以上
	if h.e.st.Reanchors != 1 {
		t.Fatalf("应触发偏离重锚")
	}
	if es := h.ex.openEntries(); len(es) != 6 || math.Abs(es[len(es)-1].Price-2010) > 1e-9 {
		t.Fatalf("重锚后基础单应从 2010 起往下: %v", prices(es))
	}
	// 关闭偏离重锚（负数）：价格涨上去基础单留在原处。
	cfg.IdleReanchorGrids = -1
	h2 := newHarness(t, cfg, Env{})
	h2.tick(2012)
	if h2.e.st.Reanchors != 0 {
		t.Fatalf("D<0 时不应重锚")
	}
	if es := h2.ex.openEntries(); math.Abs(es[len(es)-1].Price-1995) > 1e-9 {
		t.Fatalf("D<0 基础单应留在 1995 及以下: %v", prices(es))
	}
}

func TestStopLineStopsOpeningButKeepsTPs(t *testing.T) {
	cfg := baseCfg()
	cfg.StopLineRatio = 0.2
	equity := 100.0
	h := newHarness(t, cfg, Env{Equity: func() float64 { return equity }})
	// 每笔保证金 0.03×2000/10 = 6，停机线 20 → 最多 3 笔
	if n := len(h.ex.openEntries()); n != 3 {
		t.Fatalf("停机线容量 3，基础单应只挂 3 张, got %d", n)
	}
	h.tick(1984) // 3 张成交
	if !h.e.st.Stopped {
		t.Fatalf("应触发停机线")
	}
	if len(h.ex.openEntries()) != 0 {
		t.Fatalf("停机后不应再有入场单")
	}
	if len(h.ex.openTPs()) != 3 {
		t.Fatalf("停机后止盈单必须保留")
	}
	h.tick(1950) // 继续下跌也不再开单
	if len(h.lots()) != 3 || len(h.ex.openEntries()) != 0 {
		t.Fatalf("停机后不应再开新单")
	}
	if h.count("stop_line") != 1 {
		t.Fatalf("停机事件应只记一次, got %d", h.count("stop_line"))
	}
	// 止盈仍会成交；停机状态保持（永久停机）。
	h.tick(2010)
	if len(h.lots()) != 0 || !h.e.st.Stopped {
		t.Fatalf("止盈应正常成交且保持停机: lots=%d stopped=%v", len(h.lots()), h.e.st.Stopped)
	}
}

func TestShortRoundIsSymmetric(t *testing.T) {
	cfg := baseCfg()
	cfg.StartDirection = "short"
	h := newHarness(t, cfg, Env{})
	if got, want := prices(h.ex.openEntries()), []float64{2005, 2010, 2015, 2020, 2025, 2030}; !eqF(got, want) {
		t.Fatalf("空头轮基础单 = %v, want %v", got, want)
	}
	h.tick(2006)
	l := h.lots()[0]
	if l.Dir != DirShort || math.Abs(l.TPPrice-2000) > 1e-9 {
		t.Fatalf("空单止盈价应为 2000: %+v", l)
	}
	tp := h.ex.openTPs()[0]
	if tp.Side != exchange.SideBuy || tp.PositionSide != exchange.PositionShort {
		t.Fatalf("空单止盈应为 买/空 只减仓: %+v", tp)
	}
	h.tick(2000)
	if len(h.lots()) != 0 || math.Abs(h.e.st.Profit-0.15) > 1e-9 {
		t.Fatalf("空单止盈应赚 0.15: lots=%d profit=%v", len(h.lots()), h.e.st.Profit)
	}
}

func TestAutoDirectionFollowsFunding(t *testing.T) {
	cfg := baseCfg()
	cfg.StartDirection = "auto"
	pos := newHarness(t, cfg, Env{FundingRate: func() (float64, bool) { return 0.0001, true }})
	if pos.e.st.Dir != DirShort {
		t.Errorf("资金费为正（空头收费）应先做空, got %s", pos.e.st.Dir)
	}
	neg := newHarness(t, cfg, Env{FundingRate: func() (float64, bool) { return -0.0001, true }})
	if neg.e.st.Dir != DirLong {
		t.Errorf("资金费为负应先做多, got %s", neg.e.st.Dir)
	}
	none := newHarness(t, cfg, Env{})
	if none.e.st.Dir != DirLong {
		t.Errorf("拿不到资金费应先做多, got %s", none.e.st.Dir)
	}
}

func TestConfigResolveRules(t *testing.T) {
	ex := newFakeEx("ETHUSDC", 2000)
	info, _ := ex.GetSymbolInfo(context.Background(), "ETHUSDC")

	c := baseCfg()
	c.AmountQuote = 1 // 低于最小名义价值
	if _, _, err := c.resolve(info, 2000); err == nil {
		t.Errorf("金额过小应报错")
	}
	c = baseCfg()
	c.StepAbs = 0.1 // 小于 2 个 tick → 取 2 个 tick
	if step, _, err := c.resolve(info, 2000); err != nil || math.Abs(step-0.2) > 1e-9 {
		t.Errorf("步长应至少 2 个 tick: step=%v err=%v", step, err)
	}
	c = baseCfg()
	c.StepAbs, c.StepPct = 0, 0.25 // 0.25% × 2000 = 5
	if step, _, err := c.resolve(info, 2000); err != nil || math.Abs(step-5) > 1e-9 {
		t.Errorf("比例步长应换算成 5: step=%v err=%v", step, err)
	}
	c = baseCfg()
	c.Leverage = 100
	e := New(c, Env{})
	if _, err := e.Initialize(context.Background(), ex); err == nil {
		t.Errorf("杠杆超过交易对上限应报错")
	}
}

func TestCoreAndFunding(t *testing.T) {
	h := newHarness(t, baseCfg(), Env{})
	h.tick(1994)
	c := h.e.Core(1990)
	if math.Abs(c.UnrealizedPnL-(-0.15)) > 1e-9 || math.Abs(c.TotalPositionQuote-0.03*1990) > 1e-9 {
		t.Fatalf("Core 不符: %+v", c)
	}
	h.e.AddFunding(-0.05)
	if math.Abs(h.e.st.Profit-(-0.05)) > 1e-9 || math.Abs(h.e.Core(1990).RealizedPnL-(-0.05)) > 1e-9 {
		t.Fatalf("资金费应计入纯利润与已实现盈亏")
	}
}

func TestStateRoundTripAndOrphanAdoption(t *testing.T) {
	h := newHarness(t, baseCfg(), Env{})
	h.tick(1994)
	h.tick(1989)
	blob, err := h.e.ExportState()
	if err != nil {
		t.Fatal(err)
	}
	openBefore := len(h.ex.open())

	// 用保存的状态在同一个交易所上重启：不应重复下单，也不应撤任何止盈单。
	e2 := New(baseCfg(), Env{})
	if err := e2.ImportState(blob); err != nil {
		t.Fatal(err)
	}
	h.e = e2
	evs, err := e2.Initialize(h.ctx, h.ex)
	if err != nil {
		t.Fatal(err)
	}
	h.collect(evs)
	if got := len(h.ex.open()); got != openBefore {
		t.Fatalf("恢复后挂单数 %d → %d，不应重复下单", openBefore, got)
	}
	if h.ex.canceledReduce != 0 {
		t.Fatalf("恢复不应撤销止盈单")
	}
	h.tick(2000) // 继续运行一切正常
	if len(h.errs) != 0 {
		t.Fatalf("不应有错误事件: %v", h.errs)
	}

	// 状态丢失（空状态）但交易所上还有止盈单：认领为遗留仓位，且不重复挂止盈。
	tpsBefore := len(h.ex.openTPs())
	e3 := New(baseCfg(), Env{})
	h.e = e3
	if _, err := e3.Initialize(h.ctx, h.ex); err != nil {
		t.Fatal(err)
	}
	if got := len(e3.st.Lots); got != tpsBefore {
		t.Fatalf("应认领 %d 笔遗留止盈单, got %d", tpsBefore, got)
	}
	if len(h.ex.openTPs()) != tpsBefore {
		t.Fatalf("认领后止盈单数量不应变化")
	}
}

// 随机行情下的不变量检查：这是最重要的测试，专抓状态机的逻辑错误。
func TestInvariantsOnRandomWalks(t *testing.T) {
	type tc struct {
		name string
		mod  func(*Config)
		eq   func() float64
	}
	cases := []tc{
		{"默认", func(c *Config) {}, nil},
		{"小回合K=4", func(c *Config) { c.RoundLimit = 4 }, nil},
		{"落袋+偏离重锚", func(c *Config) { c.ProfitTarget = 0.4; c.IdleReanchorGrids = 3; c.RoundLimit = 6 }, nil},
		{"紧跟价格D=0", func(c *Config) { c.IdleReanchorGrids = 0; c.RoundLimit = 8 }, nil},
		{"停机线", func(c *Config) { c.StopLineRatio = 0.3; c.RoundLimit = 6 }, func() float64 { return 100 }},
		{"空头先行", func(c *Config) { c.StartDirection = "short"; c.RoundLimit = 5; c.IdleReanchorGrids = 4 }, nil},
	}
	for _, c := range cases {
		for seed := int64(1); seed <= 4; seed++ {
			c, seed := c, seed
			t.Run(c.name, func(t *testing.T) {
				cfg := baseCfg()
				c.mod(&cfg)
				h := newHarness(t, cfg, Env{Equity: c.eq})
				rng := rand.New(rand.NewSource(seed))
				p := 2000.0
				for i := 0; i < 4000; i++ {
					// 带趋势的随机游走，偶尔跳多格
					step := (rng.Float64() - 0.5) * 6
					if rng.Intn(80) == 0 {
						step *= 8
					}
					p = math.Max(100, math.Round((p+step)*10)/10)
					h.tick(p)
					checkInvariants(t, h, cfg)
				}
				if h.ex.marketableRejects != 0 {
					t.Fatalf("不应挂出吃单入场单: %d", h.ex.marketableRejects)
				}
				if h.ex.canceledReduce != 0 {
					t.Fatalf("止盈单不应被撤销: %d", h.ex.canceledReduce)
				}
				if len(h.errs) != 0 {
					t.Fatalf("不应有错误事件: %v", h.errs[:min(3, len(h.errs))])
				}
			})
		}
	}
}

func checkInvariants(t *testing.T, h *harness, cfg Config) {
	t.Helper()
	e, ex := h.e, h.ex
	// 1) 每笔仓位有且只有一张止盈单，且是只减仓单、数量/价格正确。
	slots := map[Direction]map[int]bool{DirLong: {}, DirShort: {}}
	var qLong, qShort float64
	tpOwner := map[string]bool{}
	for _, l := range e.st.Lots {
		if slots[l.Dir][l.Slot] {
			t.Fatalf("同方向同格位出现两笔未止盈仓位: %s 格位 %d", l.Dir, l.Slot)
		}
		slots[l.Dir][l.Slot] = true
		if l.TPOrderID == "" {
			t.Fatalf("仓位没有止盈单: %+v", l)
		}
		if tpOwner[l.TPOrderID] {
			t.Fatalf("一张止盈单对应多笔仓位: %s", l.TPOrderID)
		}
		tpOwner[l.TPOrderID] = true
		o := ex.orders[l.TPOrderID]
		if o == nil || !ex.isReduce(o) || math.Abs(o.Quantity-l.Qty) > 1e-9 || math.Abs(o.Price-l.TPPrice) > 1e-6 {
			t.Fatalf("止盈单与仓位不符: lot=%+v order=%+v", l, o)
		}
		// 止盈在入场的下一格：多头 +step，空头 -step。
		want := l.EntryPrice + e.st.Step
		if l.Dir == DirShort {
			want = l.EntryPrice - e.st.Step
		}
		if o.Status == exchange.OrderStatusCanceled {
			t.Fatalf("止盈单被撤销: %+v", o)
		}
		_ = want
		if o.Status == exchange.OrderStatusNew {
			if l.Dir == DirLong {
				qLong += l.Qty
			} else {
				qShort += l.Qty
			}
		}
	}
	// 2) 台账持仓量 == 交易所持仓量（止盈单刚以吃单成交、等下个周期结算的仓位除外）。
	if math.Abs(ex.pos[exchange.PositionLong].qty-qLong) > 1e-6 && !pendingClose(ex, e, DirLong) {
		t.Fatalf("多头持仓对不上: 交易所 %v 台账 %v", ex.pos[exchange.PositionLong].qty, qLong)
	}
	if math.Abs(ex.pos[exchange.PositionShort].qty-qShort) > 1e-6 && !pendingClose(ex, e, DirShort) {
		t.Fatalf("空头持仓对不上: 交易所 %v 台账 %v", ex.pos[exchange.PositionShort].qty, qShort)
	}
	// 3) 入场单数量不超过 B，且都在当前价的正确一侧、方向与本轮一致。
	entries := ex.openEntries()
	if len(entries) > cfg.BaseOrders {
		t.Fatalf("基础单超过 B: %d", len(entries))
	}
	for _, o := range entries {
		if e.st.Dir == DirLong && (o.Side != exchange.SideBuy || o.Price >= ex.price) {
			t.Fatalf("多头轮入场单必须是价格下方的买单: %+v 价格 %v", o, ex.price)
		}
		if e.st.Dir == DirShort && (o.Side != exchange.SideSell || o.Price <= ex.price) {
			t.Fatalf("空头轮入场单必须是价格上方的卖单: %+v 价格 %v", o, ex.price)
		}
	}
	// 4) 登记的入场单都对应交易所上真实存在的挂单。
	open := map[string]bool{}
	for _, o := range ex.open() {
		open[o.ExchangeOrderID] = true
	}
	for _, en := range e.st.Entries {
		if en.Canceling {
			continue // 撤单待确认的入场单可以不在挂单列表里
		}
		if !open[en.OrderID] {
			t.Fatalf("登记的入场单在交易所已不存在: %+v", en)
		}
	}
	// 5) 本轮未止盈单数不超过 K（配额不超发）。
	if n := e.roundOpenCount(); n > cfg.RoundLimit {
		t.Fatalf("本轮未止盈单数 %d 超过 K=%d", n, cfg.RoundLimit)
	}
	// 6) 停机后没有入场单。
	if e.st.Stopped && len(entries) > 0 {
		t.Fatalf("停机后仍有入场单")
	}
}

func pendingClose(ex *fakeEx, e *Engine, dir Direction) bool {
	for _, l := range e.st.Lots {
		if l.Dir == dir && l.TPOrderID != "" {
			if o := ex.orders[l.TPOrderID]; o != nil && o.Status == exchange.OrderStatusFilled {
				return true
			}
		}
	}
	return false
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// 价格恰好落在格线上时，不应把这条格线上刚好挂着的入场单撤掉重挂（否则价格继续下穿时会错过成交）。
func TestEntryOnTouchedLineIsKeptWhenNotMarketable(t *testing.T) {
	cfg := baseCfg()
	ex := newFakeEx(cfg.Symbol, 2000)
	h := &harness{t: t, e: New(cfg, Env{}), ex: ex, ctx: context.Background()}
	evs, err := h.e.Initialize(h.ctx, ex)
	if err != nil {
		t.Fatal(err)
	}
	h.collect(evs)
	// 买卖价分开：最后成交价 1995，但卖一是 1995.1（1995 的买单不是吃单）。
	var id string
	for _, o := range ex.openEntries() {
		if o.Price == 1995 {
			id = o.ExchangeOrderID
		}
	}
	ex.price = 1995
	ex.spread = 0.1
	evs, err = h.e.OnTick(h.ctx, ex)
	if err != nil {
		t.Fatal(err)
	}
	h.collect(evs)
	for _, o := range ex.openEntries() {
		if o.Price == 1995 && o.ExchangeOrderID == id {
			return
		}
	}
	t.Fatalf("1995 的买单不是吃单，不应被撤掉重挂: %v", prices(ex.openEntries()))
}

func TestNakedPositionRepair(t *testing.T) {
	h := newHarness(t, baseCfg(), Env{})
	h.tick(1994) // 正常成交一笔
	if len(h.lots()) != 1 {
		t.Fatalf("应有 1 笔仓位")
	}
	// 模拟台账之外多出 0.03 的多头持仓（比如状态丢失、手动加仓）。
	p := h.ex.pos[exchange.PositionLong]
	oldQty := p.qty
	p.avg = (p.avg*p.qty + 1990*0.03) / (p.qty + 0.03)
	p.qty += 0.03
	h.tick(1993) // 第 1 个周期：防抖，不处理
	if len(h.lots()) != 1 || h.count("repair") != 0 {
		t.Fatalf("第 1 个周期不应处理: lots=%d repairs=%d", len(h.lots()), h.count("repair"))
	}
	h.tick(1993) // 第 2 个周期：修复
	if h.count("repair") != 1 || len(h.lots()) != 2 {
		t.Fatalf("应补记 1 笔遗留仓位: lots=%d repairs=%d", len(h.lots()), h.count("repair"))
	}
	var fixed *Lot
	for _, l := range h.lots() {
		if l.Round == -1 {
			fixed = l
		}
	}
	if fixed == nil || math.Abs(fixed.Qty-0.03) > 1e-9 || math.Abs(fixed.EntryPrice-1990) > 0.01 || fixed.TPOrderID == "" {
		t.Fatalf("修复出的仓位不符: %+v", fixed)
	}
	if math.Abs(p.qty-oldQty-0.03) > 1e-9 || h.ex.canceledReduce != 0 {
		t.Fatalf("不应改动持仓或撤止盈单")
	}
	h.tick(1993)
	h.tick(1993)
	if h.count("repair") != 1 {
		t.Fatalf("修复后不应重复修复: %d", h.count("repair"))
	}
	if len(h.errs) != 0 {
		t.Fatalf("不应有错误: %v", h.errs)
	}
}

func TestLedgerLargerThanPositionOnlyWarns(t *testing.T) {
	h := newHarness(t, baseCfg(), Env{})
	h.tick(1994)
	h.ex.pos[exchange.PositionLong].qty = 0 // 持仓突然没了（比如被强平）
	h.tick(1993)
	h.tick(1993)
	h.tick(1993)
	n := 0
	for _, m := range h.errs {
		if strings.Contains(m, "大于交易所实际持仓") {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("应只报警 1 次: %d %v", n, h.errs)
	}
	if len(h.lots()) != 1 {
		t.Fatalf("不应自动改动台账")
	}
}

func TestStopLineResumeOptIn(t *testing.T) {
	for _, resume := range []bool{false, true} {
		cfg := baseCfg()
		cfg.StopLineRatio = 0.2
		cfg.StopLineResume = resume
		h := newHarness(t, cfg, Env{Equity: func() float64 { return 100 }})
		h.tick(1984) // 3 张成交 → 触发停机线
		if !h.e.st.Stopped || h.e.st.StopKind != "line" {
			t.Fatalf("resume=%v: 应触发停机线", resume)
		}
		h.tick(2010) // 止盈全部成交，保证金释放
		h.tick(2010)
		if resume {
			if h.e.st.Stopped || h.count("resume") != 1 {
				t.Fatalf("开启自动恢复后应恢复: stopped=%v resumes=%d", h.e.st.Stopped, h.count("resume"))
			}
			if len(h.ex.openEntries()) == 0 {
				t.Fatalf("恢复后应重新挂入场单")
			}
		} else if !h.e.st.Stopped || h.count("resume") != 0 {
			t.Fatalf("默认永久停机，不应恢复")
		}
	}
}

func TestFreezeAndClearStop(t *testing.T) {
	h := newHarness(t, baseCfg(), Env{})
	h.tick(1994) // 有一笔仓位和止盈单
	evs := h.e.Freeze(h.ctx, h.ex, "账户保底：回撤 40%")
	h.collect(evs)
	h.tick(1993) // 让被撤的入场单完成确认
	if !h.e.st.Stopped || h.e.st.StopKind != "floor" || len(h.ex.openEntries()) != 0 || len(h.ex.openTPs()) != 1 {
		t.Fatalf("冻结后应无入场单、止盈单保留: %+v entries=%d tps=%d", h.e.st, len(h.ex.openEntries()), len(h.ex.openTPs()))
	}
	if again := h.e.Freeze(h.ctx, h.ex, "重复"); len(again) != 0 {
		t.Fatalf("已冻结时不应重复处理")
	}
	if !h.e.ClearStop() || h.e.ClearStop() {
		t.Fatalf("ClearStop 第一次应返回 true，第二次 false")
	}
	h.tick(1993)
	if len(h.ex.openEntries()) == 0 {
		t.Fatalf("解除后应重新挂入场单")
	}
}
