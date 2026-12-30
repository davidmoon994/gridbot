package rotating

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"sync"
	"time"

	"gridbot/exchange"
	"gridbot/strategy"
)

// Env 是策略运行所需的外部依赖（不参与序列化）。
type Env struct {
	// Equity 返回当前金库净值（计价货币）。nil 或返回 <=0 时停机线检查被跳过。
	Equity func() float64
	// FundingRate 返回当前资金费率（正数=多头付费给空头）。仅用于 start_direction=auto。
	FundingRate func() (rate float64, ok bool)
	// Now 返回当前时间，测试时可替换。
	Now func() time.Time
	// Capital 是分配给本机器人的资金（计价货币）。真实账号没有“金库”，没设置 Equity 时，
	// 引擎用它按自己的台账算容量口径净值：Capital + 已实现净盈亏 − 已落袋利润 + 浮盈亏。
	// 在引擎内部算，是因为 Equity 回调是在引擎持锁时调用的，回调里不能再读引擎状态。
	Capital float64
	// MergeProfit 为 true 时，落袋利润也计入容量口径净值（复利）。
	MergeProfit bool
}

func (v Env) now() time.Time {
	if v.Now != nil {
		return v.Now()
	}
	return time.Now()
}

// Engine 是 rotating_grid 的运行时状态机。实现 strategy.Strategy。
type Engine struct {
	mu   sync.Mutex
	cfg  Config
	env  Env
	st   State
	info *exchange.SymbolInfo

	// 持仓对账的防抖计数（只在运行时有效，不持久化）：持仓与台账不一致必须连续出现 2 个周期才处理，
	// 避免把"刚成交、下个周期才记账"的正常瞬间误判成裸仓。
	gapTicks    [2]int
	warnedExtra [2]bool
}

var _ strategy.Strategy = (*Engine)(nil)

// New 创建引擎。cfg 会先补默认值；参数合法性由调用方通过 cfg.Validate() 保证。
func New(cfg Config, env Env) *Engine {
	return &Engine{cfg: cfg.WithDefaults(), env: env}
}

// ---- strategy.Strategy ----

func (e *Engine) Type() string {
	if e.cfg.ShortOnly {
		return TypeShortOnlyGrid
	}
	return TypeRotatingGrid
}

// StopLossPct：本策略没有强制止损。
func (e *Engine) StopLossPct() float64 {
	if e.cfg.ShortOnly {
		return e.cfg.StopLossPct
	}
	return 0
}

func (e *Engine) Initialize(ctx context.Context, ex exchange.Exchange) ([]strategy.Event, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.initializeLocked(ctx, ex)
}

func (e *Engine) OnTick(ctx context.Context, ex exchange.Exchange) ([]strategy.Event, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.st.Initialized {
		return e.initializeLocked(ctx, ex)
	}
	var evs []strategy.Event

	tk, err := ex.GetTicker(ctx, e.cfg.Symbol)
	if err != nil {
		return nil, fmt.Errorf("rotating: 获取行情失败: %w", err)
	}
	if tk.Price <= 0 {
		return nil, errors.New("rotating: 行情价格无效")
	}
	open, err := ex.GetOpenOrders(ctx, e.cfg.Symbol)
	if err != nil {
		return nil, fmt.Errorf("rotating: 获取挂单失败: %w", err)
	}
	openByID := make(map[string]exchange.Order, len(open))
	for _, o := range open {
		openByID[o.ExchangeOrderID] = o
	}

	// 先处理止盈成交，再处理入场成交（与参考模拟器的顺序一致）。
	e.detectTPFills(ctx, ex, openByID, &evs)
	e.detectEntryFills(ctx, ex, openByID, tk, &evs)
	if e.cfg.ShortOnly {
		e.applyShortStops(ctx, ex, tk.Price, openByID, &evs)
	}
	e.repairNakedPositions(ctx, ex, &evs)
	e.ensureTPs(ctx, ex, tk, &evs)
	e.applyTriggers(tk.Price, &evs)
	e.applyStopLine(ctx, ex, tk.Price, &evs)
	e.syncLadder(ctx, ex, tk, &evs)
	return evs, nil
}

// ForceReset 撤掉所有入场单并把 P0 重置到当前价；止盈单保留（规格：止盈单永不自动撤销）。
func (e *Engine) ForceReset(ctx context.Context, ex exchange.Exchange) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	tk, err := ex.GetTicker(ctx, e.cfg.Symbol)
	if err != nil {
		return err
	}
	var evs []strategy.Event
	e.cancelAllEntries(ctx, ex, &evs)
	e.st.Anchor = e.anchorFor(e.st.Dir, tk.Price)
	return nil
}

// ResetPositionSide：本策略没有强制止损，风控不会走到这里；保持空实现。
func (e *Engine) ResetPositionSide(ctx context.Context, ex exchange.Exchange, posSide exchange.PositionSide) []strategy.Event {
	return nil
}

// PositionSummary 返回多头数量减空头数量（净数量，可为负）和该净方向的持仓均价。
// 仅用于现货口径的兜底显示；本策略只支持合约。
func (e *Engine) PositionSummary() (qty, avgEntryPrice float64) {
	e.mu.Lock()
	defer e.mu.Unlock()
	var lq, ls, lv, sv float64
	for _, l := range e.st.Lots {
		if l.Dir == DirLong {
			lq += l.Qty
			lv += l.Qty * l.EntryPrice
		} else {
			ls += l.Qty
			sv += l.Qty * l.EntryPrice
		}
	}
	net := lq - ls
	switch {
	case net > 0 && lq > 0:
		return net, lv / lq
	case net < 0 && ls > 0:
		return net, sv / ls
	}
	return net, 0
}

