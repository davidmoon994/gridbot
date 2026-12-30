package bots

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"gridbot/exchange"
	"gridbot/exchange/virtual"
	"gridbot/store"
	"gridbot/strategy"
	"gridbot/strategy/rotating"
)

// Summary 是一个机器人的概要，用于列表和并排对比。
// 指标全部来自金库（虚拟账户），所以不同策略之间口径一致、可以直接比较。
type Summary struct {
	ID           string    `json:"id"`
	Name         string    `json:"name"`
	StrategyType string    `json:"strategy_type"`
	Symbol       string    `json:"symbol"`
	AccountID    string    `json:"account_id"`   // 机器人所属的交易所账号 ID
	AccountName  string    `json:"account_name"` // 账号显示名称
	RunMode      string    `json:"run_mode"`     // vault 小金库（虚拟资金）| live 实盘（真实资金）
	Exchange     string    `json:"exchange"`     // 交易所显示名：币安合约 | OKX 合约
	Running      bool      `json:"running"`
	CreatedAt    time.Time `json:"created_at"`

	Asset          string  `json:"asset"`
	Principal      float64 `json:"principal"`
	Equity         float64 `json:"equity"`
	CapacityEquity float64 `json:"capacity_equity"`
	ReturnPct      float64 `json:"return_pct"` // (净值 − 本金) / 本金
	Unrealized     float64 `json:"unrealized"`
	UsedMargin     float64 `json:"used_margin"`
	MarginShare    float64 `json:"margin_share"`
	Fees           float64 `json:"fees"`
	FeesPctOfPrin  float64 `json:"fees_pct_of_principal"`
	Funding        float64 `json:"funding"`
	Banked         float64 `json:"banked"`
	MaxDrawdownPct float64 `json:"max_drawdown_pct"`

	Trips            int  `json:"trips"` // 平仓成交数（止盈趟数）
	Fills            int  `json:"fills"`
	TouchedNotFilled int  `json:"touched_not_filled"` // 触价但按"穿价"口径没成交的次数
	Rejects          int  `json:"rejects"`
	DataGaps         int  `json:"data_gaps"`
	Liquidated       bool `json:"liquidated"`

	Stopped    bool   `json:"stopped"` // 新策略：已触发停机线
	StopReason string `json:"stop_reason,omitempty"`
	LastError  string `json:"last_error,omitempty"`
}

// Detail 是机器人详情。
type Detail struct {
	Summary    Summary             `json:"summary"`
	Spec       Spec                `json:"spec"`
	Account    virtual.AccountView `json:"account"`
	Stats      virtual.Stats       `json:"stats"`
	Rotating   *rotating.View      `json:"rotating,omitempty"`
	Legacy     *strategy.Snapshot  `json:"legacy,omitempty"`
	OpenOrders []exchange.Order    `json:"open_orders"`
	Positions  []exchange.Position `json:"positions"`
}

// offlineVault 用保存的状态临时还原金库（机器人没在运行时用来查看数据）。
func (s *Service) offlineVault(rec *store.BotRecord, spec Spec) (*virtual.Virtual, error) {
	v := virtual.New(spec.VirtualConfig(), nil, virtual.Hooks{})
	if rec.VaultState != "" {
		var snap virtual.Snapshot
		if err := json.Unmarshal([]byte(rec.VaultState), &snap); err != nil {
			return nil, fmt.Errorf("金库状态损坏: %w", err)
		}
		v.Restore(snap)
	}
	return v, nil
}

func maxDrawdownPct(points []store.EquityPoint, principal float64) float64 {
	peak := principal
	worst := 0.0
	for _, p := range points {
		if p.Equity > peak {
			peak = p.Equity
		}
		if peak > 0 {
			if dd := (peak - p.Equity) / peak; dd > worst {
				worst = dd
			}
		}
	}
	return worst * 100
}

func (s *Service) summarize(rec *store.BotRecord) (Summary, *runtime, acctView, Spec, error) {
	spec, err := s.loadSpec(rec)
	if err != nil {
		return Summary{}, nil, nil, spec, err
	}
	s.mu.Lock()
	rt := s.rts[rec.ID]
	s.mu.Unlock()
	var v acctView
	switch {
	case rt != nil:
		v = rt.v
	case spec.IsReal():
		lv, err := s.offlineLive(rec, spec)
		if err != nil {
			return Summary{}, nil, nil, spec, err
		}
		v = lv
	default:
		vv, err := s.offlineVault(rec, spec)
		if err != nil {
			return Summary{}, nil, nil, spec, err
		}
		v = vv
	}
	acc, st := v.Account(), v.Stats()
	pts, _ := s.d.Store.BotEquity(rec.ID, 5000)
	sum := Summary{
		ID: rec.ID, Name: rec.Name, StrategyType: rec.StrategyType, Symbol: rec.Symbol, AccountID: spec.AccountID, AccountName: s.accountName(spec.AccountID), RunMode: spec.RunMode, Exchange: s.exchangeName(spec.AccountID), Running: rt != nil, CreatedAt: rec.CreatedAt,
		Asset: acc.Asset, Principal: acc.Principal, Equity: acc.Equity, CapacityEquity: acc.CapacityEquity,
		Unrealized: acc.Unrealized, UsedMargin: acc.UsedMargin, MarginShare: acc.MarginShare, Fees: acc.Fees, Funding: acc.Funding,
		Banked: acc.Banked, MaxDrawdownPct: maxDrawdownPct(pts, acc.Principal),
		Trips: st.ClosingFills, Fills: st.Fills, TouchedNotFilled: st.TouchedNotFilled, Rejects: st.Rejects, DataGaps: st.DataGaps, Liquidated: acc.Liquidated,
	}
	if acc.Principal > 0 {
		sum.ReturnPct = (acc.Equity - acc.Principal) / acc.Principal * 100
		sum.FeesPctOfPrin = acc.Fees / acc.Principal * 100
	}
	if rt != nil && rt.eng != nil {
		rv := rt.eng.View(0)
		sum.Stopped, sum.StopReason = rv.Stopped, rv.StopReason
	}
	if rt != nil {
		rt.mu.Lock()
		sum.LastError = rt.lastErr
		rt.mu.Unlock()
	}
	return sum, rt, v, spec, nil
}

