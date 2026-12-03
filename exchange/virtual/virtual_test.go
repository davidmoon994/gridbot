package virtual

import (
	"context"
	"errors"
	"math"
	"testing"
	"time"

	"gridbot/exchange"
	"gridbot/marketdata"
)

type stubReader struct{}

func (stubReader) GetTicker(ctx context.Context, symbol string) (*exchange.Ticker, error) {
	return &exchange.Ticker{Symbol: symbol, Price: 2000, Bid: 2000, Ask: 2000.1}, nil
}
func (stubReader) GetKlines(ctx context.Context, symbol, interval string, limit int) ([]exchange.Kline, error) {
	return nil, nil
}
func (stubReader) GetSymbolInfo(ctx context.Context, symbol string) (*exchange.SymbolInfo, error) {
	return &exchange.SymbolInfo{Symbol: symbol, PricePrecision: 1, QuantityPrecision: 3, MinNotional: 5, MinQuantity: 0.001,
		TickSize: 0.1, StepSize: 0.001, MaxLeverage: 50}, nil
}

const sym = "ETHUSDC"

var t0 = time.Date(2026, 11, 22, 0, 0, 0, 0, time.UTC)

type rig struct {
	t *testing.T
	v *Virtual
	c context.Context
}

func newRig(t *testing.T, cfg Config) *rig {
	t.Helper()
	if cfg.Principal == 0 {
		cfg.Principal = 1000
	}
	if cfg.QuoteAsset == "" {
		cfg.QuoteAsset = "USDC"
	}
	r := &rig{t: t, v: New(cfg, stubReader{}, Hooks{}), c: context.Background()}
	r.book(0, 2000, 2000.1)
	r.trade(0, 2000)
	return r
}

func (r *rig) book(ms int, bid, ask float64) {
	r.v.Handle(marketdata.Event{Kind: marketdata.KindBook, Symbol: sym, Time: t0.Add(time.Duration(ms) * time.Millisecond), Bid: bid, Ask: ask, BidQty: 5, AskQty: 5})
}
func (r *rig) trade(ms int, p float64) {
	r.v.Handle(marketdata.Event{Kind: marketdata.KindTrade, Symbol: sym, Time: t0.Add(time.Duration(ms) * time.Millisecond), Price: p, Qty: 1})
}
func (r *rig) mark(ms int, mark, rate float64, next time.Time) {
	r.v.Handle(marketdata.Event{Kind: marketdata.KindMark, Symbol: sym, Time: t0.Add(time.Duration(ms) * time.Millisecond), MarkPrice: mark, FundingRate: rate, NextFunding: next})
}

func (r *rig) place(side exchange.Side, ps exchange.PositionSide, typ exchange.OrderType, price, qty float64, cid string) (*exchange.Order, error) {
	return r.v.PlaceOrder(r.c, exchange.OrderRequest{Symbol: sym, Side: side, PositionSide: ps, Type: typ, Price: price, Quantity: qty, ClientOrderID: cid})
}

func (r *rig) buyLong(price, qty float64, cid string) *exchange.Order {
	r.t.Helper()
	o, err := r.place(exchange.SideBuy, exchange.PositionLong, exchange.OrderTypeLimit, price, qty, cid)
	if err != nil {
		r.t.Fatalf("下单失败: %v", err)
	}
	return o
}

func (r *rig) order(id string) exchange.Order {
	o, err := r.v.GetOrder(r.c, sym, id)
	if err != nil {
		r.t.Fatal(err)
	}
	return *o
}

func (r *rig) pos(side exchange.PositionSide) (qty, avg float64) {
	ps, _ := r.v.GetPositions(r.c, sym)
	for _, p := range ps {
		if p.PositionSide == side {
			return p.Quantity, p.EntryPrice
		}
	}
	return 0, 0
}

func near(a, b float64) bool { return math.Abs(a-b) < 1e-6 }