// AddRealizedPnL / SeedRealizedPnL：manager 记账用。
func (e *Engine) AddRealizedPnL(delta float64) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.st.RealizedNet += delta
}

func (e *Engine) SeedRealizedPnL(v float64) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.st.RealizedNet = v
}

// AddFunding 记入一笔资金费（delta<0 表示支出）。它同时影响纯利润计数。
func (e *Engine) AddFunding(delta float64) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.st.RealizedNet += delta
	e.st.Profit += delta
}

func (e *Engine) Core(price float64) strategy.Core {
	e.mu.Lock()
	defer e.mu.Unlock()
	var unreal, notional float64
	for _, l := range e.st.Lots {
		if l.Dir == DirLong {
			unreal += (price - l.EntryPrice) * l.Qty
		} else {
			unreal += (l.EntryPrice - price) * l.Qty
		}
		notional += l.Qty * price
	}
	return strategy.Core{RealizedPnL: e.st.RealizedNet, UnrealizedPnL: unreal, TotalPositionQuote: notional}
}

// ---- 状态导出/恢复 ----

func (e *Engine) ExportState() ([]byte, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return json.Marshal(e.st)
}

func (e *Engine) ImportState(b []byte) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	var st State
	if err := json.Unmarshal(b, &st); err != nil {
		return err
	}
	e.st = st
	return nil
}

// ---- 初始化 ----

func (e *Engine) initializeLocked(ctx context.Context, ex exchange.Exchange) ([]strategy.Event, error) {
	if err := e.cfg.Validate(); err != nil {
		return nil, err
	}
	info, err := ex.GetSymbolInfo(ctx, e.cfg.Symbol)
	if err != nil {
		return nil, fmt.Errorf("rotating: 获取交易对规则失败: %w", err)
	}
	e.info = info
	if info.MaxLeverage > 0 && e.cfg.Leverage > info.MaxLeverage {
		return nil, fmt.Errorf("rotating: 杠杆 %.0f 超过交易对最大杠杆 %.0f", e.cfg.Leverage, info.MaxLeverage)
	}
	tk, err := ex.GetTicker(ctx, e.cfg.Symbol)
	if err != nil {
		return nil, fmt.Errorf("rotating: 获取行情失败: %w", err)
	}
	if tk.Price <= 0 {
		return nil, errors.New("rotating: 行情价格无效")
	}
	if err := ex.SetLeverage(ctx, e.cfg.Symbol, e.cfg.Leverage); err != nil {
		return nil, fmt.Errorf("rotating: 设置杠杆失败: %w", err)
	}

	var evs []strategy.Event
	if !e.st.Initialized {
		step, qty, err := e.cfg.resolve(info, tk.Price)
		if err != nil {
			return nil, err
		}
		tick := info.TickSize
		if tick <= 0 {
			tick = math.Pow(10, -float64(info.PricePrecision))
		}
		e.st.Origin = round8(math.Round(tk.Price/tick) * tick)
		e.st.Step = step
		e.st.Qty = qty
		e.st.Dir = e.pickStartDirection()
		e.st.Anchor = e.anchorFor(e.st.Dir, tk.Price)
		e.st.Initialized = true
		evs = append(evs, e.ev("init", fmt.Sprintf("初始化：起始价 %.8g，步长 %.8g，每单数量 %.8g，方向 %s，基础单 %d，每轮 %d",
			e.st.Origin, e.st.Step, e.st.Qty, e.st.Dir, e.cfg.BaseOrders, e.cfg.RoundLimit)))
	} else {
		evs = append(evs, e.ev("init", "从已保存的状态恢复运行"))
	}
	e.reconcile(ctx, ex, &evs)
	e.syncLadder(ctx, ex, tk, &evs)
	return evs, nil
}

func (e *Engine) pickStartDirection() Direction {
	switch e.cfg.StartDirection {
	case "long":
		return DirLong
	case "short":
		return DirShort
	}
	// auto：收资金费的一方先开（资金费率为正，空头收费 → 先做空）；拿不到或接近 0 时先做多。
	if e.env.FundingRate != nil {
		if r, ok := e.env.FundingRate(); ok && r > 1e-9 {
			return DirShort
		}
	}
	return DirLong
}

