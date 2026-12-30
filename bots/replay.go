package bots

import (
	"context"
	"errors"
	"fmt"
	"time"

	"gridbot/exchange"
	"gridbot/exchange/virtual"
	"gridbot/marketdata"
	"gridbot/strategy/rotating"
)

// ReplayOptions 是回放的设置。
type ReplayOptions struct {
	Info        exchange.SymbolInfo // 交易对规则（价格/数量步长、最小下单量、最小名义价值等）
	TickEvery   time.Duration       // 策略周期（按行情事件时间计），默认 2 秒
	SampleEvery time.Duration       // 净值采样间隔（按事件时间计，用于最大回撤），默认 1 分钟
}

// ReplayResult 是一次回放的结果。指标口径和实时的机器人概要一致，可以直接对比。
type ReplayResult struct {
	Name             string        `json:"name"`
	From             time.Time     `json:"from"`
	To               time.Time     `json:"to"`
	Duration         time.Duration `json:"duration"`
	Events           int           `json:"events"`
	Principal        float64       `json:"principal"`
	Equity           float64       `json:"equity"`
	ReturnPct        float64       `json:"return_pct"`
	MaxDDPct         float64       `json:"max_drawdown_pct"`
	Fees             float64       `json:"fees"`
	Funding          float64       `json:"funding"`
	Unrealized       float64       `json:"unrealized"`
	Trips            int           `json:"trips"`
	Fills            int           `json:"fills"`
	Locks            int           `json:"locks"`
	Flips            int           `json:"flips"`
	Reanchors        int           `json:"reanchors"`
	Stopped          bool          `json:"stopped"`
	StoppedAt        *time.Time    `json:"stopped_at,omitempty"`
	Liquidated       bool          `json:"liquidated"`
	PeakMargin       float64       `json:"peak_margin_share"`
	TouchedNotFilled int           `json:"touched_not_filled"`
	Rejects          int           `json:"rejects"`
	AutoCanceled     int           `json:"auto_canceled_closing"` // 应恒为 0；不为 0 说明策略台账有 bug
	DataGaps         int           `json:"data_gaps"`
}

type replayReader struct {
	info  exchange.SymbolInfo
	price float64
}

func (r *replayReader) GetTicker(ctx context.Context, s string) (*exchange.Ticker, error) {
	return &exchange.Ticker{Symbol: s, Price: r.price, Bid: r.price, Ask: r.price}, nil
}
func (r *replayReader) GetKlines(ctx context.Context, s, i string, l int) ([]exchange.Kline, error) {
	return nil, errors.New("回放不提供 K 线")
}
func (r *replayReader) GetSymbolInfo(ctx context.Context, s string) (*exchange.SymbolInfo, error) {
	in := r.info
	in.Symbol = s
	return &in, nil
}

// RunReplay 用一串行情事件（通常来自录制文件）回放一个机器人，返回结果。
// 完全确定性：同样的事件和配置，结果逐位相同。目前只支持新策略（旧策略依赖 K 线和后台循环）。
func RunReplay(events []marketdata.Event, spec Spec, opt ReplayOptions) (*ReplayResult, error) {
	spec, err := spec.Normalize()
	if err != nil {
		return nil, err
	}
	if spec.StrategyType != StrategyRotating && spec.StrategyType != StrategyShortOnly {
		return nil, fmt.Errorf("回放目前只支持 %s / %s 策略", StrategyRotating, StrategyShortOnly)
	}
	if opt.TickEvery <= 0 {
		opt.TickEvery = 2 * time.Second
	}
	if opt.SampleEvery <= 0 {
		opt.SampleEvery = time.Minute
	}
	var evs []marketdata.Event
	for _, e := range events {
		if e.Kind == marketdata.KindStatus || e.Symbol == spec.Symbol {
			evs = append(evs, e)
		}
	}
	if len(evs) == 0 {
		return nil, fmt.Errorf("事件里没有交易对 %s 的行情", spec.Symbol)
	}

	rd := &replayReader{info: opt.Info}
	var clock time.Time
	vex := virtual.New(spec.VirtualConfig(), rd, virtual.Hooks{})
	cfg, err := spec.RotatingConfig()
	if err != nil {
		return nil, err
	}
	eng := rotating.New(cfg, rotating.Env{
		Equity:      vex.CapacityEquity,
		FundingRate: func() (float64, bool) { return vex.FundingRate(spec.Symbol) },
		Now:         func() time.Time { return clock },
	})

	ctx := context.Background()
	res := &ReplayResult{Name: spec.Name, Events: len(evs)}
	var started bool
	var nextTick, nextSample time.Time
	peak := spec.Vault.Principal
	var stoppedAt *time.Time
	for _, ev := range evs {
		if !ev.Time.IsZero() {
			clock = ev.Time
			if res.From.IsZero() {
				res.From = ev.Time
			}
			res.To = ev.Time
		}
		if ev.Kind == marketdata.KindTrade && rd.price == 0 {
			rd.price = ev.Price // 第一笔成交价：用于策略初始化时读取行情
		}
		vex.Handle(ev)
		if !started {
			if rd.price == 0 {
				continue
			}
			if _, err := eng.Initialize(ctx, vex); err != nil {
				return nil, fmt.Errorf("策略初始化失败: %w", err)
			}
			started = true
			nextTick, nextSample = clock.Add(opt.TickEvery), clock.Add(opt.SampleEvery)
			continue
		}
		if !clock.Before(nextTick) && !vex.Liquidated() {
			if _, err := eng.OnTick(ctx, vex); err != nil {
				return nil, fmt.Errorf("策略周期出错（%s）: %w", clock.Format(time.RFC3339), err)
			}
			eng.AddFunding(vex.DrainFunding())
			vex.SetBanked(eng.Banked())
			nextTick = clock.Add(opt.TickEvery)
			if stoppedAt == nil && eng.View(0).Stopped {
				t := clock
				stoppedAt = &t
			}
		}
		if !clock.Before(nextSample) {
			acc := vex.Account()
			if acc.Equity > peak {
				peak = acc.Equity
			}
			if peak > 0 {
				if dd := (peak - acc.Equity) / peak * 100; dd > res.MaxDDPct {
					res.MaxDDPct = dd
				}
			}
			if acc.MarginShare > res.PeakMargin {
				res.PeakMargin = acc.MarginShare
			}
			nextSample = clock.Add(opt.SampleEvery)
		}
	}
	if !started {
		return nil, errors.New("事件里没有成交价，无法初始化策略")
	}
	acc, st, v := vex.Account(), vex.Stats(), eng.View(0)
	if acc.Equity > peak {
		peak = acc.Equity
	}
	if peak > 0 {
		if dd := (peak - acc.Equity) / peak * 100; dd > res.MaxDDPct {
			res.MaxDDPct = dd
		}
	}
	res.Duration = res.To.Sub(res.From)
	res.Principal, res.Equity, res.Fees, res.Funding, res.Unrealized = acc.Principal, acc.Equity, acc.Fees, acc.Funding, acc.Unrealized
	if acc.Principal > 0 {
		res.ReturnPct = (acc.Equity - acc.Principal) / acc.Principal * 100
	}
	res.Trips, res.Fills, res.Locks, res.Flips, res.Reanchors = st.ClosingFills, st.Fills, v.Locks, v.Flips, v.Reanchors
	res.Stopped, res.StoppedAt, res.Liquidated = v.Stopped, stoppedAt, acc.Liquidated
	res.TouchedNotFilled, res.Rejects, res.AutoCanceled, res.DataGaps = st.TouchedNotFilled, st.Rejects, st.AutoCanceledClosing, st.DataGaps
	return res, nil
}
