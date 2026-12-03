package rotating

import (
	"context"
	"fmt"
	"sort"
	"testing"
	"time"

	"gridbot/exchange"
	"gridbot/strategy"
)

// fakeEx 是测试用的确定性交易所：价格由测试驱动，限价单"触价即按挂单价成交"。
// 它故意比真实交易所更严格：非只减仓的限价单一旦越过市价就报错（说明策略挂出了吃单）。
type fakeEx struct {
	sym    string
	price  float64
	spread float64 // 卖一 = 价格 + spread（默认 0：买卖价相同）

	tick, qtyStep, minQty, minNotional float64
	maxLev                             float64

	nextID int
	orders map[string]*exchange.Order
	seq    []string // 订单创建顺序
	pos    map[exchange.PositionSide]*fpos

	// 统计，供测试断言
	marketableRejects int
	canceledReduce    int // 被撤销的只减仓单（止盈单）数量：应恒为 0
	canceledEntries   int
	placed            int
	lastLeverage      float64
}

type fpos struct{ qty, avg float64 }

func newFakeEx(sym string, price float64) *fakeEx {
	return &fakeEx{
		sym: sym, price: price, tick: 0.1, qtyStep: 0.001, minQty: 0.001, minNotional: 5, maxLev: 50,
		orders: map[string]*exchange.Order{},
		pos:    map[exchange.PositionSide]*fpos{exchange.PositionLong: {}, exchange.PositionShort: {}},
	}
}

func (f *fakeEx) Name() string { return "fake" }
func (f *fakeEx) GetTicker(ctx context.Context, symbol string) (*exchange.Ticker, error) {
	return &exchange.Ticker{Symbol: f.sym, Price: f.price, Bid: f.price, Ask: f.price + f.spread, Timestamp: time.Now()}, nil
}
func (f *fakeEx) GetKlines(ctx context.Context, symbol, interval string, limit int) ([]exchange.Kline, error) {
	return nil, nil
}
func (f *fakeEx) GetSymbolInfo(ctx context.Context, symbol string) (*exchange.SymbolInfo, error) {
	return &exchange.SymbolInfo{Symbol: f.sym, PricePrecision: 1, QuantityPrecision: 3, MinNotional: f.minNotional,
		MinQuantity: f.minQty, TickSize: f.tick, StepSize: f.qtyStep, MaxLeverage: f.maxLev}, nil
}
func (f *fakeEx) GetBalances(ctx context.Context) ([]exchange.Balance, error) { return nil, nil }
func (f *fakeEx) SetLeverage(ctx context.Context, symbol string, lev float64) error {
	f.lastLeverage = lev
	return nil
}

func (f *fakeEx) PlaceOrder(ctx context.Context, req exchange.OrderRequest) (*exchange.Order, error) {
	if req.Type != exchange.OrderTypeLimit {
		return nil, fmt.Errorf("fake: only limit orders")
	}
	if req.Quantity <= 0 || req.Price <= 0 {
		return nil, fmt.Errorf("fake: bad qty/price")
	}
	marketable := (req.Side == exchange.SideBuy && req.Price >= f.price+f.spread) || (req.Side == exchange.SideSell && req.Price <= f.price)
	if marketable && !req.ReduceOnly {
		f.marketableRejects++
		return nil, fmt.Errorf("fake: marketable entry order %s @ %v (price %v)", req.ClientOrderID, req.Price, f.price)
	}
	if req.ReduceOnly {
		p := f.pos[req.PositionSide]
		if req.Quantity > p.qty+1e-9 {
			return nil, fmt.Errorf("fake: reduce-only qty %v exceeds position %v", req.Quantity, p.qty)
		}
	}
	for _, o := range f.orders {
		if o.ClientOrderID == req.ClientOrderID && o.Status == exchange.OrderStatusNew {
			return nil, fmt.Errorf("fake: duplicate clientOrderId %s", req.ClientOrderID)
		}
	}
	f.nextID++
	id := fmt.Sprintf("O%d", f.nextID)
	o := &exchange.Order{
		ExchangeOrderID: id, ClientOrderID: req.ClientOrderID, Symbol: f.sym, Side: req.Side, PositionSide: req.PositionSide,
		Type: req.Type, Price: req.Price, Quantity: req.Quantity, Status: exchange.OrderStatusNew, CreatedAt: time.Now(),
	}
	f.orders[id] = o
	f.seq = append(f.seq, id)
	f.placed++
	if marketable { // 只减仓单越过市价：按挂单价立刻成交（模拟吃单）
		f.fill(o, req.ReduceOnly)
	}
	cp := *o
	return &cp, nil
}

func (f *fakeEx) CancelOrder(ctx context.Context, symbol, id string) error {
	o, ok := f.orders[id]
	if !ok || o.Status != exchange.OrderStatusNew {
		return exchange.ErrOrderNotFound
	}
	o.Status = exchange.OrderStatusCanceled
	if f.isReduce(o) {
		f.canceledReduce++
	} else {
		f.canceledEntries++
	}
	return nil
}

