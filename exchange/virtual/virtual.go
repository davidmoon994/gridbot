// Package virtual 是"虚拟交易所 + 金库"：用币安的实时行情（或回放数据）驱动，
// 用虚拟资金撮合订单，订单永远不会发到真实交易所。
//
// 结构上的安全保证：Virtual 只持有只读的 MarketReader（行情、交易对规则），
// 拿不到真实适配器的下单方法，哪怕代码有 bug 也不可能发出真实订单。
//
// 模拟的内容（见《规格说明书》第 7 节）：
//   - 限价单成交口径：触价 / 穿价（默认，需成交价越过挂价至少 1 个最小变动价位）；
//   - 吃单（越过市价的限价单、市价单）：按最优买卖价 + 可配滑点成交，收 taker 费；
//   - 下单/撤单生效延迟（按行情事件时间，不依赖本机时钟）；
//   - 手续费（maker/taker）、资金费（标记价格流，按结算时间）；
//   - 双向全仓：多空保证金相加，浮盈亏两侧抵消，标记价格估值，维持保证金率强平；
//   - 交易对规则：价格/数量步长、最小下单量、最小名义价值、只减仓不得超过持仓。
//
// 已知简化：限价单成交不受成交量限制（一次触发就全部成交）；暂未实现"排队"口径。
package virtual

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sync"
	"time"

	"gridbot/exchange"
	"gridbot/marketdata"
)

// FillModel 是限价单成交口径。
type FillModel string

const (
	// FillTouch：成交价碰到挂价就成交（最乐观）。
	FillTouch FillModel = "touch"
	// FillTradeThrough：成交价要越过挂价至少 1 个最小变动价位才成交（默认，较保守）。
	FillTradeThrough FillModel = "trade_through"
)

// ErrLiquidated 账户已被强平，后续下单一律拒绝，需由管理员重置。
var ErrLiquidated = errors.New("virtual: 账户已被强平")

// MarketReader 是虚拟交易所唯一能触达真实交易所的通道：只读。
type MarketReader interface {
	GetTicker(ctx context.Context, symbol string) (*exchange.Ticker, error)
	GetKlines(ctx context.Context, symbol string, interval string, limit int) ([]exchange.Kline, error)
	GetSymbolInfo(ctx context.Context, symbol string) (*exchange.SymbolInfo, error)
}

// Config 是虚拟交易所/金库的参数。
type Config struct {
	Name       string  // exchange.Name() 的返回值，默认 "virtual"
	QuoteAsset string  // 计价/保证金币种，如 USDC、USDT
	Principal  float64 // 金库本金
	Leverage   float64 // 默认杠杆，默认 10

	FillModel          FillModel
	OrderLatency       time.Duration // 下单生效延迟（按行情事件时间）
	CancelLatency      time.Duration // 撤单生效延迟
	MakerFee, TakerFee float64
	MaintMarginRate    float64 // 维持保证金率，默认 0.5%
	LiquidationFeeRate float64 // 强平清算费率（占名义价值），默认 0；请按交易所实际设置
	TakerSlippageTicks int     // 吃单滑点（最小变动价位数）
	MergeProfit        bool    // 落袋利润是否并入容量口径的净值（默认否）
}

func (c Config) withDefaults() Config {
	if c.Name == "" {
		c.Name = "virtual"
	}
	if c.QuoteAsset == "" {
		c.QuoteAsset = "USDT"
	}
	if c.Leverage <= 0 {
		c.Leverage = 10
	}
	if c.FillModel == "" {
		c.FillModel = FillTradeThrough
	}
	if c.MaintMarginRate <= 0 {
		c.MaintMarginRate = 0.005
	}
	return c
}

