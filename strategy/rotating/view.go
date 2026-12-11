package rotating

import "sort"

// LotView 是一笔未止盈仓位的展示形式。
type LotView struct {
	ID         string    `json:"id"`
	Dir        Direction `json:"dir"`
	Slot       int       `json:"slot"`
	Qty        float64   `json:"qty"`
	EntryPrice float64   `json:"entry_price"`
	TPPrice    float64   `json:"tp_price"`
	Round      int       `json:"round"` // -1 表示重启对账时认领的遗留仓位
	Floating   float64   `json:"floating"`
	Legacy     bool      `json:"legacy"` // 不属于本轮
}

// EntryView 是一张挂着的基础入场单的展示形式。
type EntryView struct {
	Dir       Direction `json:"dir"`
	Slot      int       `json:"slot"`
	Price     float64   `json:"price"`
	Qty       float64   `json:"qty"`
	Canceling bool      `json:"canceling"`
}

// View 是策略的运行状态快照，供控制台展示。
type View struct {
	Type          string      `json:"type"`
	Symbol        string      `json:"symbol"`
	Price         float64     `json:"price"`
	Initialized   bool        `json:"initialized"`
	Direction     Direction   `json:"direction"`
	Round         int         `json:"round"`
	RoundOpen     int         `json:"round_open"` // 本轮未止盈单数
	RoundLimit    int         `json:"round_limit"`
	P0            float64     `json:"p0"` // 当前锚点价格
	Origin        float64     `json:"origin"`
	Step          float64     `json:"step"`
	StepPct       float64     `json:"step_pct"`
	Qty           float64     `json:"qty"`
	Profit        float64     `json:"profit"` // 自上次落袋以来的纯利润
	ProfitTarget  float64     `json:"profit_target"`
	Banked        float64     `json:"banked"`
	Locks         int         `json:"locks"`
	Flips         int         `json:"flips"`
	Reanchors     int         `json:"reanchors"`
	Trips         int         `json:"trips"`
	RealizedNet   float64     `json:"realized_net"`
	Fees          float64     `json:"fees"`
	Stopped       bool        `json:"stopped"`
	StopKind      string      `json:"stop_kind,omitempty"`
	StopReason    string      `json:"stop_reason,omitempty"`
	MarginBlocked bool        `json:"margin_blocked"`
	LongLots      int         `json:"long_lots"`
	ShortLots     int         `json:"short_lots"`
	NetLots       int         `json:"net_lots"` // 多 − 空
	Unrealized    float64     `json:"unrealized"`
	Lots          []LotView   `json:"lots"`
	Entries       []EntryView `json:"entries"`
	Config        Config      `json:"config"`
}

// View 返回当前状态快照。price 用于计算浮盈亏和展示，可传 0。
func (e *Engine) View(price float64) View {
	e.mu.Lock()
	defer e.mu.Unlock()
	st := e.st
	v := View{
		Type: TypeRotatingGrid, Symbol: e.cfg.Symbol, Price: price, Initialized: st.Initialized, Direction: st.Dir, Round: st.Round,
		RoundLimit: e.cfg.RoundLimit, Origin: st.Origin, Step: st.Step, Qty: st.Qty, Profit: st.Profit, ProfitTarget: e.cfg.ProfitTarget,
		Banked: st.Banked, Locks: st.Locks, Flips: st.Flips, Reanchors: st.Reanchors, Trips: st.Trips, RealizedNet: st.RealizedNet, Fees: st.Fees,
		Stopped: st.Stopped, StopKind: st.StopKind, StopReason: st.StopReason, MarginBlocked: st.MarginBlocked, Config: e.cfg,
		Lots: []LotView{}, Entries: []EntryView{},
	}
	if st.Initialized {
		v.P0 = e.line(st.Anchor)
		if st.Origin > 0 {
			v.StepPct = st.Step / st.Origin * 100
		}
	}
	for _, l := range st.Lots {
		lv := LotView{ID: l.ID, Dir: l.Dir, Slot: l.Slot, Qty: l.Qty, EntryPrice: l.EntryPrice, TPPrice: l.TPPrice, Round: l.Round,
			Legacy: l.Round != st.Round || l.Dir != st.Dir}
		if price > 0 {
			if l.Dir == DirLong {
				lv.Floating = (price - l.EntryPrice) * l.Qty
			} else {
				lv.Floating = (l.EntryPrice - price) * l.Qty
			}
			v.Unrealized += lv.Floating
		}
		if l.Dir == DirLong {
			v.LongLots++
		} else {
			v.ShortLots++
		}
		v.Lots = append(v.Lots, lv)
		if l.Round == st.Round && l.Dir == st.Dir {
			v.RoundOpen++
		}
	}
	v.NetLots = v.LongLots - v.ShortLots
	sort.Slice(v.Lots, func(i, j int) bool { return v.Lots[i].EntryPrice > v.Lots[j].EntryPrice })
	for _, en := range st.Entries {
		v.Entries = append(v.Entries, EntryView{Dir: en.Dir, Slot: en.Slot, Price: en.Price, Qty: en.Qty, Canceling: en.Canceling})
	}
	sort.Slice(v.Entries, func(i, j int) bool { return v.Entries[i].Price > v.Entries[j].Price })
	return v
}

// Banked 返回已落袋的纯利润累计（金库的利润池同步用）。
func (e *Engine) Banked() float64 {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.st.Banked
}

// Trips 返回完成的止盈趟数。
func (e *Engine) Trips() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.st.Trips
}