// reconcile 把交易所上带 rg 前缀的挂单和台账对账：
//   - 台账里的止盈单/入场单已不在交易所 → 在后续的成交检测里处理；
//   - 交易所上有、台账里没有的止盈单 → 按订单价格和数量补记成"遗留仓位"；
//   - 交易所上有、台账里没有的入场单 → 撤掉（由 syncLadder 重新挂）。
func (e *Engine) reconcile(ctx context.Context, ex exchange.Exchange, evs *[]strategy.Event) {
	open, err := ex.GetOpenOrders(ctx, e.cfg.Symbol)
	if err != nil {
		*evs = append(*evs, e.ev("error", "对账时获取挂单失败: "+err.Error()))
		return
	}
	knownTP := map[string]bool{}
	for _, l := range e.st.Lots {
		if l.TPOrderID != "" {
			knownTP[l.TPOrderID] = true
		}
	}
	knownEntry := map[string]bool{}
	for _, en := range e.st.Entries {
		knownEntry[en.OrderID] = true
	}
	for _, o := range open {
		pfx := e.idPrefix()
		if !strings.HasPrefix(o.ClientOrderID, pfx) {
			continue
		}
		if len(o.ClientOrderID) < len(pfx)+2 {
			continue
		}
		switch o.ClientOrderID[len(pfx)] {
		case 'T':
			if knownTP[o.ExchangeOrderID] {
				continue
			}
			dir := DirLong
			entry := o.Price - e.st.Step
			if o.PositionSide == exchange.PositionShort {
				dir = DirShort
				entry = o.Price + e.st.Step
				if e.cfg.ShortOnly && e.cfg.TakeProfitPct > 0 {
					entry = o.Price / (1 - e.cfg.TakeProfitPct/100)
				}
			}
			slot := e.idxFloor(entry + e.st.Step/2)
			e.st.Lots = append(e.st.Lots, &Lot{
				ID: fmt.Sprintf("adopt%d", e.nextSeq()), Dir: dir, Slot: slot, Qty: o.Quantity,
				EntryPrice: round8(entry), TPPrice: o.Price, Round: -1,
				TPClientID: o.ClientOrderID, TPOrderID: o.ExchangeOrderID, OpenedAt: e.env.now(),
			})
			*evs = append(*evs, e.ev("info", fmt.Sprintf("对账：认领遗留止盈单 %s @ %.8g", o.ClientOrderID, o.Price)))
		case 'E':
			if knownEntry[o.ExchangeOrderID] {
				continue
			}
			if err := ex.CancelOrder(ctx, e.cfg.Symbol, o.ExchangeOrderID); err != nil {
				*evs = append(*evs, e.ev("error", "对账撤销未登记入场单失败: "+err.Error()))
			}
		}
	}
}

// ---- 成交检测 ----

func (e *Engine) detectTPFills(ctx context.Context, ex exchange.Exchange, openByID map[string]exchange.Order, evs *[]strategy.Event) {
	kept := e.st.Lots[:0]
	for _, l := range e.st.Lots {
		if l.TPOrderID == "" {
			kept = append(kept, l)
			continue
		}
		if _, still := openByID[l.TPOrderID]; still {
			kept = append(kept, l)
			continue
		}
		o, err := ex.GetOrder(ctx, e.cfg.Symbol, l.TPOrderID)
		if err != nil {
			if errors.Is(err, exchange.ErrOrderNotFound) {
				*evs = append(*evs, e.ev("error", fmt.Sprintf("止盈单 %s 在交易所找不到，将重新挂出", l.TPClientID)))
				l.TPOrderID = ""
				kept = append(kept, l)
				continue
			}
			*evs = append(*evs, e.ev("error", "查询止盈单失败: "+err.Error()))
			kept = append(kept, l)
			continue
		}
		switch o.Status {
		case exchange.OrderStatusFilled:
			exit := o.AvgFillPrice
			if exit <= 0 {
				exit = o.Price
			}
			e.closeLot(l, exit, evs)
		case exchange.OrderStatusCanceled, exchange.OrderStatusRejected:
			*evs = append(*evs, e.ev("error", fmt.Sprintf("止盈单 %s 被撤销/拒绝，将重新挂出", l.TPClientID)))
			l.TPOrderID = ""
			kept = append(kept, l)
		default:
			kept = append(kept, l)
		}
	}
	e.st.Lots = kept
}

func (e *Engine) closeLot(l *Lot, exit float64, evs *[]strategy.Event) {
	e.closeLotWithFee(l, exit, e.cfg.MakerFeeRate, "take_profit", evs)
}

func (e *Engine) closeLotWithFee(l *Lot, exit, feeRate float64, eventType string, evs *[]strategy.Event) {
	var gross float64
	if l.Dir == DirLong {
		gross = (exit - l.EntryPrice) * l.Qty
	} else {
		gross = (l.EntryPrice - exit) * l.Qty
	}
	fee := feeRate * (l.EntryPrice + exit) * l.Qty
	net := gross - fee
	e.st.Fees += fee
	e.st.Profit += net
	e.st.RealizedNet += net
	e.st.Trips++
	verb := "止盈"
	if eventType == "stop_loss" {
		verb = "止损"
	}
	*evs = append(*evs, e.ev(eventType, fmt.Sprintf("%s %s 格位%d：入场 %.8g → 出场 %.8g，数量 %.8g，净利 %.6f", verb, l.Dir, l.Slot, l.EntryPrice, exit, l.Qty, net)))
}

func (e *Engine) detectEntryFills(ctx context.Context, ex exchange.Exchange, openByID map[string]exchange.Order, tk *exchange.Ticker, evs *[]strategy.Event) {
	kept := e.st.Entries[:0]
	for _, en := range e.st.Entries {
		if _, still := openByID[en.OrderID]; still {
			kept = append(kept, en)
			continue
		}
		o, err := ex.GetOrder(ctx, e.cfg.Symbol, en.OrderID)
		if err != nil {
			if errors.Is(err, exchange.ErrOrderNotFound) {
				continue // 订单已不存在：丢弃登记
			}
			*evs = append(*evs, e.ev("error", "查询入场单失败: "+err.Error()))
			kept = append(kept, en)
			continue
		}
		switch {
		case o.Status == exchange.OrderStatusFilled || o.FilledQuantity > 0:
			qty := o.FilledQuantity
			if qty <= 0 {
				qty = en.Qty
			}
			px := o.AvgFillPrice
			if px <= 0 {
				px = en.Price
			}
			e.openLot(en, qty, px, evs)
		case o.Status == exchange.OrderStatusCanceled || o.Status == exchange.OrderStatusRejected:
			// 没成交就被撤了：直接丢弃登记
		default:
			kept = append(kept, en)
		}
	}
	e.st.Entries = kept
}