func TestTradeThroughNeedsOneTickBeyond(t *testing.T) {
	r := newRig(t, Config{MakerFee: 0.0002})
	o := r.buyLong(1995, 0.03, "a")
	r.trade(10, 1995.0) // 只是触价
	if r.order(o.ExchangeOrderID).Status != exchange.OrderStatusNew {
		t.Fatalf("穿价口径下触价不应成交")
	}
	if r.v.Stats().TouchedNotFilled != 1 {
		t.Fatalf("应记 1 次触价未成交")
	}
	r.trade(20, 1994.9) // 越过 1 个 tick
	got := r.order(o.ExchangeOrderID)
	if got.Status != exchange.OrderStatusFilled || !near(got.AvgFillPrice, 1995) {
		t.Fatalf("越过 1 tick 应按挂价成交: %+v", got)
	}
	q, avg := r.pos(exchange.PositionLong)
	if !near(q, 0.03) || !near(avg, 1995) {
		t.Fatalf("持仓 %v @ %v", q, avg)
	}
	a := r.v.Account()
	if !near(a.Fees, 0.0002*1995*0.03) || !near(a.Wallet, 1000-a.Fees) {
		t.Fatalf("手续费/钱包不符: %+v", a)
	}
}

func TestTouchModelFillsOnTouch(t *testing.T) {
	r := newRig(t, Config{FillModel: FillTouch})
	o := r.buyLong(1995, 0.03, "a")
	r.trade(10, 1995.0)
	if r.order(o.ExchangeOrderID).Status != exchange.OrderStatusFilled {
		t.Fatalf("触价口径下触价应成交")
	}
}

func TestOrderLatencyDelaysMatching(t *testing.T) {
	r := newRig(t, Config{OrderLatency: 200 * time.Millisecond})
	o := r.buyLong(1995, 0.03, "a")
	r.trade(100, 1990) // 订单还没生效
	r.trade(300, 1990) // 本事件让订单生效，但不参与这一笔成交
	if r.order(o.ExchangeOrderID).Status != exchange.OrderStatusNew {
		t.Fatalf("生效前后的成交都不应成交该单")
	}
	r.trade(400, 1990)
	if r.order(o.ExchangeOrderID).Status != exchange.OrderStatusFilled {
		t.Fatalf("生效后的下一笔成交应成交")
	}
}

func TestMarketableOrdersTakeLiquidity(t *testing.T) {
	r := newRig(t, Config{MakerFee: 0.0002, TakerFee: 0.0005, TakerSlippageTicks: 1})
	// 买入限价 2005 高于卖一 2000.1：按卖一 + 1 tick 吃单成交。
	o := r.buyLong(2005, 0.03, "a")
	got := r.order(o.ExchangeOrderID)
	if got.Status != exchange.OrderStatusFilled || !near(got.AvgFillPrice, 2000.2) {
		t.Fatalf("应按 2000.2 吃单成交: %+v", got)
	}
	if !near(r.v.Account().Fees, 0.0005*2000.2*0.03) {
		t.Fatalf("应收 taker 费: %v", r.v.Account().Fees)
	}
	// 卖出平多，限价 1990 低于买一 2000：按买一 − 1 tick = 1999.9 成交（价格改善）。
	s, err := r.place(exchange.SideSell, exchange.PositionLong, exchange.OrderTypeLimit, 1990, 0.03, "b")
	if err != nil {
		t.Fatal(err)
	}
	if g := r.order(s.ExchangeOrderID); g.Status != exchange.OrderStatusFilled || !near(g.AvgFillPrice, 1999.9) {
		t.Fatalf("平仓应按 1999.9 成交: %+v", g)
	}
	if q, _ := r.pos(exchange.PositionLong); q != 0 {
		t.Fatalf("应已平仓")
	}
}

