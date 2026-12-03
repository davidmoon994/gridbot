package virtual

import (
	"fmt"
	"time"

	"gridbot/exchange"
	"gridbot/marketdata"
)

// applyCancels：撤单请求到了生效时间就真正撤掉。
func (v *Virtual) applyCancels(symbol string) {
	for _, id := range v.seq {
		o := v.orders[id]
		if o.Symbol != symbol || o.Status != exchange.OrderStatusNew || !o.cancelReq {
			continue
		}
		if !v.clock.Before(o.cancelAt) {
			o.Status = exchange.OrderStatusCanceled
			o.UpdatedAt = v.clock
		}
	}
}

// activatePending：下单请求到了生效时间的订单正式进入撮合；越过市价的变成吃单。
func (v *Virtual) activatePending(symbol string) {
	for _, id := range v.seq {
		o := v.orders[id]
		if o.Symbol != symbol || o.Status != exchange.OrderStatusNew || o.active || o.cancelReq && !v.clock.Before(o.cancelAt) {
			continue
		}
		if !v.clock.Before(o.activateAt) {
			if in := v.infos[symbol]; in != nil {
				v.activate(o, in)
			}
		}
	}
}

func (v *Virtual) advance(symbol string) {
	v.applyCancels(symbol)
	v.activatePending(symbol)
}

// activate 让订单进入撮合：若越过了买卖价，按吃单立即成交，否则作为挂单等待。
func (v *Virtual) activate(o *vorder, in *exchange.SymbolInfo) {
	o.active = true
	m := v.mk[o.Symbol]
	if m == nil {
		return
	}
	bid, ask := m.bid, m.ask
	if bid <= 0 || ask <= 0 {
		bid, ask = m.last, m.last
	}
	if bid <= 0 {
		return
	}
	slip := float64(v.cfg.TakerSlippageTicks) * tickOf(in)
	switch o.Side {
	case exchange.SideBuy:
		if o.Type == exchange.OrderTypeMarket || o.Price >= ask {
			px := ask + slip
			if o.Type == exchange.OrderTypeLimit && px > o.Price {
				px = o.Price
			}
			v.fill(o, px, false)
		}
	case exchange.SideSell:
		if o.Type == exchange.OrderTypeMarket || o.Price <= bid {
			px := bid - slip
			if o.Type == exchange.OrderTypeLimit && px < o.Price {
				px = o.Price
			}
			v.fill(o, px, false)
		}
	}
}

// onTrade 用一笔成交撮合所有已生效的挂单。
func (v *Virtual) onTrade(ev marketdata.Event) {
	sym := ev.Symbol
	v.applyCancels(sym)
	// 先收集"本次成交之前就已生效"的订单，再让新到的订单生效（它们不参与这一笔成交）。
	var elig []*vorder
	for _, id := range v.seq {
		o := v.orders[id]
		if o.Symbol == sym && o.Status == exchange.OrderStatusNew && o.active {
			elig = append(elig, o)
		}
	}
	v.activatePending(sym)

	in := v.infos[sym]
	tick := 0.0
	if in != nil {
		tick = tickOf(in)
	}
	p := ev.Price
	for _, o := range elig {
		if o.Status != exchange.OrderStatusNew || o.Type != exchange.OrderTypeLimit {
			continue
		}
		L := o.Price
		var touch, through bool
		if o.Side == exchange.SideBuy {
			touch, through = p <= L+1e-9, p <= L-tick+1e-9
		} else {
			touch, through = p >= L-1e-9, p >= L+tick-1e-9
		}
		hit := through
		if v.cfg.FillModel == FillTouch {
			hit = touch
		} else if touch && !through && !o.touched {
			o.touched = true
			v.stats.TouchedNotFilled++
		}
		if hit {
			v.fill(o, L, true)
		}
	}
	v.checkLiquidation()
}