// Hooks 是可选的回调，在持有内部锁的情况下调用：回调里不要调用 Virtual 的方法，
// 也不要调用策略引擎（引擎在自己的周期里会反过来调用 Virtual，会造成死锁）。
// 需要把资金费交给策略时，请用 DrainFunding 在 manager 的周期里转交。
type Hooks struct {
	OnFill        func(symbol string, o exchange.Order, fee, realizedPnL float64, maker bool)
	OnFunding     func(symbol string, amount float64)
	OnLiquidation func(symbol string, msg string)
	Log           func(kind, msg string)
}

type position struct{ qty, avg float64 }

type market struct {
	last, bid, ask, bidQty, askQty float64
	mark, fundingRate              float64
	nextFunding                    time.Time
	haveTrade, haveBook            bool
	lastTime                       time.Time
}

type vorder struct {
	exchange.Order
	activateAt time.Time
	active     bool
	cancelAt   time.Time // 非零：已请求撤单，到该时间才真正生效
	cancelReq  bool
	touched    bool // 已经记过一次"触价但未成交"
}

// Virtual 实现 exchange.Exchange。
type Virtual struct {
	mu    sync.Mutex
	cfg   Config
	rd    MarketReader
	hooks Hooks

	infos map[string]*exchange.SymbolInfo
	mk    map[string]*market
	clock time.Time

	nextID int
	orders map[string]*vorder
	seq    []string

	pos map[string]*[2]position // [0]=多 [1]=空
	lev map[string]float64

	principal                           float64
	wallet                              float64 // 本金 + 已实现盈亏 − 手续费 ± 资金费
	realizedGross, feesPaid, fundingNet float64
	banked                              float64
	liquidated                          bool
	stats                               Stats
	dataGap                             bool
	fundingDrain                        float64 // 自上次 DrainFunding 以来累计的资金费
}

// Stats 是模拟过程中的计数器，用于评估和排查。
type Stats struct {
	Fills, MakerFills, TakerFills int
	ClosingFills                  int // 平仓成交数（止盈趟数的口径，不同策略之间可比）
	Rejects                       int
	RejectsInsufficient           int // 其中因可用保证金不足被拒的次数
	AutoCanceledClosing           int // 因持仓不足被自动撤销的只减仓单（正常应为 0）
	Liquidations                  int
	DataGaps                      int
	TouchedNotFilled              int // 触价但按"穿价"口径没有成交的次数（成交乐观度的度量）
	FundingSettlements            int
}

// New 创建虚拟交易所。reader 通常是真实的币安适配器（只暴露只读接口）。
func New(cfg Config, reader MarketReader, hooks Hooks) *Virtual {
	cfg = cfg.withDefaults()
	return &Virtual{
		cfg: cfg, rd: reader, hooks: hooks,
		infos: map[string]*exchange.SymbolInfo{}, mk: map[string]*market{},
		orders: map[string]*vorder{}, pos: map[string]*[2]position{}, lev: map[string]float64{},
		principal: cfg.Principal, wallet: cfg.Principal,
	}
}

func (v *Virtual) Name() string { return v.cfg.Name }

func (v *Virtual) logf(kind, format string, a ...any) {
	if v.hooks.Log != nil {
		v.hooks.Log(kind, fmt.Sprintf(format, a...))
	}
}

func (v *Virtual) now() time.Time {
	if v.clock.IsZero() {
		return time.Now()
	}
	return v.clock
}

// ---- exchange.Exchange：读 ----

func (v *Virtual) GetTicker(ctx context.Context, symbol string) (*exchange.Ticker, error) {
	v.mu.Lock()
	m := v.mk[symbol]
	if m != nil && (m.haveTrade || m.haveBook) {
		tk := &exchange.Ticker{Symbol: symbol, Price: m.last, Bid: m.bid, Ask: m.ask, Timestamp: m.lastTime}
		if !m.haveTrade {
			tk.Price = (m.bid + m.ask) / 2
		}
		v.mu.Unlock()
		return tk, nil
	}
	v.mu.Unlock()
	return v.rd.GetTicker(ctx, symbol) // 还没有收到任何行情事件：用只读通道取一次
}