func TestCancelLatencyRaceAndHiding(t *testing.T) {
	r := newRig(t, Config{CancelLatency: 300 * time.Millisecond})
	o := r.buyLong(1995, 0.03, "a")
	if err := r.v.CancelOrder(r.c, sym, o.ExchangeOrderID); err != nil {
		t.Fatal(err)
	}
	if open, _ := r.v.GetOpenOrders(r.c, sym); len(open) != 0 {
		t.Fatalf("撤单请求已受理的订单不应出现在挂单列表里")
	}
	if r.order(o.ExchangeOrderID).Status != exchange.OrderStatusNew {
		t.Fatalf("撤单生效前订单状态应仍为 new（可能在撤单前成交）")
	}
	r.trade(100, 1994) // 撤单生效前成交了：撤单竞争失败
	if r.order(o.ExchangeOrderID).Status != exchange.OrderStatusFilled {
		t.Fatalf("撤单生效前被打到应成交")
	}
	if q, _ := r.pos(exchange.PositionLong); !near(q, 0.03) {
		t.Fatalf("应有持仓")
	}
	// 另一张：撤单生效后不再成交。
	o2 := r.buyLong(1980, 0.03, "b")
	_ = r.v.CancelOrder(r.c, sym, o2.ExchangeOrderID)
	r.trade(500, 2000) // 事件时间越过撤单生效时间 → 撤销
	if r.order(o2.ExchangeOrderID).Status != exchange.OrderStatusCanceled {
		t.Fatalf("撤单应已生效")
	}
	r.trade(600, 1970)
	if r.order(o2.ExchangeOrderID).Status != exchange.OrderStatusCanceled {
		t.Fatalf("已撤销的订单不应成交")
	}
	if err := r.v.CancelOrder(r.c, sym, o2.ExchangeOrderID); !errors.Is(err, exchange.ErrOrderNotFound) {
		t.Fatalf("重复撤已结束的订单应返回 ErrOrderNotFound: %v", err)
	}
}

func TestClosingOrdersRealizePnLAndCannotExceedPosition(t *testing.T) {
	r := newRig(t, Config{MakerFee: 0.0002})
	r.buyLong(1995, 0.03, "a")
	r.trade(10, 1994.9)
	tp, err := r.place(exchange.SideSell, exchange.PositionLong, exchange.OrderTypeLimit, 2001, 0.03, "tp")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.place(exchange.SideSell, exchange.PositionLong, exchange.OrderTypeLimit, 2005, 0.001, "tp2"); err == nil {
		t.Fatalf("止盈总量超过持仓应被拒绝")
	}
	r.trade(20, 2001.1)
	if r.order(tp.ExchangeOrderID).Status != exchange.OrderStatusFilled {
		t.Fatalf("止盈应成交")
	}
	a := r.v.Account()
	wantNet := 6*0.03 - 0.0002*1995*0.03 - 0.0002*2001*0.03
	if !near(a.Wallet-a.Principal, wantNet) || !near(a.RealizedGross, 0.18) {
		t.Fatalf("已实现净盈亏 %v want %v; %+v", a.Wallet-a.Principal, wantNet, a)
	}
	if q, _ := r.pos(exchange.PositionLong); q != 0 {
		t.Fatalf("应已平仓")
	}
}

func TestMarginReservationAndInsufficientBalance(t *testing.T) {
	r := newRig(t, Config{Principal: 10, Leverage: 10})
	r.buyLong(1990, 0.03, "a") // 名义 59.7，保证金 5.97
	if a := r.v.Account(); !near(a.ReservedMargin, 0.03*1990/10) {
		t.Fatalf("应预留保证金: %+v", a)
	}
	_, err := r.place(exchange.SideBuy, exchange.PositionLong, exchange.OrderTypeLimit, 1980, 0.03, "b")
	if !errors.Is(err, exchange.ErrInsufficientBalance) {
		t.Fatalf("第二张应因可用保证金不足被拒: %v", err)
	}
}