func (e *Engine) openLot(en *Entry, qty, entryPrice float64, evs *[]strategy.Event) {
	tpSlot := en.Slot + 1
	if en.Dir == DirShort {
		tpSlot = en.Slot - 1
	}
	tpPrice := e.line(tpSlot)
	if e.cfg.ShortOnly {
		tpPrice = round8(entryPrice * (1 - e.cfg.TakeProfitPct/100))
	}
	l := &Lot{
		ID: fmt.Sprintf("lot%d", e.nextSeq()), Dir: en.Dir, Slot: en.Slot, Qty: qty,
		EntryPrice: entryPrice, TPPrice: tpPrice, Round: en.Round, OpenedAt: e.env.now(),
	}
	e.st.Lots = append(e.st.Lots, l)
	*evs = append(*evs, e.ev("entry_filled", fmt.Sprintf("入场成交 %s 格位%d @ %.8g 数量 %.8g，止盈价 %.8g", l.Dir, l.Slot, entryPrice, qty, l.TPPrice)))
}

// ensureTPs 给还没有止盈单的仓位补挂止盈。止盈单是只减仓的限价单。
func (e *Engine) ensureTPs(ctx context.Context, ex exchange.Exchange, tk *exchange.Ticker, evs *[]strategy.Event) {
	for _, l := range e.st.Lots {
		if l.TPOrderID != "" || l.StopPending {
			continue
		}
		req := exchange.OrderRequest{
			Symbol: e.cfg.Symbol, Type: exchange.OrderTypeLimit, Price: l.TPPrice, Quantity: l.Qty, ReduceOnly: true,
		}
		seq := e.nextSeq()
		req.ClientOrderID = clientID(e.idPrefix(), 'T', l.Dir, l.Slot, seq)
		if l.Dir == DirLong {
			req.Side, req.PositionSide = exchange.SideSell, exchange.PositionLong
		} else {
			req.Side, req.PositionSide = exchange.SideBuy, exchange.PositionShort
		}
		o, err := ex.PlaceOrder(ctx, req)
		if err != nil {
			*evs = append(*evs, e.ev("error", fmt.Sprintf("挂止盈单失败（下个周期重试）%s: %v", req.ClientOrderID, err)))
			continue
		}
		l.TPClientID = req.ClientOrderID
		l.TPOrderID = o.ExchangeOrderID
	}
}

// applyShortStops 用最新价检查只做空策略的每笔止损。已触发止损的 Lot 会持续重试，
// 并且不会在平仓失败期间重新挂止盈单。
func (e *Engine) applyShortStops(ctx context.Context, ex exchange.Exchange, price float64, openByID map[string]exchange.Order, evs *[]strategy.Event) {
	if !e.cfg.ShortOnly || e.cfg.StopLossPct <= 0 || price <= 0 {
		return
	}
	kept := e.st.Lots[:0]
	for _, l := range e.st.Lots {
		if l.Dir != DirShort || (!l.StopPending && price < l.EntryPrice*(1+e.cfg.StopLossPct/100)) {
			kept = append(kept, l)
			continue
		}
		l.StopPending = true
		if l.StopOrderID == "" && l.StopClientID != "" {
			for id, o := range openByID {
				if o.ClientOrderID == l.StopClientID {
					l.StopOrderID = id
					break
				}
			}
		}
		if l.StopOrderID != "" {
			latest, err := ex.GetOrder(ctx, e.cfg.Symbol, l.StopOrderID)
			if err != nil {
				*evs = append(*evs, e.ev("error", fmt.Sprintf("查询止损单失败（下个周期重试）%s: %v", l.StopOrderID, err)))
				kept = append(kept, l)
				continue
			}
			if latest.Status == exchange.OrderStatusFilled || latest.FilledQuantity > 0 {
				closedQty := latest.FilledQuantity
				if latest.Status == exchange.OrderStatusFilled || closedQty <= 0 {
					closedQty = l.Qty
				}
				closedQty = math.Min(l.Qty, closedQty)
				exit := latest.AvgFillPrice
				if exit <= 0 {
					exit = price
				}
				closedLot := *l
				closedLot.Qty = closedQty
				e.closeLotWithFee(&closedLot, exit, e.cfg.TakerFeeRate, "stop_loss", evs)
				l.Qty -= closedQty
				l.StopOrderID = ""
				l.StopClientID = ""
				if l.Qty > 1e-12 {
					kept = append(kept, l)
				}
				continue
			}
			if latest.Status != exchange.OrderStatusCanceled && latest.Status != exchange.OrderStatusRejected {
				kept = append(kept, l)
				continue
			}
			l.StopOrderID = ""
			l.StopClientID = ""
		}
		if l.TPOrderID != "" {
			if err := ex.CancelOrder(ctx, e.cfg.Symbol, l.TPOrderID); err != nil {
				if !errors.Is(err, exchange.ErrOrderNotFound) {
					*evs = append(*evs, e.ev("error", fmt.Sprintf("止损触发，但撤销止盈单失败（下个周期重试）%s: %v", l.TPClientID, err)))
					kept = append(kept, l)
					continue
				}
				latest, queryErr := ex.GetOrder(ctx, e.cfg.Symbol, l.TPOrderID)
				if queryErr == nil && latest != nil && (latest.Status == exchange.OrderStatusFilled || latest.FilledQuantity > 0) {
					exit := latest.AvgFillPrice
					if exit <= 0 {
						exit = latest.Price
					}
					e.closeLot(l, exit, evs)
					continue
				}
				if queryErr != nil && !errors.Is(queryErr, exchange.ErrOrderNotFound) {
					*evs = append(*evs, e.ev("error", fmt.Sprintf("止损触发，但无法确认止盈单状态（下个周期重试）%s: %v", l.TPClientID, queryErr)))
					kept = append(kept, l)
					continue
				}
			}
			l.TPOrderID, l.TPClientID = "", ""
		}
		req := exchange.OrderRequest{Symbol: e.cfg.Symbol, Side: exchange.SideBuy, PositionSide: exchange.PositionShort,
			Type: exchange.OrderTypeMarket, Quantity: l.Qty, ReduceOnly: true}
		if l.StopClientID == "" {
			l.StopClientID = clientID(e.idPrefix(), 'S', DirShort, l.Slot, e.nextSeq())
		}
		req.ClientOrderID = l.StopClientID
		o, err := ex.PlaceOrder(ctx, req)
		if err != nil {
			*evs = append(*evs, e.ev("error", fmt.Sprintf("止损平仓失败（下个周期重试）%s: %v", req.ClientOrderID, err)))
			kept = append(kept, l)
			continue
		}
		if o == nil || o.ExchangeOrderID == "" {
			*evs = append(*evs, e.ev("error", fmt.Sprintf("止损平仓订单未返回交易所订单号 %s，继续跟踪", req.ClientOrderID)))
			kept = append(kept, l)
			continue
		}
		l.StopOrderID = o.ExchangeOrderID
		if o.Status == exchange.OrderStatusFilled || o.FilledQuantity > 0 {
			closedQty := o.FilledQuantity
			if o.Status == exchange.OrderStatusFilled || closedQty <= 0 {
				closedQty = l.Qty
			}
			closedQty = math.Min(l.Qty, closedQty)
			exit := o.AvgFillPrice
			if exit <= 0 {
				exit = price
			}
			closedLot := *l
			closedLot.Qty = closedQty
			e.closeLotWithFee(&closedLot, exit, e.cfg.TakerFeeRate, "stop_loss", evs)
			l.Qty -= closedQty
			if l.Qty > 1e-12 {
				l.StopOrderID = ""
				l.StopClientID = ""
				kept = append(kept, l)
			}
			continue
		}
		kept = append(kept, l)
	}
	e.st.Lots = kept
}

