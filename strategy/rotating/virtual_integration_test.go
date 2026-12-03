package rotating

import (
	"context"
	"math"
	"math/rand"
	"testing"
	"time"

	"gridbot/exchange"
	"gridbot/exchange/virtual"
	"gridbot/marketdata"
)

type itReader struct{}

func (itReader) GetTicker(ctx context.Context, s string) (*exchange.Ticker, error) {
	return &exchange.Ticker{Symbol: s, Price: 2000, Bid: 2000, Ask: 2000.1}, nil
}
func (itReader) GetKlines(ctx context.Context, s, i string, l int) ([]exchange.Kline, error) {
	return nil, nil
}
func (itReader) GetSymbolInfo(ctx context.Context, s string) (*exchange.SymbolInfo, error) {
	return &exchange.SymbolInfo{Symbol: s, PricePrecision: 1, QuantityPrecision: 3, MinNotional: 5, MinQuantity: 0.001,
		TickSize: 0.1, StepSize: 0.001, MaxLeverage: 50}, nil
}

// 端到端：新策略跑在"虚拟交易所 + 行情中心"上，带下单/撤单延迟、手续费、资金费、保证金与停机线。
// 逐周期检查：策略台账与虚拟账户的持仓必须对得上。
func TestEngineOnVirtualExchange(t *testing.T) {
	cases := []struct {
		name  string
		cfg   func(*Config)
		vcfg  virtual.Config
		drift float64
	}{
		{"零延迟", func(c *Config) {}, virtual.Config{}, 0},
		{"200ms 延迟+手续费", func(c *Config) { c.RoundLimit = 8; c.ProfitTarget = 0.5 },
			virtual.Config{OrderLatency: 200 * time.Millisecond, CancelLatency: 200 * time.Millisecond, MakerFee: 0.0002, TakerFee: 0.0005}, 0},
		{"强趋势+停机线", func(c *Config) { c.RoundLimit = 6; c.StopLineRatio = 0.25 },
			virtual.Config{OrderLatency: 200 * time.Millisecond, CancelLatency: 200 * time.Millisecond, MakerFee: 0.0002, TakerFee: 0.0005}, -0.04},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			vcfg := tc.vcfg
			vcfg.Principal, vcfg.QuoteAsset, vcfg.Leverage = 500, "USDC", 10
			hub := marketdata.NewHub()
			v := virtual.New(vcfg, itReader{}, virtual.Hooks{})
			hub.Subscribe("ETHUSDC", v.Handle)

			cfg := baseCfg()
			cfg.IdleReanchorGrids = 6
			tc.cfg(&cfg)
			cfg.MakerFeeRate = vcfg.MakerFee
			e := New(cfg, Env{Equity: v.CapacityEquity})

			clock := time.Date(2026, 11, 22, 0, 0, 0, 0, time.UTC)
			next := clock.Add(2 * time.Hour) // 让资金费结算在测试时长内发生
			rng := rand.New(rand.NewSource(7))
			px := 2000.0
			emit := func(price float64) {
				bid := math.Floor(price*10) / 10
				hub.Publish(marketdata.Event{Kind: marketdata.KindBook, Symbol: "ETHUSDC", Time: clock, Bid: bid, Ask: bid + 0.1, BidQty: 5, AskQty: 5})
				hub.Publish(marketdata.Event{Kind: marketdata.KindTrade, Symbol: "ETHUSDC", Time: clock, Price: price, Qty: 0.5})
			}
			emit(px)
			if evs, err := e.Initialize(ctx, v); err != nil {
				t.Fatal(err)
			} else {
				_ = evs
			}
			var errs []string
			for i := 1; i <= 12000; i++ {
				clock = clock.Add(time.Second)
				step := (rng.Float64()-0.5)*5 + tc.drift
				if rng.Intn(120) == 0 {
					step *= 8
				}
				px = math.Max(200, math.Round((px+step)*10)/10)
				emit(px)
				if i%5 == 0 { // 标记价格流：1 秒一次太密，这里每 5 秒一次，并带资金费率与结算时间
					for !clock.Before(next) {
						next = next.Add(8 * time.Hour)
					}
					hub.Publish(marketdata.Event{Kind: marketdata.KindMark, Symbol: "ETHUSDC", Time: clock, MarkPrice: px, FundingRate: 0.0001, NextFunding: next})
				}
				evs, err := e.OnTick(ctx, v)
				if err != nil {
					t.Fatalf("tick %d: %v", i, err)
				}
				for _, ev := range evs {
					if ev.Type == "error" {
						errs = append(errs, ev.Message)
					}
				}
				e.AddFunding(v.DrainFunding())
				v.SetBanked(e.st.Banked)
				itCheck(t, e, v, cfg, i)
				if v.Liquidated() {
					t.Fatalf("不应被强平（本金 500、停机线/小仓位）: tick %d", i)
				}
			}
			st := v.Stats()
			a := v.Account()
			t.Logf("%s: 趟数 %d 换向 %d 落袋 %d 重锚 %d 停机 %v | 成交 %d(maker %d taker %d) 触价未成交 %d 拒单 %d 资金费结算 %d | %s",
				tc.name, e.st.Trips, e.st.Flips, e.st.Locks, e.st.Reanchors, e.st.Stopped, st.Fills, st.MakerFills, st.TakerFills, st.TouchedNotFilled,
				st.Rejects, st.FundingSettlements, a)
			if st.AutoCanceledClosing != 0 {
				t.Fatalf("只减仓单不应被自动撤销: %d", st.AutoCanceledClosing)
			}
			if other := st.Rejects - st.RejectsInsufficient; other != 0 {
				t.Fatalf("除保证金不足外不应有被拒的订单: %d", other)
			}
			if len(errs) != 0 {
				t.Fatalf("不应有错误事件: %v", errs[:min(3, len(errs))])
			}
			if st.FundingSettlements == 0 {
				t.Fatalf("应发生过资金费结算")
			}
			want := a.Principal + a.RealizedGross - a.Fees + a.Funding + a.Unrealized
			if math.Abs(a.Equity-want) > 1e-6 {
				t.Fatalf("净值恒等式不成立: %v vs %v", a.Equity, want)
			}
		})
	}
}