func (f *fakeEx) isReduce(o *exchange.Order) bool {
	return (o.PositionSide == exchange.PositionLong && o.Side == exchange.SideSell) ||
		(o.PositionSide == exchange.PositionShort && o.Side == exchange.SideBuy)
}

func (f *fakeEx) GetOpenOrders(ctx context.Context, symbol string) ([]exchange.Order, error) {
	var out []exchange.Order
	for _, id := range f.seq {
		if o := f.orders[id]; o.Status == exchange.OrderStatusNew {
			out = append(out, *o)
		}
	}
	return out, nil
}

func (f *fakeEx) GetOrder(ctx context.Context, symbol, id string) (*exchange.Order, error) {
	o, ok := f.orders[id]
	if !ok {
		return nil, exchange.ErrOrderNotFound
	}
	cp := *o
	return &cp, nil
}

func (f *fakeEx) GetPositions(ctx context.Context, symbol string) ([]exchange.Position, error) {
	var out []exchange.Position
	for side, p := range f.pos {
		if p.qty > 1e-12 {
			out = append(out, exchange.Position{Symbol: f.sym, PositionSide: side, Quantity: p.qty, EntryPrice: p.avg})
		}
	}
	return out, nil
}

func (f *fakeEx) fill(o *exchange.Order, reduce bool) {
	o.Status = exchange.OrderStatusFilled
	o.FilledQuantity = o.Quantity
	o.AvgFillPrice = o.Price
	p := f.pos[o.PositionSide]
	if reduce {
		p.qty -= o.Quantity
		if p.qty < 1e-12 {
			p.qty, p.avg = 0, 0
		}
		return
	}
	p.avg = (p.avg*p.qty + o.Price*o.Quantity) / (p.qty + o.Quantity)
	p.qty += o.Quantity
}

// SetPrice 移动价格，并按创建顺序成交所有被触到的限价单。
func (f *fakeEx) SetPrice(p float64) {
	f.price = p
	ids := append([]string(nil), f.seq...)
	for _, id := range ids {
		o := f.orders[id]
		if o.Status != exchange.OrderStatusNew {
			continue
		}
		hit := (o.Side == exchange.SideBuy && p <= o.Price+1e-9) || (o.Side == exchange.SideSell && p >= o.Price-1e-9)
		if hit {
			f.fill(o, f.isReduce(o))
		}
	}
}

// ---- 测试辅助 ----

func (f *fakeEx) open() []exchange.Order {
	o, _ := f.GetOpenOrders(context.Background(), f.sym)
	return o
}

// openEntries 返回挂着的入场单（非只减仓），按价格升序。
func (f *fakeEx) openEntries() []exchange.Order {
	var out []exchange.Order
	for _, o := range f.open() {
		if !f.isReduce(&o) {
			out = append(out, o)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Price < out[j].Price })
	return out
}

func (f *fakeEx) openTPs() []exchange.Order {
	var out []exchange.Order
	for _, o := range f.open() {
		if f.isReduce(&o) {
			out = append(out, o)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Price < out[j].Price })
	return out
}

func prices(os []exchange.Order) []float64 {
	var out []float64
	for _, o := range os {
		out = append(out, o.Price)
	}
	return out
}

func eqF(a, b []float64) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if d := a[i] - b[i]; d > 1e-6 || d < -1e-6 {
			return false
		}
	}
	return true
}

// harness 把引擎和假交易所绑在一起。
type harness struct {
	t    *testing.T
	e    *Engine
	ex   *fakeEx
	ctx  context.Context
	evs  []strategy.Event
	errs []string
}

func baseCfg() Config {
	return Config{
		Symbol: "ETHUSDC", Leverage: 10, StartDirection: "long", StepAbs: 5, AmountQuote: 60,
		BaseOrders: 6, RoundLimit: 20, ProfitTarget: 0, IdleReanchorGrids: -1, StopLineRatio: 0, MakerFeeRate: 0,
	}
}

func newHarness(t *testing.T, cfg Config, env Env) *harness {
	t.Helper()
	ex := newFakeEx(cfg.Symbol, 2000)
	h := &harness{t: t, e: New(cfg, env), ex: ex, ctx: context.Background()}
	evs, err := h.e.Initialize(h.ctx, ex)
	if err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	h.collect(evs)
	return h
}

func (h *harness) collect(evs []strategy.Event) {
	for _, ev := range evs {
		h.evs = append(h.evs, ev)
		if ev.Type == "error" {
			h.errs = append(h.errs, ev.Message)
		}
	}
}

// tick 先把价格移动到 p（交易所按触价成交挂单），再让策略跑一个周期。
func (h *harness) tick(p float64) {
	h.t.Helper()
	h.ex.SetPrice(p)
	evs, err := h.e.OnTick(h.ctx, h.ex)
	if err != nil {
		h.t.Fatalf("OnTick(%v): %v", p, err)
	}
	h.collect(evs)
}

func (h *harness) count(typ string) int {
	n := 0
	for _, ev := range h.evs {
		if ev.Type == typ {
			n++
		}
	}
	return n
}

func (h *harness) lots() []*Lot { return h.e.st.Lots }