func TestHedgeMarginAddsAndPnLOffsets(t *testing.T) {
	r := newRig(t, Config{Leverage: 10})
	r.buyLong(1999, 0.1, "l")
	if _, err := r.place(exchange.SideSell, exchange.PositionShort, exchange.OrderTypeLimit, 2001, 0.1, "s"); err != nil {
		t.Fatal(err)
	}
	r.trade(10, 1998.9) // 多单成交 @1999
	r.trade(20, 2001.1) // 空单成交 @2001
	a := r.v.Account()
	wantUsed := 2 * 0.1 * r.v.refPrice(sym) / 10
	if !near(a.UsedMargin, wantUsed) {
		t.Fatalf("双向持仓保证金应相加: %v want %v", a.UsedMargin, wantUsed)
	}
	r.trade(30, 2100) // 单边大涨：多赚空亏，对冲后净值变化很小
	r.mark(31, 2100, 0, time.Time{})
	a2 := r.v.Account()
	// 多头浮盈 (2100-1999)*0.1=10.1，空头浮亏 (2001-2100)*0.1=-9.9，净 +0.2
	if !near(a2.Unrealized, 0.2) {
		t.Fatalf("对冲后浮盈亏应约为 +0.2: %v", a2.Unrealized)
	}
}

func TestFundingSettlement(t *testing.T) {
	r := newRig(t, Config{})
	r.buyLong(1995, 0.1, "l")
	r.trade(10, 1994.9)
	next1 := t0.Add(8 * time.Hour)
	r.mark(20, 2000, 0.0001, next1) // 第一次出现结算时间，只登记
	w0 := r.v.Account().Wallet
	r.mark(30, 2000, 0.0001, next1.Add(8*time.Hour)) // 结算时间翻页 → 结算上一期
	w1 := r.v.Account().Wallet
	if !near(w1-w0, -0.1*2000*0.0001) {
		t.Fatalf("多头在正费率下应付 %v, 实际 %v", 0.1*2000*0.0001, w0-w1)
	}
	if r.v.Stats().FundingSettlements != 1 || !near(r.v.Account().Funding, -0.02) {
		t.Fatalf("资金费记录不符: %+v", r.v.Account())
	}
}

func TestLiquidation(t *testing.T) {
	r := newRig(t, Config{Principal: 100, Leverage: 10, MaintMarginRate: 0.005})
	r.buyLong(1999, 0.4, "l") // 名义约 800，保证金约 80
	r.trade(10, 1998.9)
	if r.v.Liquidated() {
		t.Fatalf("不应立即强平")
	}
	open := r.buyLong(1700, 0.003, "far") // 一张远处挂单，强平时应被撤销
	for p, ms := 1990.0, 20; p > 1500; p, ms = p-10, ms+10 {
		r.trade(ms, p)
		if r.v.Liquidated() {
			break
		}
	}
	if !r.v.Liquidated() {
		t.Fatalf("价格大跌后应被强平")
	}
	a := r.v.Account()
	if q, _ := r.pos(exchange.PositionLong); q != 0 || a.Wallet < 0 || a.Wallet > 5 {
		t.Fatalf("强平后应无持仓且钱包接近 0: wallet=%v", a.Wallet)
	}
	if r.order(open.ExchangeOrderID).Status != exchange.OrderStatusCanceled {
		t.Fatalf("强平后挂单应被撤销")
	}
	if _, err := r.place(exchange.SideBuy, exchange.PositionLong, exchange.OrderTypeLimit, 1400, 0.001, "x"); !errors.Is(err, ErrLiquidated) {
		t.Fatalf("强平后下单应被拒: %v", err)
	}
	if r.v.Stats().Liquidations != 1 {
		t.Fatalf("应记 1 次强平")
	}
}

func TestExchangeRulesValidation(t *testing.T) {
	r := newRig(t, Config{})
	cases := []struct {
		name  string
		price float64
		qty   float64
		ps    exchange.PositionSide
	}{
		{"数量取整后低于最小下单量", 1995, 0.0004, exchange.PositionLong},
		{"名义价值低于最小值", 2000, 0.001, exchange.PositionLong}, // 2 < 5
		{"缺少持仓方向", 1995, 0.03, ""},
	}
	for _, c := range cases {
		if _, err := r.place(exchange.SideBuy, c.ps, exchange.OrderTypeLimit, c.price, c.qty, "x-"+c.name); err == nil {
			t.Errorf("%s: 应被拒绝", c.name)
		}
	}
	r.buyLong(1990, 0.03, "dup")
	if _, err := r.place(exchange.SideBuy, exchange.PositionLong, exchange.OrderTypeLimit, 1985, 0.03, "dup"); err == nil {
		t.Errorf("clientOrderId 重复应被拒绝")
	}
	if r.v.Stats().Rejects < 4 {
		t.Errorf("拒单计数偏少: %d", r.v.Stats().Rejects)
	}
	if err := r.v.SetLeverage(r.c, sym, 100); err == nil {
		t.Errorf("超过最大杠杆应报错")
	}
}