// ---- 触发器：换向 / 落袋 / 偏离重锚 ----

func (e *Engine) roundOpenCount() int {
	n := 0
	for _, l := range e.st.Lots {
		if l.Round == e.st.Round && l.Dir == e.st.Dir {
			n++
		}
	}
	return n
}

func (e *Engine) applyTriggers(price float64, evs *[]strategy.Event) {
	// 1) 回合换向：本轮新开且仍未止盈的单数 >= K。
	if !e.cfg.ShortOnly && e.roundOpenCount() >= e.cfg.RoundLimit {
		old := e.st.Dir
		e.st.Dir = old.opposite()
		e.st.Round++
		e.st.Flips++
		e.st.Anchor = e.anchorFor(e.st.Dir, price)
		*evs = append(*evs, e.ev("round_flip", fmt.Sprintf("本轮未止盈单达到 %d：%s → %s，P0 重置到 %.8g", e.cfg.RoundLimit, old, e.st.Dir, e.line(e.st.Anchor))))
	}
	// 2) 纯利润达到目标：落袋，P0 = 当前价，方向不变。
	if !e.cfg.ShortOnly && e.cfg.ProfitTarget > 0 && e.st.Profit >= e.cfg.ProfitTarget {
		got := e.st.Profit
		e.st.Banked += got
		e.st.Profit = 0
		e.st.Locks++
		e.st.Anchor = e.anchorFor(e.st.Dir, price)
		*evs = append(*evs, e.ev("profit_lock", fmt.Sprintf("纯利润 %.4f 达到目标 %.4f：落袋，P0 重置到 %.8g，方向 %s 不变", got, e.cfg.ProfitTarget, e.line(e.st.Anchor), e.st.Dir)))
	}
	// 3) 偏离重锚：价格朝"没有基础单可成交"的方向偏离 P0 达到 D 格。
	if d := e.cfg.IdleReanchorGrids; d >= 0 {
		jc := e.idxFloor(price)
		idle := (e.st.Dir == DirLong && jc >= e.st.Anchor+d) || (e.st.Dir == DirShort && jc <= e.st.Anchor-d)
		if idle {
			anchor := e.anchorFor(e.st.Dir, price)
			if anchor != e.st.Anchor {
				e.st.Anchor = anchor
				e.st.Reanchors++
				*evs = append(*evs, e.ev("reanchor", fmt.Sprintf("价格偏离 P0 达到 %d 格：P0 重置到 %.8g", d, e.line(e.st.Anchor))))
			}
		}
	}
}

// ---- 停机线 ----

// marginNow 返回按当前价计算的多空总保证金（多空相加）。
// idPrefix 返回订单号前缀（配置为空时用默认的 rg）。
func (e *Engine) idPrefix() string {
	if e.cfg.IDPrefix == "" {
		return "rg"
	}
	return e.cfg.IDPrefix
}

// hasEquity 报告是否能算出净值（用于决定停机线是否生效）。
func (e *Engine) hasEquity() bool { return e.env.Equity != nil || e.env.Capital > 0 }