func (v *Virtual) GetKlines(ctx context.Context, symbol, interval string, limit int) ([]exchange.Kline, error) {
	return v.rd.GetKlines(ctx, symbol, interval, limit)
}

func (v *Virtual) GetSymbolInfo(ctx context.Context, symbol string) (*exchange.SymbolInfo, error) {
	return v.info(ctx, symbol)
}

func (v *Virtual) info(ctx context.Context, symbol string) (*exchange.SymbolInfo, error) {
	v.mu.Lock()
	if in, ok := v.infos[symbol]; ok {
		cp := *in
		v.mu.Unlock()
		return &cp, nil
	}
	v.mu.Unlock()
	in, err := v.rd.GetSymbolInfo(ctx, symbol)
	if err != nil {
		return nil, err
	}
	v.mu.Lock()
	v.infos[symbol] = in
	cp := *in
	v.mu.Unlock()
	return &cp, nil
}

func (v *Virtual) GetOpenOrders(ctx context.Context, symbol string) ([]exchange.Order, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	var out []exchange.Order
	for _, id := range v.seq {
		o := v.orders[id]
		if o.Status == exchange.OrderStatusNew && !o.cancelReq && (symbol == "" || o.Symbol == symbol) {
			out = append(out, o.Order)
		}
	}
	return out, nil
}

func (v *Virtual) GetOrder(ctx context.Context, symbol, id string) (*exchange.Order, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	o, ok := v.orders[id]
	if !ok {
		return nil, exchange.ErrOrderNotFound
	}
	cp := o.Order // 撤单请求处理中：对外仍是 New，直到真正生效或被成交
	return &cp, nil
}

func (v *Virtual) GetPositions(ctx context.Context, symbol string) ([]exchange.Position, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	var out []exchange.Position
	for sym, ps := range v.pos {
		if symbol != "" && sym != symbol {
			continue
		}
		ref := v.refPrice(sym)
		for i, side := range []exchange.PositionSide{exchange.PositionLong, exchange.PositionShort} {
			p := ps[i]
			if p.qty <= 1e-12 {
				continue
			}
			lev := v.leverageOf(sym)
			out = append(out, exchange.Position{
				Symbol: sym, PositionSide: side, Quantity: p.qty, EntryPrice: p.avg, MarkPrice: ref, Leverage: lev,
				MarginUsed: p.qty * ref / lev, UnrealizedPnL: v.unrealizedOf(side, p, ref),
				LiquidationPrice: v.liquidationPrice(sym),
			})
		}
	}
	return out, nil
}

func (v *Virtual) GetBalances(ctx context.Context) ([]exchange.Balance, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	return []exchange.Balance{{Asset: v.cfg.QuoteAsset, Available: v.availableLocked(), Total: v.equityLocked()}}, nil
}

func (v *Virtual) SetLeverage(ctx context.Context, symbol string, leverage float64) error {
	if leverage <= 0 {
		return errors.New("virtual: 杠杆必须 > 0")
	}
	in, err := v.info(ctx, symbol)
	if err != nil {
		return err
	}
	if in.MaxLeverage > 0 && leverage > in.MaxLeverage {
		return fmt.Errorf("virtual: 杠杆 %.0f 超过交易对最大杠杆 %.0f", leverage, in.MaxLeverage)
	}
	v.mu.Lock()
	v.lev[symbol] = leverage
	v.mu.Unlock()
	return nil
}

func (v *Virtual) leverageOf(symbol string) float64 {
	if l, ok := v.lev[symbol]; ok && l > 0 {
		return l
	}
	return v.cfg.Leverage
}

// ---- exchange.Exchange：写（全部落在虚拟账本，不会触达真实交易所） ----

func isClosing(side exchange.Side, ps exchange.PositionSide) bool {
	return (ps == exchange.PositionLong && side == exchange.SideSell) || (ps == exchange.PositionShort && side == exchange.SideBuy)
}