func TestDataGapAccounting(t *testing.T) {
	r := newRig(t, Config{})
	o := r.buyLong(1995, 0.03, "a")
	r.v.Handle(marketdata.Event{Kind: marketdata.KindStatus, Time: t0.Add(time.Second), Connected: false, Note: "ws closed"})
	r.v.Handle(marketdata.Event{Kind: marketdata.KindStatus, Time: t0.Add(5 * time.Second), Connected: true})
	if r.v.Stats().DataGaps != 1 {
		t.Fatalf("应记 1 次数据缺口")
	}
	r.trade(6000, 1990) // 恢复后首笔成交越过挂价 → 成交
	if r.order(o.ExchangeOrderID).Status != exchange.OrderStatusFilled {
		t.Fatalf("恢复后应继续撮合")
	}
}

func TestCapacityEquityAndBanked(t *testing.T) {
	for _, merge := range []bool{false, true} {
		r := newRig(t, Config{MergeProfit: merge})
		r.buyLong(1995, 0.1, "a")
		r.trade(10, 1994.9)
		_, _ = r.place(exchange.SideSell, exchange.PositionLong, exchange.OrderTypeLimit, 2001, 0.1, "tp")
		r.trade(20, 2001.1) // 赚 0.6
		r.v.SetBanked(0.6)
		a := r.v.Account()
		want := 1000.0 + 0.6 // 并入：容量含已落袋利润；不并入：容量回到本金
		if !merge {
			want = 1000.0
		}
		if !near(a.CapacityEquity, want) || !near(a.Equity, 1000.6) {
			t.Fatalf("merge=%v 容量净值 %v want %v, 净值 %v", merge, a.CapacityEquity, want, a.Equity)
		}
	}
}

func TestAdjustPrincipal(t *testing.T) {
	r := newRig(t, Config{})
	if err := r.v.Adjust(500); err != nil {
		t.Fatal(err)
	}
	if a := r.v.Account(); !near(a.Principal, 1500) || !near(a.Equity, 1500) {
		t.Fatalf("增加本金后: %+v", a)
	}
	if err := r.v.Adjust(-2000); err == nil {
		t.Fatalf("调整到非正本金应被拒绝")
	}
}

func TestSnapshotRestoreRoundTrip(t *testing.T) {
	r := newRig(t, Config{MakerFee: 0.0002})
	r.buyLong(1995, 0.03, "a")
	r.trade(10, 1994.9)
	_, _ = r.place(exchange.SideSell, exchange.PositionLong, exchange.OrderTypeLimit, 2001, 0.03, "tp")
	r.buyLong(1980, 0.03, "pending")
	r.mark(20, 2000, 0.0001, t0.Add(8*time.Hour))
	snap := r.v.Snapshot()

	v2 := New(Config{Principal: 1, QuoteAsset: "USDC", MakerFee: 0.0002}, stubReader{}, Hooks{})
	v2.Restore(snap)
	a1, a2 := r.v.Account(), v2.Account()
	if a1 != a2 {
		t.Fatalf("恢复后账户不一致:\n%+v\n%+v", a1, a2)
	}
	o1, _ := r.v.GetOpenOrders(r.c, sym)
	o2, _ := v2.GetOpenOrders(r.c, sym)
	if len(o1) != len(o2) || len(o1) != 2 {
		t.Fatalf("挂单数不一致: %d vs %d", len(o1), len(o2))
	}
	// 恢复后继续撮合：止盈应成交。
	v2.Handle(marketdata.Event{Kind: marketdata.KindTrade, Symbol: sym, Time: t0.Add(time.Minute), Price: 2001.1})
	if q := v2.Account().RealizedGross; !near(q, 0.18) {
		t.Fatalf("恢复后止盈应成交: realized=%v", q)
	}
}