// capacityEquity 返回停机线使用的容量口径净值。调用方必须已持锁。
func (e *Engine) capacityEquity(price float64) float64 {
	if e.env.Equity != nil {
		return e.env.Equity()
	}
	if e.env.Capital <= 0 {
		return 0
	}
	net := e.st.RealizedNet
	if !e.env.MergeProfit {
		net -= e.st.Banked
	}
	var unreal float64
	if price > 0 {
		for _, l := range e.st.Lots {
			if l.Dir == DirLong {
				unreal += (price - l.EntryPrice) * l.Qty
			} else {
				unreal += (l.EntryPrice - price) * l.Qty
			}
		}
	}
	return e.env.Capital + net + unreal
}

func (e *Engine) marginNow(price float64) float64 {
	var q float64
	for _, l := range e.st.Lots {
		q += l.Qty
	}
	return q * price / e.cfg.Leverage
}

// stopCapacityLots 返回在停机线之内还能再开多少笔（按单笔数量估算）。-1 表示不限制。
func (e *Engine) stopCapacityLots(price float64) int {
	if e.cfg.StopLineRatio <= 0 || !e.hasEquity() {
		return -1
	}
	eq := e.capacityEquity(price)
	if eq <= 0 {
		return 0
	}
	room := e.cfg.StopLineRatio*eq - e.marginNow(price)
	perLot := e.st.Qty * price / e.cfg.Leverage
	if perLot <= 0 {
		return 0
	}
	return int(math.Floor(room/perLot + 1e-9))
}

func (e *Engine) applyStopLine(ctx context.Context, ex exchange.Exchange, price float64, evs *[]strategy.Event) {
	if e.st.Stopped {
		// 可选的自动恢复：只对停机线触发的停机生效；保证金占比降到停机线的 80% 以下，
		// 并且还能再开至少一笔（避免刚恢复又立刻停机来回抖动）。
		if e.cfg.StopLineResume && e.st.StopKind == "line" && e.cfg.StopLineRatio > 0 && e.hasEquity() {
			if eq := e.capacityEquity(price); eq > 0 && e.marginNow(price)/eq <= 0.8*e.cfg.StopLineRatio && e.stopCapacityLots(price) >= 1 {
				e.st.Stopped, e.st.StopKind, e.st.StopReason = false, "", ""
				*evs = append(*evs, e.ev("resume", fmt.Sprintf("保证金占比已降到停机线的 80%% 以下，恢复开新单（占比 %.1f%%）", e.marginNow(price)/eq*100)))
			}
		}
		return
	}
	if c := e.stopCapacityLots(price); c == 0 {
		e.st.Stopped = true
		e.st.StopKind = "line"
		e.st.StopReason = fmt.Sprintf("多空总保证金 %.4f 已达到金库净值的 %.0f%%（停机线）", e.marginNow(price), e.cfg.StopLineRatio*100)
		e.cancelAllEntries(ctx, ex, evs)
		tail := "所有持仓与止盈单保留。"
		if e.cfg.StopLineResume {
			tail += "保证金占比降到停机线 80% 以下会自动恢复。"
		}
		*evs = append(*evs, e.ev("stop_line", "已停机：不再开新单，"+tail+e.st.StopReason))
	}
}

// Freeze 由外部（账户保底开关）调用：停止开新单并撤掉入场单，止盈单和持仓保留。
// 需要手动 ClearStop 才会解除。已经停止时不重复处理。
func (e *Engine) Freeze(ctx context.Context, ex exchange.Exchange, reason string) []strategy.Event {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.st.Stopped && e.st.StopKind == "floor" {
		return nil
	}
	// 如果已经因停机线停机，账户保底要把它升级成"需手动解除"，否则自动恢复会绕过保底。
	var evs []strategy.Event
	e.st.Stopped, e.st.StopKind, e.st.StopReason = true, "floor", reason
	e.cancelAllEntries(ctx, ex, &evs)
	evs = append(evs, e.ev("freeze", "已冻结：不再开新单，所有持仓与止盈单保留。"+reason))
	return evs
}

// CancelEntries 撤掉所有挂着的入场单，不改变运行状态（不冻结）：持仓和止盈单保留，
// 下次启动时引擎会重新铺基础单。真实账号的机器人停止时调用。
func (e *Engine) CancelEntries(ctx context.Context, ex exchange.Exchange) []strategy.Event {
	e.mu.Lock()
	defer e.mu.Unlock()
	var evs []strategy.Event
	e.cancelAllEntries(ctx, ex, &evs)
	return evs
}

// ClearStop 手动解除停机/冻结，下个周期恢复挂入场单。返回是否真的解除了。
func (e *Engine) ClearStop() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.st.Stopped {
		return false
	}
	e.st.Stopped, e.st.StopKind, e.st.StopReason = false, "", ""
	return true
}

// ---- 基础单阶梯 ----

// desiredSlots 计算此刻应该挂着的基础入场单的格位（从离价格最近的空闲格线开始，共 n 个）。
func (e *Engine) desiredSlots(price float64, n int) []int {
	if n <= 0 {
		return nil
	}
	occupied := map[int]bool{}
	for _, l := range e.st.Lots {
		if l.Dir == e.st.Dir {
			occupied[l.Slot] = true
		}
	}
	var out []int
	if e.st.Dir == DirLong {
		s := e.st.Anchor - 1
		if sb := e.idxStrictBelow(price); sb < s {
			s = sb
		}
		for ; len(out) < n; s-- {
			if !occupied[s] {
				out = append(out, s)
			}
		}
	} else {
		s := e.st.Anchor + 1
		if sa := e.idxStrictAbove(price); sa > s {
			s = sa
		}
		for ; len(out) < n; s++ {
			if !occupied[s] {
				out = append(out, s)
			}
		}
	}
	return out
}

