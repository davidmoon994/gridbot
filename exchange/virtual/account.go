package virtual

import (
	"errors"
	"fmt"

	"gridbot/exchange"
)

func (v *Virtual) unrealizedOf(side exchange.PositionSide, p position, ref float64) float64 {
	if p.qty <= 0 || ref <= 0 {
		return 0
	}
	if side == exchange.PositionLong {
		return (ref - p.avg) * p.qty
	}
	return (p.avg - ref) * p.qty
}

func (v *Virtual) unrealizedLocked() float64 {
	var u float64
	for sym, ps := range v.pos {
		ref := v.refPrice(sym)
		u += v.unrealizedOf(exchange.PositionLong, ps[0], ref) + v.unrealizedOf(exchange.PositionShort, ps[1], ref)
	}
	return u
}

// equityLocked：钱包余额 + 浮盈亏（标记价格）。
func (v *Virtual) equityLocked() float64 { return v.wallet + v.unrealizedLocked() }

// usedMarginLocked：持仓保证金，多空两侧相加（币安双向持仓不对冲保证金）。
func (v *Virtual) usedMarginLocked() float64 {
	var m float64
	for sym, ps := range v.pos {
		m += (ps[0].qty + ps[1].qty) * v.refPrice(sym) / v.leverageOf(sym)
	}
	return m
}

// reservedMarginLocked：未成交的开仓挂单占用的保证金。
func (v *Virtual) reservedMarginLocked() float64 {
	var m float64
	for _, o := range v.orders {
		if o.Status != exchange.OrderStatusNew || isClosing(o.Side, o.PositionSide) {
			continue
		}
		px := o.Price
		if px <= 0 {
			px = v.refPrice(o.Symbol)
		}
		m += o.Quantity * px / v.leverageOf(o.Symbol)
	}
	return m
}

func (v *Virtual) availableLocked() float64 {
	return v.equityLocked() - v.usedMarginLocked() - v.reservedMarginLocked()
}

// liquidationPrice 是净持仓方向上的近似强平价（全仓、标记价格），0 表示无持仓/无法估算。
func (v *Virtual) liquidationPrice(symbol string) float64 {
	ps := v.pos[symbol]
	if ps == nil {
		return 0
	}
	n := ps[0].qty - ps[1].qty
	g := ps[0].qty + ps[1].qty
	ref := v.refPrice(symbol)
	if g <= 0 || ref <= 0 {
		return 0
	}
	den := n - v.cfg.MaintMarginRate*g
	if den > -1e-12 && den < 1e-12 {
		return 0
	}
	p := (n*ref - v.equityLocked()) / den
	if p <= 0 {
		return 0
	}
	return p
}

// ---- 金库视图与操作（控制台、策略、风控使用） ----

// AccountView 是金库的当前状态。
type AccountView struct {
	Asset          string  `json:"asset"`
	Principal      float64 `json:"principal"`       // 金库本金
	Wallet         float64 `json:"wallet"`          // 本金 + 已实现盈亏 − 手续费 ± 资金费
	Equity         float64 `json:"equity"`          // 钱包 + 浮盈亏（真实净值）
	CapacityEquity float64 `json:"capacity_equity"` // 容量口径净值（停机线/报警的分母）
	Unrealized     float64 `json:"unrealized"`
	UsedMargin     float64 `json:"used_margin"`
	ReservedMargin float64 `json:"reserved_margin"`
	Available      float64 `json:"available"`
	RealizedGross  float64 `json:"realized_gross"`
	Fees           float64 `json:"fees"`
	Funding        float64 `json:"funding"`
	Banked         float64 `json:"banked"` // 已落袋利润（利润池）
	MarginShare    float64 `json:"margin_share"`
	Liquidated     bool    `json:"liquidated"`
}

func (v *Virtual) capacityLocked() float64 {
	realizedNet := v.wallet - v.principal
	if !v.cfg.MergeProfit {
		realizedNet -= v.banked
	}
	return v.principal + realizedNet + v.unrealizedLocked()
}

// Account 返回金库当前状态。
func (v *Virtual) Account() AccountView {
	v.mu.Lock()
	defer v.mu.Unlock()
	capEq := v.capacityLocked()
	used := v.usedMarginLocked()
	share := 0.0
	if capEq > 0 {
		share = used / capEq
	}
	return AccountView{
		Asset: v.cfg.QuoteAsset, Principal: v.principal, Wallet: v.wallet, Equity: v.equityLocked(), CapacityEquity: capEq,
		Unrealized: v.unrealizedLocked(), UsedMargin: used, ReservedMargin: v.reservedMarginLocked(), Available: v.availableLocked(),
		RealizedGross: v.realizedGross, Fees: v.feesPaid, Funding: v.fundingNet, Banked: v.banked, MarginShare: share,
		Liquidated: v.liquidated,
	}
}

// CapacityEquity 供策略的停机线使用（rotating.Env.Equity）。
func (v *Virtual) CapacityEquity() float64 {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.capacityLocked()
}

// SetBanked 由 manager 在每个周期把策略已落袋的利润总额同步进来。
func (v *Virtual) SetBanked(total float64) {
	v.mu.Lock()
	v.banked = total
	v.mu.Unlock()
}

// Adjust 增减金库本金（delta 可为负）。
func (v *Virtual) Adjust(delta float64) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.principal+delta <= 0 {
		return errors.New("virtual: 调整后本金必须 > 0")
	}
	v.principal += delta
	v.wallet += delta
	v.logf("vault", "金库本金调整 %+.4f，现为 %.4f", delta, v.principal)
	if v.availableLocked() < 0 {
		v.logf("vault", "警告：调整后可用保证金为负（%.4f），策略将不能再开新单", v.availableLocked())
	}
	return nil
}

// Liquidated 报告账户是否已被强平。
func (v *Virtual) Liquidated() bool {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.liquidated
}

// Stats 返回计数器副本。
func (v *Virtual) Stats() Stats {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.stats
}

// FormatAccount 给日志/控制台用的一行摘要。
func (a AccountView) String() string {
	return fmt.Sprintf("%s 本金 %.2f 净值 %.2f（容量口径 %.2f）已用保证金 %.2f（%.0f%%）可用 %.2f 浮盈亏 %+.2f 手续费 %.4f 资金费 %+.4f 落袋 %.2f",
		a.Asset, a.Principal, a.Equity, a.CapacityEquity, a.UsedMargin, a.MarginShare*100, a.Available, a.Unrealized, a.Fees, a.Funding, a.Banked)
}

// DrainFunding 返回自上次调用以来累计结算的资金费并清零。
// manager 在每个周期里调用它，再转交给策略的 AddFunding（避免在行情回调里反向调用策略）。
func (v *Virtual) DrainFunding() float64 {
	v.mu.Lock()
	defer v.mu.Unlock()
	x := v.fundingDrain
	v.fundingDrain = 0
	return x
}

// FundingRate 返回该交易对最近收到的资金费率（正数=多头付给空头）。还没收到标记价格事件时 ok=false。
func (v *Virtual) FundingRate(symbol string) (rate float64, ok bool) {
	v.mu.Lock()
	defer v.mu.Unlock()
	m := v.mk[symbol]
	if m == nil || m.nextFunding.IsZero() {
		return 0, false
	}
	return m.fundingRate, true
}
