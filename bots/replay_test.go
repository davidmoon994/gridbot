package bots

import (
	"encoding/json"
	"math"
	"math/rand"
	"os"
	"path/filepath"
	"testing"
	"time"

	"gridbot/exchange"
	"gridbot/marketdata"
)

func replayInfo() ReplayOptions {
	return ReplayOptions{Info: exchange.SymbolInfo{PricePrecision: 1, QuantityPrecision: 3, MinNotional: 5, MinQuantity: 0.001, TickSize: 0.1, StepSize: 0.001, MaxLeverage: 50}}
}

// synthEvents 生成一段合成行情：每秒一笔买卖价 + 一笔成交，每 5 秒一条标记价格（含资金费率）。
// drift 是每秒的价格漂移（负数=下跌趋势，保证机器人持仓）；grid 是价格取整粒度（取 1 时价格常恰好落在格线上）。
func synthEvents(n int, seed int64, symbol string, drift, grid float64) []marketdata.Event {
	rng := rand.New(rand.NewSource(seed))
	t := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	next := t.Add(2 * time.Hour)
	p := 2000.0
	var out []marketdata.Event
	for i := 0; i < n; i++ {
		t = t.Add(time.Second)
		p = math.Max(200, math.Round((p+(rng.Float64()-0.5)*4+drift)/grid)*grid)
		bid := math.Floor(p*10) / 10
		out = append(out,
			marketdata.Event{Kind: marketdata.KindBook, Symbol: symbol, Time: t, Bid: bid, Ask: bid + 0.1, BidQty: 5, AskQty: 5},
			marketdata.Event{Kind: marketdata.KindTrade, Symbol: symbol, Time: t, Price: p, Qty: 0.4})
		if i%5 == 0 {
			for !t.Before(next) {
				next = next.Add(8 * time.Hour)
			}
			out = append(out, marketdata.Event{Kind: marketdata.KindMark, Symbol: symbol, Time: t, MarkPrice: p, FundingRate: 0.0001, NextFunding: next})
		}
	}
	return out
}

func TestReplayIsDeterministicAndSane(t *testing.T) {
	evs := synthEvents(9000, 3, "ETHUSDC", -0.02, 0.1)
	spec := rotatingSpec("replay")
	a, err := RunReplay(evs, spec, replayInfo())
	if err != nil {
		t.Fatal(err)
	}
	b, err := RunReplay(evs, spec, replayInfo())
	if err != nil {
		t.Fatal(err)
	}
	ja, _ := json.Marshal(a)
	jb, _ := json.Marshal(b)
	if string(ja) != string(jb) {
		t.Fatalf("同样的事件和配置，回放结果必须逐位相同:\n%s\n%s", ja, jb)
	}
	if a.Trips == 0 || a.AutoCanceled != 0 || a.Liquidated || a.Events != len(evs) || a.Duration < time.Hour {
		t.Fatalf("回放结果不合理: %+v", a)
	}
	if math.Abs(a.Equity-(a.Principal+a.ReturnPct/100*a.Principal)) > 1e-6 {
		t.Fatalf("收益率与净值不一致")
	}
	if a.Funding == 0 {
		t.Fatalf("2 小时后应发生资金费结算")
	}
}

func TestReplayTouchVersusThroughFillModels(t *testing.T) {
	evs := synthEvents(9000, 5, "ETHUSDC", 0, 1)
	// 紧跟价格（idle_reanchor_grids=0），保证价格漂移时机器人始终在价格附近挂单、持续成交。
	active := json.RawMessage(`{"start_direction":"long","step_abs":5,"amount_quote":60,"base_orders":6,"round_limit":20,"idle_reanchor_grids":0,"stop_line_ratio":0.5}`)
	through := rotatingSpec("through")
	through.Params = active
	touch := rotatingSpec("touch")
	touch.Params = active
	touch.Sim.FillModel = "touch"
	a, err := RunReplay(evs, through, replayInfo())
	if err != nil {
		t.Fatal(err)
	}
	b, err := RunReplay(evs, touch, replayInfo())
	if err != nil {
		t.Fatal(err)
	}
	if a.TouchedNotFilled == 0 {
		t.Fatalf("穿价口径下应有触价但没成交的情况")
	}
	if b.TouchedNotFilled != 0 {
		t.Fatalf("触价口径不应有触价未成交: %d", b.TouchedNotFilled)
	}
	if b.Fills < a.Fills {
		t.Fatalf("触价口径的成交数不应少于穿价口径: %d < %d", b.Fills, a.Fills)
	}
}

func TestReplayErrors(t *testing.T) {
	evs := synthEvents(100, 1, "ETHUSDC", 0, 0.1)
	legacy := Spec{Name: "l", StrategyType: StrategyLegacy, Symbol: "ETHUSDC", Vault: VaultSpec{Principal: 1000}}
	if _, err := RunReplay(evs, legacy, replayInfo()); err == nil {
		t.Errorf("旧策略应报不支持")
	}
	if _, err := RunReplay(nil, rotatingSpec("x"), replayInfo()); err == nil {
		t.Errorf("没有事件应报错")
	}
	sol := rotatingSpec("sol")
	sol.Symbol = "SOLUSDT"
	if _, err := RunReplay(evs, sol, replayInfo()); err == nil {
		t.Errorf("事件里没有该交易对应报错")
	}
	tiny := rotatingSpec("tiny")
	tiny.Params = json.RawMessage(`{"step_abs":5,"amount_quote":1}`)
	if _, err := RunReplay(evs, tiny, replayInfo()); err == nil {
		t.Errorf("金额低于最小名义价值应在初始化时报错")
	}
}

func TestRecordingWritesReplayableFile(t *testing.T) {
	r := newRig(t)
	recDir := filepath.Join(t.TempDir(), "rec")
	r.svc = New(Deps{
		Store: r.st, Hub: marketdata.NewHub(), DataDir: r.dir, Tick: -1, RecordDir: recDir,
		Reader:    r.svc.d.Reader,
		StartFeed: r.feeds.start,
		Now:       func() time.Time { return r.clock },
	})
	id := r.createStart(rotatingSpec("rec"))
	for i := 0; i < 30; i++ {
		r.price(2000 - float64(i%5))
		r.step(id)
	}
	if err := r.svc.Stop(id); err != nil {
		t.Fatal(err)
	}
	files, _ := filepath.Glob(filepath.Join(recDir, "ETHUSDC-*.jsonl.gz"))
	if len(files) != 1 {
		t.Fatalf("应录制出 1 个文件: %v", files)
	}
	evs, err := marketdata.ReadFile(files[0])
	if err != nil || len(evs) < 60 {
		t.Fatalf("录制文件应能读回 >=60 个事件: %d %v", len(evs), err)
	}
	// 录下来的行情可以直接回放。
	if _, err := RunReplay(evs, rotatingSpec("from file"), replayInfo()); err != nil {
		t.Fatalf("回放录制文件失败: %v", err)
	}
	if st, _ := os.Stat(files[0]); st.Size() == 0 {
		t.Fatalf("录制文件不应为空")
	}
}
