package virtual

import (
	"time"

	"gridbot/exchange"
)

// 状态持久化：把虚拟账户（订单、持仓、余额、资金费游标等）序列化后存数据库，重启后恢复，
// 否则一重启虚拟账户就清零了。行情本身不需要保存，恢复后事件流继续即可。

// OrderRec 是订单的可序列化形式。
type OrderRec struct {
	exchange.Order
	ActivateAt time.Time `json:"activate_at"`
	Active     bool      `json:"active"`
	CancelAt   time.Time `json:"cancel_at"`
	CancelReq  bool      `json:"cancel_req"`
	Touched    bool      `json:"touched"`
}

// PosRec 是持仓的可序列化形式。
type PosRec struct {
	Qty float64 `json:"qty"`
	Avg float64 `json:"avg"`
}

// MarketRec 保存资金费结算所需的游标。
type MarketRec struct {
	Last, Bid, Ask, Mark, FundingRate float64
	NextFunding                       time.Time
}

// Snapshot 是虚拟账户的完整状态。
type Snapshot struct {
	Principal     float64              `json:"principal"`
	Wallet        float64              `json:"wallet"`
	RealizedGross float64              `json:"realized_gross"`
	FeesPaid      float64              `json:"fees_paid"`
	FundingNet    float64              `json:"funding_net"`
	Banked        float64              `json:"banked"`
	Liquidated    bool                 `json:"liquidated"`
	NextID        int                  `json:"next_id"`
	Clock         time.Time            `json:"clock"`
	Orders        []OrderRec           `json:"orders"`
	Positions     map[string][2]PosRec `json:"positions"`
	Leverage      map[string]float64   `json:"leverage"`
	Markets       map[string]MarketRec `json:"markets"`
	Stats         Stats                `json:"stats"`
}

const keepFinalOrders = 2000

// Snapshot 导出当前状态。只保留最近的已结束订单，避免无限增长。
func (v *Virtual) Snapshot() Snapshot {
	v.mu.Lock()
	defer v.mu.Unlock()
	s := Snapshot{
		Principal: v.principal, Wallet: v.wallet, RealizedGross: v.realizedGross, FeesPaid: v.feesPaid, FundingNet: v.fundingNet,
		Banked: v.banked, Liquidated: v.liquidated, NextID: v.nextID, Clock: v.clock, Stats: v.stats,
		Positions: map[string][2]PosRec{}, Leverage: map[string]float64{}, Markets: map[string]MarketRec{},
	}
	finals := 0
	for _, id := range v.seq {
		if v.orders[id].Status != exchange.OrderStatusNew {
			finals++
		}
	}
	skip := finals - keepFinalOrders
	for _, id := range v.seq {
		o := v.orders[id]
		if o.Status != exchange.OrderStatusNew && skip > 0 {
			skip--
			continue
		}
		s.Orders = append(s.Orders, OrderRec{Order: o.Order, ActivateAt: o.activateAt, Active: o.active, CancelAt: o.cancelAt, CancelReq: o.cancelReq, Touched: o.touched})
	}
	for sym, ps := range v.pos {
		s.Positions[sym] = [2]PosRec{{ps[0].qty, ps[0].avg}, {ps[1].qty, ps[1].avg}}
	}
	for k, l := range v.lev {
		s.Leverage[k] = l
	}
	for sym, m := range v.mk {
		s.Markets[sym] = MarketRec{Last: m.last, Bid: m.bid, Ask: m.ask, Mark: m.mark, FundingRate: m.fundingRate, NextFunding: m.nextFunding}
	}
	return s
}

// Restore 用保存的状态覆盖当前状态（应在创建后、订阅行情前调用）。
func (v *Virtual) Restore(s Snapshot) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.principal, v.wallet, v.realizedGross, v.feesPaid, v.fundingNet = s.Principal, s.Wallet, s.RealizedGross, s.FeesPaid, s.FundingNet
	v.banked, v.liquidated, v.nextID, v.clock, v.stats = s.Banked, s.Liquidated, s.NextID, s.Clock, s.Stats
	v.orders, v.seq = map[string]*vorder{}, nil
	for _, r := range s.Orders {
		o := &vorder{Order: r.Order, activateAt: r.ActivateAt, active: r.Active, cancelAt: r.CancelAt, cancelReq: r.CancelReq, touched: r.Touched}
		v.orders[o.ExchangeOrderID] = o
		v.seq = append(v.seq, o.ExchangeOrderID)
	}
	v.pos = map[string]*[2]position{}
	for sym, ps := range s.Positions {
		v.pos[sym] = &[2]position{{ps[0].Qty, ps[0].Avg}, {ps[1].Qty, ps[1].Avg}}
	}
	v.lev = map[string]float64{}
	for k, l := range s.Leverage {
		v.lev[k] = l
	}
	v.mk = map[string]*market{}
	for sym, m := range s.Markets {
		v.mk[sym] = &market{last: m.Last, bid: m.Bid, ask: m.Ask, mark: m.Mark, fundingRate: m.FundingRate, nextFunding: m.NextFunding,
			haveTrade: m.Last > 0, haveBook: m.Bid > 0 && m.Ask > 0, lastTime: s.Clock}
	}
}