func (v *Virtual) PlaceOrder(ctx context.Context, req exchange.OrderRequest) (*exchange.Order, error) {
	in, err := v.info(ctx, req.Symbol)
	if err != nil {
		return nil, err
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.liquidated {
		return nil, ErrLiquidated
	}
	reject := func(format string, a ...any) (*exchange.Order, error) {
		v.stats.Rejects++
		return nil, fmt.Errorf("virtual: "+format, a...)
	}
	if req.PositionSide != exchange.PositionLong && req.PositionSide != exchange.PositionShort {
		return reject("双向持仓模式下必须指定 PositionSide")
	}
	if req.Side != exchange.SideBuy && req.Side != exchange.SideSell {
		return reject("非法的 Side %q", req.Side)
	}
	if req.Type != exchange.OrderTypeLimit && req.Type != exchange.OrderTypeMarket {
		return reject("非法的订单类型 %q", req.Type)
	}
	tick, step := tickOf(in), stepOf(in)
	// 和真实的币安适配器一致：下单前把价格、数量四舍五入到最小变动单位，再按取整后的值校验。
	// （旧策略算出的格线价格带很多位小数，依赖这一步取整。）
	if req.Type == exchange.OrderTypeLimit {
		if req.Price <= 0 {
			return reject("限价单价格必须 > 0")
		}
		req.Price = roundToUnit(req.Price, tick)
	}
	if req.Quantity <= 0 {
		return reject("数量必须 > 0")
	}
	req.Quantity = roundToUnit(req.Quantity, step)
	if req.Quantity < in.MinQuantity-1e-12 {
		return reject("数量 %v 低于最小下单量 %v", req.Quantity, in.MinQuantity)
	}
	closing := isClosing(req.Side, req.PositionSide)
	ref := v.refPrice(req.Symbol)
	px := req.Price
	if req.Type == exchange.OrderTypeMarket || px <= 0 {
		px = ref
	}
	if !closing && in.MinNotional > 0 && req.Quantity*px < in.MinNotional-1e-9 {
		return reject("名义价值 %.4f 低于最小名义价值 %.4f", req.Quantity*px, in.MinNotional)
	}
	for _, o := range v.orders {
		if o.ClientOrderID != "" && o.ClientOrderID == req.ClientOrderID && o.Status == exchange.OrderStatusNew {
			return reject("clientOrderId 重复: %s", req.ClientOrderID)
		}
	}
	idx := sideIdx(req.PositionSide)
	if closing {
		pending := 0.0
		for _, o := range v.orders {
			if o.Status == exchange.OrderStatusNew && o.Symbol == req.Symbol && o.PositionSide == req.PositionSide && isClosing(o.Side, o.PositionSide) {
				pending += o.Quantity
			}
		}
		have := 0.0
		if ps := v.pos[req.Symbol]; ps != nil {
			have = ps[idx].qty
		}
		if pending+req.Quantity > have+1e-9 {
			return reject("只减仓订单被拒绝：挂单数量 %.8g 将超过持仓 %.8g", pending+req.Quantity, have)
		}
	} else {
		need := req.Quantity * px / v.leverageOf(req.Symbol)
		if need > v.availableLocked()+1e-9 {
			v.stats.Rejects++
			v.stats.RejectsInsufficient++
			return nil, fmt.Errorf("%w: 需要保证金 %.4f，可用 %.4f", exchange.ErrInsufficientBalance, need, v.availableLocked())
		}
	}

	v.nextID++
	id := fmt.Sprintf("V%d", v.nextID)
	now := v.now()
	// 生效时间只用行情时钟：还没收到任何行情事件时（时钟为零），订单在第一个事件到达时立即生效。
	// 不能混用本机时钟，否则回放历史行情时（事件时间早于本机时间）订单永远不会生效。
	var activateAt time.Time
	if !v.clock.IsZero() {
		activateAt = v.clock.Add(v.cfg.OrderLatency)
	}
	o := &vorder{Order: exchange.Order{
		ExchangeOrderID: id, ClientOrderID: req.ClientOrderID, Symbol: req.Symbol, Side: req.Side, PositionSide: req.PositionSide,
		Type: req.Type, Price: req.Price, Quantity: req.Quantity, Status: exchange.OrderStatusNew, CreatedAt: now, UpdatedAt: now,
	}, activateAt: activateAt}
	v.orders[id] = o
	v.seq = append(v.seq, id)
	if v.cfg.OrderLatency <= 0 {
		v.activate(o, in)
	}
	cp := o.Order
	return &cp, nil
}

func (v *Virtual) CancelOrder(ctx context.Context, symbol, id string) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	o, ok := v.orders[id]
	if !ok || o.Status != exchange.OrderStatusNew {
		return exchange.ErrOrderNotFound
	}
	if o.cancelReq {
		return nil
	}
	o.cancelReq = true
	if !v.clock.IsZero() {
		o.cancelAt = v.clock.Add(v.cfg.CancelLatency) // 时钟为零时 cancelAt 保持零值：第一个事件到达时生效
	}
	if v.cfg.CancelLatency <= 0 {
		o.Status = exchange.OrderStatusCanceled
		o.UpdatedAt = v.now()
	}
	return nil
}