func (e *Engine) syncLadder(ctx context.Context, ex exchange.Exchange, tk *exchange.Ticker, evs *[]strategy.Event) {
	price := tk.Price
	n := e.cfg.BaseOrders
	lotCapacity := e.syncUnclosedLotLimit(ctx, ex, evs)
	if lotCapacity >= 0 && lotCapacity < n {
		n = lotCapacity
	}
	if rest := e.cfg.RoundLimit - e.roundOpenCount(); !e.cfg.ShortOnly && rest < n {
		n = rest // 不超发：本轮剩余配额小于基础单数时，只挂剩余配额
	}
	if c := e.stopCapacityLots(price); c >= 0 && c < n {
		n = c
	}
	if e.st.Stopped {
		n = 0
	}
	// 入场单不能变成吃单：多头单必须低于卖一价，空头单必须高于买一价。
	// 用买卖价而不是最新成交价做边界，价格恰好落在某条格线上时不会把刚被触到的挂单误撤掉。
	bound := price
	if e.st.Dir == DirLong && tk.Ask > 0 {
		bound = tk.Ask
	} else if e.st.Dir == DirShort && tk.Bid > 0 {
		bound = tk.Bid
	}
	want := e.desiredSlots(bound, n)
	wantSet := map[int]bool{}
	for _, s := range want {
		wantSet[s] = true
	}

	// 撤掉不再需要的入场单（方向不对、位置过期、超额）。
	// 撤单提交后不能立刻忘掉这张单：它可能在撤单生效前成交，所以只打上 Canceling 标记，
	// 等下个周期的成交检测确认最终状态（canceled 丢弃 / filled 记入台账）。
	for _, en := range e.st.Entries {
		if en.Canceling || (en.Dir == e.st.Dir && wantSet[en.Slot]) {
			continue
		}
		err := ex.CancelOrder(ctx, e.cfg.Symbol, en.OrderID)
		if err == nil || errors.Is(err, exchange.ErrOrderNotFound) {
			en.Canceling = true // 订单已不存在也可能是刚刚成交，同样交给成交检测判定
			continue
		}
		*evs = append(*evs, e.ev("error", fmt.Sprintf("撤入场单失败 %s: %v", en.ClientID, err)))
	}

	have := map[int]bool{}
	for _, en := range e.st.Entries {
		if en.Dir == e.st.Dir { // 含 Canceling：未确认前不在同一格位重复挂单
			have[en.Slot] = true
		}
	}
	for _, s := range want {
		if have[s] {
			continue
		}
		// 把正在撤销的单也计入名额，避免撤单与成交竞争时超出未止盈上限。
		if e.cfg.ShortOnly && e.cfg.MaxUnclosedLots > 0 && len(e.st.Lots)+len(e.st.Entries) >= e.cfg.MaxUnclosedLots {
			break
		}
		px := e.line(s)
		// 只用限价、且不能越过市价（否则会变成吃单）。
		if e.st.Dir == DirLong && tk.Ask > 0 && px >= tk.Ask {
			continue
		}
		if e.st.Dir == DirShort && tk.Bid > 0 && px <= tk.Bid {
			continue
		}
		req := exchange.OrderRequest{Symbol: e.cfg.Symbol, Type: exchange.OrderTypeLimit, Price: px, Quantity: e.st.Qty}
		seq := e.nextSeq()
		req.ClientOrderID = clientID(e.idPrefix(), 'E', e.st.Dir, s, seq)
		if e.st.Dir == DirLong {
			req.Side, req.PositionSide = exchange.SideBuy, exchange.PositionLong
		} else {
			req.Side, req.PositionSide = exchange.SideSell, exchange.PositionShort
		}
		o, err := ex.PlaceOrder(ctx, req)
		if err != nil {
			if errors.Is(err, exchange.ErrInsufficientBalance) {
				// 可用保证金不足：不是故障。只在进入该状态时提示一次，本周期不再尝试更远的格位。
				if !e.st.MarginBlocked {
					e.st.MarginBlocked = true
					*evs = append(*evs, e.ev("margin", "可用保证金不足，暂停挂新的入场单，等待止盈释放保证金后自动继续："+err.Error()))
				}
				break
			}
			*evs = append(*evs, e.ev("error", fmt.Sprintf("挂入场单失败 %s: %v", req.ClientOrderID, err)))
			continue
		}
		e.st.MarginBlocked = false
		e.st.Entries = append(e.st.Entries, &Entry{
			Dir: e.st.Dir, Slot: s, Price: px, Qty: e.st.Qty,
			ClientID: req.ClientOrderID, OrderID: o.ExchangeOrderID, Round: e.st.Round,
		})
	}
}