// List 返回全部机器人的概要。
func (s *Service) List() ([]Summary, error) {
	recs, err := s.d.Store.ListBots()
	if err != nil {
		return nil, err
	}
	out := make([]Summary, 0, len(recs))
	for i := range recs {
		sum, _, _, _, err := s.summarize(&recs[i])
		if err != nil {
			sum = Summary{ID: recs[i].ID, Name: recs[i].Name, StrategyType: recs[i].StrategyType, Symbol: recs[i].Symbol, LastError: err.Error()}
		}
		out = append(out, sum)
	}
	return out, nil
}

// Get 返回机器人详情；不存在时返回 (nil, nil)。
func (s *Service) Get(ctx context.Context, id string) (*Detail, error) {
	rec, err := s.d.Store.GetBot(id)
	if err != nil || rec == nil {
		return nil, err
	}
	sum, rt, v, spec, err := s.summarize(rec)
	if err != nil {
		return nil, err
	}
	d := &Detail{Summary: sum, Spec: spec, Account: v.Account(), Stats: v.Stats(), OpenOrders: []exchange.Order{}, Positions: []exchange.Position{}}
	if rt != nil {
		if o, err := v.GetOpenOrders(ctx, spec.Symbol); err == nil && o != nil {
			d.OpenOrders = o
		}
		if p, err := v.GetPositions(ctx, spec.Symbol); err == nil && p != nil {
			d.Positions = p
		}
	}
	switch spec.StrategyType {
	case StrategyRotating, StrategyShortOnly:
		var rv rotating.View
		if rt != nil && rt.eng != nil {
			price := 0.0
			if tk, err := v.GetTicker(ctx, spec.Symbol); err == nil {
				price = tk.Price
			}
			rv = rt.eng.View(price)
		} else if rec.StrategyState != "" {
			cfg, err := spec.RotatingConfig()
			if err != nil {
				return nil, err
			}
			e := rotating.New(cfg, rotating.Env{})
			if err := e.ImportState([]byte(rec.StrategyState)); err == nil {
				rv = e.View(0)
			}
		}
		d.Rotating = &rv
	case StrategyLegacy:
		if rt != nil && rt.mgr != nil {
			if snap, ok := rt.mgr.Snapshot(ctx, spec.Symbol); ok {
				d.Legacy = &snap
			}
		}
	}
	return d, nil
}

// SeriesPoint 是对比曲线上的一个点（收益率，占本金的百分比）。
type SeriesPoint struct {
	T      time.Time `json:"t"`
	RetPct float64   `json:"ret_pct"`
}

// CompareItem 是并排对比里的一个机器人。
type CompareItem struct {
	Summary Summary       `json:"summary"`
	Series  []SeriesPoint `json:"series"`
}

// Compare 返回多个机器人的概要和收益率曲线（每条最多约 300 个点）。
func (s *Service) Compare(ids []string) ([]CompareItem, error) {
	var out []CompareItem
	for _, id := range ids {
		rec, err := s.d.Store.GetBot(id)
		if err != nil {
			return nil, err
		}
		if rec == nil {
			continue
		}
		sum, _, _, _, err := s.summarize(rec)
		if err != nil {
			return nil, err
		}
		pts, err := s.d.Store.BotEquity(id, 5000)
		if err != nil {
			return nil, err
		}
		step := 1
		if len(pts) > 300 {
			step = (len(pts) + 299) / 300
		}
		item := CompareItem{Summary: sum, Series: []SeriesPoint{}}
		for i := 0; i < len(pts); i += step {
			p := pts[i]
			ret := 0.0
			if sum.Principal > 0 {
				ret = (p.Equity - sum.Principal) / sum.Principal * 100
			}
			item.Series = append(item.Series, SeriesPoint{T: p.Time, RetPct: ret})
		}
		out = append(out, item)
	}
	return out, nil
}