// itCheck：策略台账与虚拟账户的持仓必须一致（已成交但策略还没处理的订单除外）。
func itCheck(t *testing.T, e *Engine, v *virtual.Virtual, cfg Config, tick int) {
	t.Helper()
	ctx := context.Background()
	var ledL, ledS float64
	slots := map[Direction]map[int]bool{DirLong: {}, DirShort: {}}
	for _, l := range e.st.Lots {
		if slots[l.Dir][l.Slot] {
			t.Fatalf("tick %d: 同方向同格位两笔仓位: %s %d", tick, l.Dir, l.Slot)
		}
		slots[l.Dir][l.Slot] = true
		if l.TPOrderID == "" {
			t.Fatalf("tick %d: 仓位没有止盈单 %+v", tick, l)
		}
		o, err := v.GetOrder(ctx, "ETHUSDC", l.TPOrderID)
		if err != nil {
			t.Fatalf("tick %d: 止盈单不存在: %v", tick, err)
		}
		if o.Status == exchange.OrderStatusCanceled {
			t.Fatalf("tick %d: 止盈单被撤销: %+v", tick, o)
		}
		if o.Status == exchange.OrderStatusFilled {
			continue // 刚成交，策略下个周期结算
		}
		if l.Dir == DirLong {
			ledL += l.Qty
		} else {
			ledS += l.Qty
		}
	}
	// 撤单待确认的入场单可能已经成交，策略下个周期才会记账：从交易所持仓里扣掉。
	var pendL, pendS float64
	for _, en := range e.st.Entries {
		if o, err := v.GetOrder(ctx, "ETHUSDC", en.OrderID); err == nil && o.Status == exchange.OrderStatusFilled {
			if en.Dir == DirLong {
				pendL += o.Quantity
			} else {
				pendS += o.Quantity
			}
		}
	}
	// 同样地，止盈单已成交但策略还没结算的仓位，在交易所持仓里已经减掉了，台账里也已排除（上面 continue）。
	ps, _ := v.GetPositions(ctx, "ETHUSDC")
	var exL, exS float64
	for _, p := range ps {
		if p.PositionSide == exchange.PositionLong {
			exL = p.Quantity
		} else {
			exS = p.Quantity
		}
	}
	if math.Abs(exL-pendL-ledL) > 1e-6 || math.Abs(exS-pendS-ledS) > 1e-6 {
		t.Fatalf("tick %d: 持仓对不上: 虚拟账户 多%.4f 空%.4f（待记账 多%.4f 空%.4f）台账 多%.4f 空%.4f", tick, exL, exS, pendL, pendS, ledL, ledS)
	}
	if e.st.Stopped {
		for _, o := range func() []exchange.Order { x, _ := v.GetOpenOrders(ctx, "ETHUSDC"); return x }() {
			if !((o.PositionSide == exchange.PositionLong && o.Side == exchange.SideSell) || (o.PositionSide == exchange.PositionShort && o.Side == exchange.SideBuy)) {
				t.Fatalf("tick %d: 停机后仍有入场单 %+v", tick, o)
			}
		}
	}
}