// syncUnclosedLotLimit 在未止盈持仓达到上限时撤销剩余入场单；止盈释放名额后自动恢复。
// 返回可用的新持仓名额；-1 表示未设置上限。
func (e *Engine) syncUnclosedLotLimit(ctx context.Context, ex exchange.Exchange, evs *[]strategy.Event) int {
	if !e.cfg.ShortOnly || e.cfg.MaxUnclosedLots <= 0 {
		if e.st.StopKind == "lot_limit" {
			e.st.Stopped, e.st.StopKind, e.st.StopReason = false, "", ""
		}
		return -1
	}

	openLots := len(e.st.Lots)
	if openLots >= e.cfg.MaxUnclosedLots {
		if !e.st.Stopped || e.st.StopKind != "lot_limit" {
			e.st.Stopped = true
			e.st.StopKind = "lot_limit"
			e.st.StopReason = fmt.Sprintf("未止盈持仓已达到上限 %d，暂停新入场；止盈成交后自动恢复", e.cfg.MaxUnclosedLots)
			*evs = append(*evs, e.ev("lot_limit", e.st.StopReason))
		}
		e.cancelAllEntries(ctx, ex, evs)
		return 0
	}

	if e.st.Stopped && e.st.StopKind == "lot_limit" {
		e.st.Stopped, e.st.StopKind, e.st.StopReason = false, "", ""
		*evs = append(*evs, e.ev("lot_limit_resume", fmt.Sprintf("未止盈持仓降至 %d / %d，自动恢复并补挂基础单", openLots, e.cfg.MaxUnclosedLots)))
	}
	return e.cfg.MaxUnclosedLots - openLots
}

func (e *Engine) cancelAllEntries(ctx context.Context, ex exchange.Exchange, evs *[]strategy.Event) {
	for _, en := range e.st.Entries {
		if en.Canceling {
			continue
		}
		err := ex.CancelOrder(ctx, e.cfg.Symbol, en.OrderID)
		if err == nil || errors.Is(err, exchange.ErrOrderNotFound) {
			en.Canceling = true
			continue
		}
		*evs = append(*evs, e.ev("error", fmt.Sprintf("撤入场单失败 %s: %v", en.ClientID, err)))
	}
}

// ---- 小工具 ----

func (e *Engine) nextSeq() int {
	e.st.NextSeq++
	return e.st.NextSeq
}

func (e *Engine) ev(typ, msg string) strategy.Event {
	return strategy.Event{Time: e.env.now(), Type: typ, Message: msg}
}

// ---- 持仓对账与裸仓修复 ----

// repairNakedPositions 把交易所（或虚拟账户）里的真实持仓和台账对账：
//   - 持仓比台账多（裸仓，没有止盈单保护）：用持仓均价反推缺口部分的入场价，补记一笔遗留仓位，
//     下面的 ensureTPs 会给它挂上止盈单；
//   - 持仓比台账少：可能是被强平或被手动平掉，只报警，不自动修复。
//
// 只在没有"撤单待确认"的入场单时对账（那种订单可能刚成交，下个周期才记账），
// 并且不一致要连续出现 2 个周期才处理。
func (e *Engine) repairNakedPositions(ctx context.Context, ex exchange.Exchange, evs *[]strategy.Event) {
	for _, en := range e.st.Entries {
		if en.Canceling {
			return
		}
	}
	ps, err := ex.GetPositions(ctx, e.cfg.Symbol)
	if err != nil {
		return
	}
	var exQty, exAvg [2]float64
	for _, p := range ps {
		i := 0
		if p.PositionSide == exchange.PositionShort {
			i = 1
		}
		exQty[i], exAvg[i] = p.Quantity, p.EntryPrice
	}
	var ledQty, ledVal [2]float64
	for _, l := range e.st.Lots {
		i := 0
		if l.Dir == DirShort {
			i = 1
		}
		ledQty[i] += l.Qty
		ledVal[i] += l.Qty * l.EntryPrice
	}
	tol := e.st.Qty * 0.5
	if e.info != nil && e.info.StepSize > 0 {
		tol = math.Min(tol, e.info.StepSize*0.5)
	}
	for i, dir := range []Direction{DirLong, DirShort} {
		gap := exQty[i] - ledQty[i]
		switch {
		case gap > tol:
			e.gapTicks[i]++
			if e.gapTicks[i] < 2 {
				continue
			}
			e.gapTicks[i] = 0
			entry := (exAvg[i]*exQty[i] - ledVal[i]) / gap
			if !(entry > 0) || math.IsInf(entry, 0) {
				entry = exAvg[i]
			}
			var slot, tpSlot int
			if dir == DirLong {
				slot = e.idxFloor(entry)
				tpSlot = slot + 1
			} else {
				slot = e.idxStrictAbove(entry) // 空头：入场格线不低于入场价，止盈在下一格
				if e.line(slot-1) >= entry {
					slot--
				}
				tpSlot = slot - 1
			}
			tpPrice := e.line(tpSlot)
			if e.cfg.ShortOnly && dir == DirShort {
				tpPrice = round8(entry * (1 - e.cfg.TakeProfitPct/100))
			}
			l := &Lot{ID: fmt.Sprintf("repair%d", e.nextSeq()), Dir: dir, Slot: slot, Qty: round8(gap), EntryPrice: round8(entry),
				TPPrice: tpPrice, Round: -1, OpenedAt: e.env.now()}
			e.st.Lots = append(e.st.Lots, l)
			e.warnedExtra[i] = false
			*evs = append(*evs, e.ev("repair", fmt.Sprintf("裸仓修复：%s 持仓 %.8g 比台账多 %.8g，按持仓均价反推入场价 %.8g，补记遗留仓位并挂止盈 %.8g",
				dir, exQty[i], gap, l.EntryPrice, l.TPPrice)))
		case gap < -tol:
			e.gapTicks[i] = 0
			if !e.warnedExtra[i] {
				e.warnedExtra[i] = true
				*evs = append(*evs, e.ev("error", fmt.Sprintf("台账里 %s 的持仓 %.8g 大于交易所实际持仓 %.8g（可能被强平或手动平仓），请人工核对", dir, ledQty[i], exQty[i])))
			}
		default:
			e.gapTicks[i] = 0
			e.warnedExtra[i] = false
		}
	}
}