// fill 成交一张订单：更新持仓、记手续费和已实现盈亏。
func (v *Virtual) fill(o *vorder, price float64, maker bool) {
	qty := o.Quantity
	idx := sideIdx(o.PositionSide)
	ps := v.pos[o.Symbol]
	if ps == nil {
		ps = &[2]position{}
		v.pos[o.Symbol] = ps
	}
	p := &ps[idx]
	var pnl float64
	if isClosing(o.Side, o.PositionSide) {
		if p.qty < qty-1e-9 {
			// 持仓不足：只减仓单被交易所自动撤销（正常情况下策略不应触发）。
			o.Status = exchange.OrderStatusCanceled
			o.UpdatedAt = v.clock
			v.stats.AutoCanceledClosing++
			v.logf("error", "只减仓订单 %s 因持仓不足被自动撤销（订单 %.8g，持仓 %.8g）", o.ClientOrderID, qty, p.qty)
			return
		}
		if o.PositionSide == exchange.PositionLong {
			pnl = (price - p.avg) * qty
		} else {
			pnl = (p.avg - price) * qty
		}
		p.qty -= qty
		if p.qty < 1e-12 {
			p.qty, p.avg = 0, 0
		}
	} else {
		p.avg = (p.avg*p.qty + price*qty) / (p.qty + qty)
		p.qty += qty
	}
	rate := v.cfg.TakerFee
	if maker {
		rate = v.cfg.MakerFee
	}
	fee := rate * price * qty
	v.realizedGross += pnl
	v.feesPaid += fee
	v.wallet += pnl - fee
	o.FilledQuantity, o.AvgFillPrice, o.Status, o.UpdatedAt = qty, price, exchange.OrderStatusFilled, v.clock
	v.stats.Fills++
	if isClosing(o.Side, o.PositionSide) {
		v.stats.ClosingFills++
	}
	if maker {
		v.stats.MakerFills++
	} else {
		v.stats.TakerFills++
	}
	if v.hooks.OnFill != nil {
		v.hooks.OnFill(o.Symbol, o.Order, fee, pnl, maker)
	}
}

// onMark 处理标记价格与资金费率；资金费率结算时间翻页时结算上一期资金费。
func (v *Virtual) onMark(m *market, ev marketdata.Event) {
	prevNext, prevRate, prevMark := m.nextFunding, m.fundingRate, m.mark
	if ev.MarkPrice > 0 {
		m.mark = ev.MarkPrice
	}
	if !ev.NextFunding.IsZero() {
		if !prevNext.IsZero() && ev.NextFunding.After(prevNext) {
			px := prevMark
			if px <= 0 {
				px = m.mark
			}
			v.settleFunding(ev.Symbol, px, prevRate, prevNext)
		}
		m.nextFunding = ev.NextFunding
	}
	m.fundingRate = ev.FundingRate
	v.advance(ev.Symbol)
	v.checkLiquidation()
}

// settleFunding：多头在费率为正时付费、空头收费（费率为负时相反）。
func (v *Virtual) settleFunding(symbol string, mark, rate float64, at time.Time) {
	ps := v.pos[symbol]
	if ps == nil || rate == 0 || mark <= 0 {
		return
	}
	amount := -ps[0].qty*mark*rate + ps[1].qty*mark*rate
	if amount == 0 {
		return
	}
	v.wallet += amount
	v.fundingNet += amount
	v.fundingDrain += amount
	v.stats.FundingSettlements++
	v.logf("funding", "资金费结算 %s @%s 费率 %.6f%%：%+.6f", symbol, at.UTC().Format("01-02 15:04"), rate*100, amount)
	if v.hooks.OnFunding != nil {
		v.hooks.OnFunding(symbol, amount)
	}
}

// checkLiquidation：全仓，权益 <= 维持保证金时强平（按标记价格市价平掉全部仓位）。
func (v *Virtual) checkLiquidation() {
	if v.liquidated {
		return
	}
	gross := 0.0
	for sym, ps := range v.pos {
		gross += (ps[0].qty + ps[1].qty) * v.refPrice(sym)
	}
	if gross <= 0 {
		return
	}
	eq := v.equityLocked()
	mm := gross * v.cfg.MaintMarginRate
	if eq > mm {
		return
	}
	msg := fmt.Sprintf("触发强平：权益 %.4f <= 维持保证金 %.4f（名义价值 %.4f）", eq, mm, gross)
	for sym, ps := range v.pos {
		ref := v.refPrice(sym)
		for i := range ps {
			p := &ps[i]
			if p.qty <= 0 {
				continue
			}
			var pnl float64
			if i == 0 {
				pnl = (ref - p.avg) * p.qty
			} else {
				pnl = (p.avg - ref) * p.qty
			}
			fee := (v.cfg.TakerFee + v.cfg.LiquidationFeeRate) * ref * p.qty
			v.realizedGross += pnl
			v.feesPaid += fee
			v.wallet += pnl - fee
			p.qty, p.avg = 0, 0
		}
		if v.hooks.OnLiquidation != nil {
			v.hooks.OnLiquidation(sym, msg)
		}
	}
	for _, id := range v.seq {
		if o := v.orders[id]; o.Status == exchange.OrderStatusNew {
			o.Status, o.UpdatedAt = exchange.OrderStatusCanceled, v.clock
		}
	}
	if v.wallet < 0 {
		v.wallet = 0 // 穿仓部分由保险基金承担，账户最多归零
	}
	v.liquidated = true
	v.stats.Liquidations++
	v.logf("liquidation", "%s", msg)
}