func TestAccountingIdentity(t *testing.T) {
	r := newRig(t, Config{MakerFee: 0.0002, TakerFee: 0.0005})
	r.buyLong(1995, 0.1, "a")
	r.trade(10, 1994.9)
	_, _ = r.place(exchange.SideSell, exchange.PositionShort, exchange.OrderTypeLimit, 2010, 0.05, "s")
	r.trade(20, 2010.1)
	r.mark(30, 2003, 0.0002, t0.Add(8*time.Hour))
	r.mark(40, 2004, 0.0002, t0.Add(16*time.Hour))
	a := r.v.Account()
	want := a.Principal + a.RealizedGross - a.Fees + a.Funding + a.Unrealized
	if !near(a.Equity, want) {
		t.Fatalf("净值恒等式不成立: equity=%v want=%v", a.Equity, want)
	}
}

// 回放历史行情时，事件时间早于本机时间：行情开始之前下的单必须在第一个事件到达时就生效。
func TestOrdersPlacedBeforeFirstEventActivateOnReplay(t *testing.T) {
	v := New(Config{Principal: 1000, QuoteAsset: "USDC", OrderLatency: 200 * time.Millisecond, CancelLatency: 200 * time.Millisecond}, stubReader{}, Hooks{})
	ctx := context.Background()
	o, err := v.PlaceOrder(ctx, exchange.OrderRequest{Symbol: sym, Side: exchange.SideBuy, PositionSide: exchange.PositionLong,
		Type: exchange.OrderTypeLimit, Price: 1995, Quantity: 0.03, ClientOrderID: "early"})
	if err != nil {
		t.Fatal(err)
	}
	past := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC) // 远早于本机时间
	v.Handle(marketdata.Event{Kind: marketdata.KindBook, Symbol: sym, Time: past, Bid: 2000, Ask: 2000.1})
	v.Handle(marketdata.Event{Kind: marketdata.KindTrade, Symbol: sym, Time: past.Add(time.Second), Price: 1994.9})
	got, _ := v.GetOrder(ctx, sym, o.ExchangeOrderID)
	if got.Status != exchange.OrderStatusFilled {
		t.Fatalf("历史事件时间下，行情开始前的挂单应能成交: %+v", got)
	}
	// 撤单同理
	o2, _ := v.PlaceOrder(ctx, exchange.OrderRequest{Symbol: sym, Side: exchange.SideBuy, PositionSide: exchange.PositionLong,
		Type: exchange.OrderTypeLimit, Price: 1900, Quantity: 0.03, ClientOrderID: "early2"})
	_ = v.CancelOrder(ctx, sym, o2.ExchangeOrderID)
	v.Handle(marketdata.Event{Kind: marketdata.KindTrade, Symbol: sym, Time: past.Add(2 * time.Second), Price: 2000})
	if g, _ := v.GetOrder(ctx, sym, o2.ExchangeOrderID); g.Status != exchange.OrderStatusCanceled {
		t.Fatalf("撤单应已生效: %+v", g)
	}
}

// 与真实适配器一致：价格、数量先四舍五入到最小变动单位，再下单。
func TestPriceAndQuantityAreRoundedLikeTheAdapter(t *testing.T) {
	r := newRig(t, Config{})
	o, err := r.place(exchange.SideBuy, exchange.PositionLong, exchange.OrderTypeLimit, 1991.1878, 0.0306, "round")
	if err != nil {
		t.Fatal(err)
	}
	if !near(o.Price, 1991.2) || !near(o.Quantity, 0.031) {
		t.Fatalf("应取整为 1991.2 / 0.031: %+v", o)
	}
	got := r.order(o.ExchangeOrderID)
	if !near(got.Price, 1991.2) || !near(got.Quantity, 0.031) {
		t.Fatalf("存储的订单应是取整后的值: %+v", got)
	}
}