// ---- 小工具 ----

func sideIdx(ps exchange.PositionSide) int {
	if ps == exchange.PositionShort {
		return 1
	}
	return 0
}

func tickOf(in *exchange.SymbolInfo) float64 {
	if in.TickSize > 0 {
		return in.TickSize
	}
	return math.Pow(10, -float64(in.PricePrecision))
}

func stepOf(in *exchange.SymbolInfo) float64 {
	if in.StepSize > 0 {
		return in.StepSize
	}
	return math.Pow(10, -float64(in.QuantityPrecision))
}

// roundToUnit 四舍五入到 unit 的整数倍（与真实适配器的 roundToStep 相同）。
func roundToUnit(x, unit float64) float64 {
	if unit <= 0 {
		return x
	}
	return math.Round(math.Round(x/unit)*unit*1e8) / 1e8
}

// refPrice 是估值用的参考价：优先标记价格，其次最新成交价，再其次买卖中间价。
func (v *Virtual) refPrice(symbol string) float64 {
	m := v.mk[symbol]
	if m == nil {
		return 0
	}
	switch {
	case m.mark > 0:
		return m.mark
	case m.last > 0:
		return m.last
	case m.bid > 0 && m.ask > 0:
		return (m.bid + m.ask) / 2
	}
	return 0
}

// ---- 行情入口 ----

// Handle 处理一个行情事件。把它订阅到 marketdata.Hub 上即可。
func (v *Virtual) Handle(ev marketdata.Event) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if ev.Kind == marketdata.KindStatus {
		if !ev.Connected && !v.dataGap {
			v.dataGap = true
			v.stats.DataGaps++
			v.logf("data_gap", "行情中断：暂停撮合。%s", ev.Note)
		} else if ev.Connected && v.dataGap {
			v.dataGap = false
			v.logf("data_gap", "行情恢复：撮合继续（缺口期间被越过的挂单按首笔恢复后的成交价判断）")
		}
		return
	}
	if !ev.Time.IsZero() && ev.Time.After(v.clock) {
		v.clock = ev.Time
	}
	m := v.mk[ev.Symbol]
	if m == nil {
		m = &market{}
		v.mk[ev.Symbol] = m
	}
	m.lastTime = v.clock
	switch ev.Kind {
	case marketdata.KindBook:
		m.bid, m.ask, m.bidQty, m.askQty, m.haveBook = ev.Bid, ev.Ask, ev.BidQty, ev.AskQty, true
		v.advance(ev.Symbol)
	case marketdata.KindTrade:
		m.last, m.haveTrade = ev.Price, true
		v.onTrade(ev)
	case marketdata.KindMark:
		v.onMark(m, ev)
	}
}
