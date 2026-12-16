package bots

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"gridbot/exchange"
	"gridbot/exchange/virtual"
	"gridbot/marketdata"
	"gridbot/store"
)

type stubReader struct{}

func (stubReader) GetTicker(ctx context.Context, s string) (*exchange.Ticker, error) {
	return &exchange.Ticker{Symbol: s, Price: 2000, Bid: 2000, Ask: 2000.1, Timestamp: time.Now()}, nil
}
func (stubReader) GetKlines(ctx context.Context, s, interval string, limit int) ([]exchange.Kline, error) {
	n := limit
	if n < 120 {
		n = 120
	}
	out := make([]exchange.Kline, n)
	t0 := time.Now().Add(-time.Duration(n) * 3 * time.Minute)
	for i := range out {
		c := 2000 + 3*math.Sin(float64(i)/5)
		out[i] = exchange.Kline{OpenTime: t0.Add(time.Duration(i) * 3 * time.Minute), Open: c, High: c + 2, Low: c - 2, Close: c, Volume: 10}
	}
	return out, nil
}
func (stubReader) GetSymbolInfo(ctx context.Context, s string) (*exchange.SymbolInfo, error) {
	return &exchange.SymbolInfo{Symbol: s, PricePrecision: 1, QuantityPrecision: 3, MinNotional: 5, MinQuantity: 0.001,
		TickSize: 0.1, StepSize: 0.001, MaxLeverage: 50}, nil
}

type feedLog struct {
	mu       sync.Mutex
	started  map[string]int
	stopped  map[string]int
	running  map[string]int
	byExFeed map[string]int // "交易所|交易对" → 启动次数
}

func newFeedLog() *feedLog {
	return &feedLog{started: map[string]int{}, stopped: map[string]int{}, running: map[string]int{}, byExFeed: map[string]int{}}
}

func (f *feedLog) start(ctx context.Context, exchangeType, symbol string, hub *marketdata.Hub) {
	f.mu.Lock()
	f.started[symbol]++
	f.byExFeed[exchangeType+"|"+symbol]++
	f.running[symbol]++
	f.mu.Unlock()
	<-ctx.Done()
	f.mu.Lock()
	f.stopped[symbol]++
	f.running[symbol]--
	f.mu.Unlock()
}

// get 读取行情源的启停计数。行情源是在后台协程里启停的，Start/Stop 返回时它可能还没落地，
// 所以读到“连续两次相同”才返回，避免测试依赖协程调度的快慢（慢机器上会随机失败）。
func (f *feedLog) get(m map[string]int, k string) int {
	read := func() int {
		f.mu.Lock()
		defer f.mu.Unlock()
		return m[k]
	}
	prev := read()
	for i := 0; i < 100; i++ {
		time.Sleep(20 * time.Millisecond)
		cur := read()
		if cur == prev {
			return cur
		}
		prev = cur
	}
	return prev
}

type rig struct {
	t     *testing.T
	st    *store.Store
	svc   *Service
	feeds *feedLog
	clock time.Time // 虚拟时钟：同时用作行情事件时间和 Service 的 Now
	dir   string
	// fakes 是测试里“真实账号”的替身，按 API Key 索引：BuildAccount 用账号的 Key 找到对应的替身。见 live_test.go。
	fakes map[string]*fakeReal
}

func newRig(t *testing.T) *rig {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "main.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	r := &rig{t: t, st: st, feeds: newFeedLog(), clock: time.Date(2026, 11, 25, 0, 0, 0, 0, time.UTC), dir: dir}
	r.svc = r.newService()
	return r
}

func (r *rig) newService() *Service {
	return New(Deps{
		Store: r.st, Hub: marketdata.NewHub(), DataDir: r.dir, Tick: -1,
		Reader:    func(exchangeType string) (virtual.MarketReader, error) { return stubReader{}, nil },
		StartFeed: r.feeds.start,
		BuildAccount: func(a store.TradingAccount) (exchange.Exchange, error) {
			if f, ok := r.fakes[a.APIKey]; ok {
				return f, nil
			}
			return nil, errors.New("API Key 无效")
		},
		SampleEvery: 30 * time.Second, PersistEvery: time.Second,
		Now: func() time.Time { return r.clock },
	})
}

func (r *rig) price(p float64) { r.priceOn(r.svc.Hub(), p) }

// priceOn 往指定交易所的行情中心发布一个价格（默认交易所的是 svc.Hub()）。
func (r *rig) priceOn(hub *marketdata.Hub, p float64) {
	r.clock = r.clock.Add(time.Second)
	bid := math.Floor(p*10) / 10
	hub.Publish(marketdata.Event{Kind: marketdata.KindBook, Symbol: "ETHUSDC", Time: r.clock, Bid: bid, Ask: bid + 0.1, BidQty: 5, AskQty: 5})
	hub.Publish(marketdata.Event{Kind: marketdata.KindTrade, Symbol: "ETHUSDC", Time: r.clock, Price: p, Qty: 0.5})
}

func (r *rig) step(id string) {
	r.t.Helper()
	if err := r.svc.Step(id); err != nil {
		r.t.Fatal(err)
	}
}

func rotatingSpec(name string) Spec {
	return Spec{
		Name: name, StrategyType: StrategyRotating, Symbol: "ETHUSDC",
		Params: json.RawMessage(`{"start_direction":"long","step_abs":5,"amount_quote":60,"base_orders":6,"round_limit":20,"profit_target":0,"idle_reanchor_grids":-1,"stop_line_ratio":0.5}`),
		Vault:  VaultSpec{Principal: 1000, Leverage: 10},
	}
}

func (r *rig) createStart(spec Spec) string {
	r.t.Helper()
	id, err := r.svc.Create(spec)
	if err != nil {
		r.t.Fatal(err)
	}
	if err := r.svc.Start(id); err != nil {
		r.t.Fatal(err)
	}
	return id
}

func TestSpecValidation(t *testing.T) {
	r := newRig(t)
	bad := map[string]func(*Spec){
		"名称为空":      func(s *Spec) { s.Name = " " },
		"未知策略":      func(s *Spec) { s.StrategyType = "nope" },
		"本金为 0":     func(s *Spec) { s.Vault.Principal = 0 },
		"交易对为空":     func(s *Spec) { s.Symbol = "" },
		"成交口径非法":    func(s *Spec) { s.Sim.FillModel = "magic" },
		"每格金额为 0":   func(s *Spec) { s.Params = json.RawMessage(`{"step_abs":5,"amount_quote":0}`) },
		"参数不是 JSON": func(s *Spec) { s.Params = json.RawMessage(`"x"`) },
	}
	for name, mod := range bad {
		s := rotatingSpec("x")
		mod(&s)
		if _, err := r.svc.Create(s); err == nil {
			t.Errorf("%s: 应被拒绝", name)
		}
	}
	ok := rotatingSpec("ok")
	sp, err := ok.Normalize()
	if err != nil {
		t.Fatal(err)
	}
	if sp.QuoteAsset != "USDC" || sp.Sim.FillModel != "trade_through" || sp.Sim.OrderLatencyMs != 200 || *sp.Sim.MakerFee != 0 || *sp.Sim.TakerFee != 0.0004 {
		t.Errorf("默认值不符: %+v", sp)
	}
	usdt := rotatingSpec("usdt")
	usdt.Symbol = "SOLUSDT"
	sp2, _ := usdt.Normalize()
	if sp2.QuoteAsset != "USDT" || *sp2.Sim.MakerFee != 0.0002 {
		t.Errorf("USDT 默认费率不符: %+v", sp2.Sim)
	}
}

func TestRotatingBotLifecycleAndRestart(t *testing.T) {
	r := newRig(t)
	id := r.createStart(rotatingSpec("ETH 新策略"))
	if r.feeds.get(r.feeds.started, "ETHUSDC") != 1 {
		t.Fatalf("应启动 1 个行情源")
	}
	r.price(2000)
	r.step(id)
	d, err := r.svc.Get(context.Background(), id)
	if err != nil || d == nil {
		t.Fatal(err)
	}
	if got := len(d.OpenOrders); got != 6 || d.Rotating == nil || d.Rotating.Direction != "long" {
		t.Fatalf("启动后应挂 6 张基础单: %d %+v", got, d.Rotating)
	}
	// 价格下探 → 入场成交 → 挂止盈
	for _, p := range []float64{1998, 1994, 1993} {
		r.price(p)
	}
	r.clock = r.clock.Add(time.Second)
	r.price(1993)
	r.step(id)
	d, _ = r.svc.Get(context.Background(), id)
	if d.Rotating.LongLots != 1 || d.Summary.Trips != 0 {
		t.Fatalf("应有 1 笔多头仓位: %+v", d.Rotating)
	}
	openBefore := len(d.OpenOrders)
	lotsBefore := d.Rotating.Lots

	// 停止：保留状态；离线查看数据一致
	if err := r.svc.Stop(id); err != nil {
		t.Fatal(err)
	}
	if rec, _ := r.st.GetBot(id); rec.Enabled || rec.StrategyState == "" || rec.VaultState == "" {
		t.Fatalf("停止后应保存状态且 enabled=false: %+v", rec)
	}
	if r.feeds.get(r.feeds.stopped, "ETHUSDC") != 1 {
		t.Fatalf("最后一个机器人停止后应关闭行情源")
	}
	off, _ := r.svc.Get(context.Background(), id)
	if off.Summary.Running || off.Rotating.LongLots != 1 || math.Abs(off.Summary.Equity-d.Summary.Equity) > 1e-9 {
		t.Fatalf("离线查看应与停止前一致: %+v vs %+v", off.Summary, d.Summary)
	}

	// 模拟进程重启：新的 Service，同一个数据库。
	r.svc = r.newService()
	if err := r.svc.Start(id); err != nil {
		t.Fatal(err)
	}
	r.price(1993)
	r.step(id)
	d2, _ := r.svc.Get(context.Background(), id)
	if len(d2.OpenOrders) != openBefore {
		t.Fatalf("重启恢复后挂单数 %d → %d，不应重复下单", openBefore, len(d2.OpenOrders))
	}
	if len(d2.Rotating.Lots) != len(lotsBefore) || d2.Rotating.Lots[0].EntryPrice != lotsBefore[0].EntryPrice {
		t.Fatalf("重启恢复后台账应一致")
	}
	// 价格回到止盈价：止盈成交，趟数 +1
	for _, p := range []float64{1996, 2000.5, 2001, 2002} {
		r.price(p)
	}
	r.price(2002)
	r.step(id)
	d3, _ := r.svc.Get(context.Background(), id)
	if d3.Summary.Trips != 1 || d3.Rotating.LongLots != 0 || d3.Rotating.Trips != 1 {
		t.Fatalf("重启后应能继续止盈: trips=%d lots=%d", d3.Summary.Trips, d3.Rotating.LongLots)
	}
	if evs, _ := r.svc.Events(id, 200); len(evs) == 0 {
		t.Fatalf("应有事件记录")
	}
}

func TestShutdownKeepsEnabledAndRestoreEnabled(t *testing.T) {
	r := newRig(t)
	id := r.createStart(rotatingSpec("a"))
	r.price(2000)
	r.step(id)
	r.svc.Shutdown()
	if rec, _ := r.st.GetBot(id); !rec.Enabled {
		t.Fatalf("Shutdown 应保留启用标记")
	}
	if r.svc.IsRunning(id) {
		t.Fatalf("Shutdown 后不应在运行")
	}
	r.svc = r.newService()
	r.svc.RestoreEnabled()
	if !r.svc.IsRunning(id) {
		t.Fatalf("RestoreEnabled 应自动恢复运行")
	}
	// 显式停止后不应再被恢复
	_ = r.svc.Stop(id)
	r.svc = r.newService()
	r.svc.RestoreEnabled()
	if r.svc.IsRunning(id) {
		t.Fatalf("显式停止的机器人不应被恢复")
	}
}

func TestTwoBotsShareOneFeedAndAreIsolated(t *testing.T) {
	r := newRig(t)
	a := r.createStart(rotatingSpec("A"))
	sb := rotatingSpec("B")
	sb.Params = json.RawMessage(`{"start_direction":"short","step_abs":8,"amount_quote":60,"base_orders":3,"round_limit":10,"idle_reanchor_grids":-1,"stop_line_ratio":0.5}`)
	sb.Vault.Principal = 500
	b := r.createStart(sb)
	if r.feeds.get(r.feeds.started, "ETHUSDC") != 1 || r.feeds.get(r.feeds.running, "ETHUSDC") != 1 {
		t.Fatalf("同一交易对应只连一份行情")
	}
	r.price(2000)
	r.step(a)
	r.step(b)
	da, _ := r.svc.Get(context.Background(), a)
	db, _ := r.svc.Get(context.Background(), b)
	if len(da.OpenOrders) != 6 || len(db.OpenOrders) != 3 {
		t.Fatalf("两个机器人各自挂单: %d / %d", len(da.OpenOrders), len(db.OpenOrders))
	}
	if da.Rotating.Direction != "long" || db.Rotating.Direction != "short" || da.Account.Principal != 1000 || db.Account.Principal != 500 {
		t.Fatalf("两个机器人的方向与金库应互相独立")
	}
	_ = r.svc.Stop(a)
	if r.feeds.get(r.feeds.running, "ETHUSDC") != 1 {
		t.Fatalf("还有机器人在用，行情源不应关闭")
	}
	_ = r.svc.Stop(b)
	if r.feeds.get(r.feeds.running, "ETHUSDC") != 0 {
		t.Fatalf("全部停止后应关闭行情源")
	}
}

func TestVaultAdjustAndDrawdownAlert(t *testing.T) {
	r := newRig(t)
	sp := rotatingSpec("alert")
	sp.Vault.Principal = 300 // 价格大跌会触发回撤报警
	sp.Params = json.RawMessage(`{"start_direction":"long","step_abs":5,"amount_quote":60,"base_orders":6,"round_limit":20,"idle_reanchor_grids":-1,"stop_line_ratio":0}`)
	id := r.createStart(sp)
	r.price(2000)
	r.step(id)
	for p := 1999.0; p >= 1800; p -= 1 { // 连续下跌（逐格穿越），持仓越攒越多
		r.price(p)
		r.step(id)
	}
	evs, _ := r.svc.Events(id, 500)
	alerts := 0
	for _, e := range evs {
		if e.Type == "alert" {
			alerts++
		}
	}
	if alerts == 0 {
		t.Fatalf("下跌后应触发权益回撤报警")
	}
	n := alerts
	for p := 1800.0; p >= 1790; p -= 1 { // 再跌一点：同一阈值不应重复报警
		r.price(p)
		r.step(id)
	}
	evs, _ = r.svc.Events(id, 500)
	alerts2 := 0
	for _, e := range evs {
		if e.Type == "alert" {
			alerts2++
		}
	}
	if alerts2 > n+1 { // 允许跨过下一个阈值多出 1 条
		t.Fatalf("同一阈值不应重复报警: %d → %d", n, alerts2)
	}

	// 运行中调整金库
	before, _ := r.svc.Get(context.Background(), id)
	if err := r.svc.AdjustVault(id, 50); err != nil {
		t.Fatal(err)
	}
	after, _ := r.svc.Get(context.Background(), id)
	if math.Abs(after.Account.Principal-before.Account.Principal-50) > 1e-9 {
		t.Fatalf("运行中增加本金: %v → %v", before.Account.Principal, after.Account.Principal)
	}
	// 停止后调整，再启动应保留
	_ = r.svc.Stop(id)
	if err := r.svc.AdjustVault(id, -20); err != nil {
		t.Fatal(err)
	}
	off, _ := r.svc.Get(context.Background(), id)
	if math.Abs(off.Account.Principal-(before.Account.Principal+30)) > 1e-9 {
		t.Fatalf("停止后调整本金: %v", off.Account.Principal)
	}
	if err := r.svc.AdjustVault(id, -1e6); err == nil {
		t.Fatalf("调整到非正本金应被拒绝")
	}
}

func TestEquitySamplingAndCompare(t *testing.T) {
	r := newRig(t)
	a := r.createStart(rotatingSpec("A"))
	b := r.createStart(rotatingSpec("B"))
	r.price(2000)
	for i := 0; i < 12; i++ {
		r.clock = r.clock.Add(31 * time.Second) // 每次都越过采样间隔
		p := 2000 - float64(i%4)*3
		r.price(p)
		r.step(a)
		r.step(b)
	}
	pts, _ := r.svc.Equity(a, 100)
	if len(pts) < 10 {
		t.Fatalf("应有净值采样: %d", len(pts))
	}
	items, err := r.svc.Compare([]string{a, b, "missing"})
	if err != nil || len(items) != 2 {
		t.Fatalf("对比应返回 2 个机器人（忽略不存在的）: %v %d", err, len(items))
	}
	for _, it := range items {
		if len(it.Series) < 10 || it.Summary.Principal != 1000 || it.Summary.MaxDrawdownPct < 0 {
			t.Fatalf("对比数据不符: %+v", it.Summary)
		}
	}
	list, _ := r.svc.List()
	if len(list) != 2 || !list[0].Running {
		t.Fatalf("列表不符: %+v", list)
	}
}

func TestDeleteRemovesEverything(t *testing.T) {
	r := newRig(t)
	id := r.createStart(rotatingSpec("del"))
	r.price(2000)
	r.step(id)
	if err := r.svc.Delete(id); err != nil {
		t.Fatal(err)
	}
	if rec, _ := r.st.GetBot(id); rec != nil {
		t.Fatalf("应已删除")
	}
	if evs, _ := r.svc.Events(id, 10); len(evs) != 0 {
		t.Fatalf("事件应一并删除")
	}
	if r.svc.IsRunning(id) || r.feeds.get(r.feeds.running, "ETHUSDC") != 0 {
		t.Fatalf("删除应先停止并关闭行情源")
	}
}

func TestStartFailureCleansUp(t *testing.T) {
	r := newRig(t)
	sp := rotatingSpec("tiny")
	sp.Params = json.RawMessage(`{"start_direction":"long","step_abs":5,"amount_quote":1}`) // 低于最小名义价值
	id, err := r.svc.Create(sp)
	if err != nil {
		t.Fatal(err) // 静态校验通过，交易所规则校验在启动时
	}
	if err := r.svc.Start(id); err == nil {
		t.Fatalf("低于最小名义价值应启动失败")
	}
	if r.svc.IsRunning(id) || r.feeds.get(r.feeds.running, "ETHUSDC") != 0 {
		t.Fatalf("启动失败应清理订阅和行情源")
	}
}

func TestLegacyBotRunsOnVirtualExchange(t *testing.T) {
	if testing.Short() {
		t.Skip("需要等待旧策略的后台循环")
	}
	r := newRig(t)
	sp := Spec{
		Name: "ETH 旧策略", StrategyType: StrategyLegacy, Symbol: "ETHUSDC", TickIntervalSec: 1,
		Params: json.RawMessage(`{"mode":"neutral","grid_count":4,"per_grid_quote_amount":50,"min_recenter_interval_sec":0}`),
		Vault:  VaultSpec{Principal: 1000, Leverage: 3},
	}
	id := r.createStart(sp)
	var d *Detail
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		d, _ = r.svc.Get(context.Background(), id)
		if d != nil && len(d.OpenOrders) > 0 {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if d == nil || len(d.OpenOrders) == 0 {
		t.Fatalf("旧策略应在虚拟交易所上挂出网格单")
	}
	if d.Legacy == nil || d.Spec.StrategyType != StrategyLegacy {
		t.Fatalf("应返回旧策略的快照")
	}
	if err := r.svc.Stop(id); err != nil {
		t.Fatal(err)
	}
	rec, _ := r.st.GetBot(id)
	if rec.VaultState == "" {
		t.Fatalf("停止后应保存金库状态")
	}
	var snap virtual.Snapshot
	if err := json.Unmarshal([]byte(rec.VaultState), &snap); err != nil || len(snap.Orders) == 0 {
		t.Fatalf("金库快照应包含旧策略的挂单: %v %d", err, len(snap.Orders))
	}
}

func TestEquityFloorFreezesAndManualResume(t *testing.T) {
	r := newRig(t)
	sp := rotatingSpec("floor")
	sp.Vault.Principal = 300
	sp.Vault.EquityFloorPct = 15
	sp.Params = json.RawMessage(`{"start_direction":"long","step_abs":5,"amount_quote":60,"base_orders":6,"round_limit":20,"idle_reanchor_grids":-1,"stop_line_ratio":0}`)
	id := r.createStart(sp)
	r.price(2000)
	r.step(id)
	for p := 1999.0; p >= 1800; p -= 1 {
		r.price(p)
		r.step(id)
	}
	d, _ := r.svc.Get(context.Background(), id)
	if !d.Rotating.Stopped || d.Rotating.StopKind != "floor" {
		t.Fatalf("回撤超过保底应冻结: %+v", d.Rotating)
	}
	nLots := len(d.Rotating.Lots)
	for p := 1799.0; p >= 1780; p -= 1 { // 继续下跌：冻结后不应再开仓
		r.price(p)
		r.step(id)
	}
	d2, _ := r.svc.Get(context.Background(), id)
	if len(d2.Rotating.Lots) != nLots {
		t.Fatalf("冻结后不应再开新单: %d → %d", nLots, len(d2.Rotating.Lots))
	}
	froze := 0
	evs, _ := r.svc.Events(id, 500)
	for _, e := range evs {
		if e.Type == "freeze" {
			froze++
		}
	}
	if froze != 1 {
		t.Fatalf("冻结事件应只记一次: %d", froze)
	}
	// 手动解除：回撤基准重置，不会立刻再次冻结。
	if err := r.svc.Resume(id); err != nil {
		t.Fatal(err)
	}
	if err := r.svc.Resume(id); err == nil {
		t.Fatalf("已解除后再次解除应报错")
	}
	r.price(1780)
	r.step(id)
	r.step(id)
	d3, _ := r.svc.Get(context.Background(), id)
	if d3.Rotating.Stopped {
		t.Fatalf("解除后回撤基准已重置，不应立刻再冻结")
	}
}

func TestResumeRejectsNonStoppedAndLegacy(t *testing.T) {
	r := newRig(t)
	id := r.createStart(rotatingSpec("x"))
	if err := r.svc.Resume(id); err == nil {
		t.Fatalf("没有停机时解除应报错")
	}
	if err := r.svc.Resume("nope"); err == nil {
		t.Fatalf("不存在的机器人应报错")
	}
	bad := rotatingSpec("bad")
	bad.Vault.EquityFloorPct = 100
	if _, err := r.svc.Create(bad); err == nil {
		t.Fatalf("保底回撤 100%% 应被拒绝")
	}
}

func TestCreateFillsMissingParamsFromAccountRules(t *testing.T) {
	r := newRig(t)
	calls := 0
	r.svc.d.AccountRules = func(ctx context.Context, symbol string) (*exchange.AccountRules, error) {
		calls++
		if symbol != "ETHUSDC" {
			t.Errorf("应按大写交易对查询: %s", symbol)
		}
		return &exchange.AccountRules{MakerFee: 0.00018, TakerFee: 0.00036, MaintMarginRate: 0.004}, nil
	}
	// 全部留空：用账户参数
	id, err := r.svc.Create(rotatingSpec("auto"))
	if err != nil {
		t.Fatal(err)
	}
	rec, _ := r.st.GetBot(id)
	sp, _ := r.svc.loadSpec(rec)
	if *sp.Sim.MakerFee != 0.00018 || *sp.Sim.TakerFee != 0.00036 || sp.Sim.MaintMarginRate != 0.004 {
		t.Fatalf("应采用账户参数: %+v", sp.Sim)
	}
	evs, _ := r.svc.Events(id, 10)
	found := false
	for _, e := range evs {
		if e.Type == "info" && strings.Contains(e.Message, "币安账户") {
			found = true
		}
	}
	if !found {
		t.Fatalf("应记录采用了账户参数: %+v", evs)
	}
	// 明确填写的不被覆盖
	zero := 0.0
	sp2 := rotatingSpec("explicit")
	sp2.Sim.MakerFee, sp2.Sim.TakerFee, sp2.Sim.MaintMarginRate = &zero, &zero, 0.01
	calls = 0
	id2, _ := r.svc.Create(sp2)
	rec2, _ := r.st.GetBot(id2)
	s2, _ := r.svc.loadSpec(rec2)
	if *s2.Sim.MakerFee != 0 || *s2.Sim.TakerFee != 0 || s2.Sim.MaintMarginRate != 0.01 || calls != 0 {
		t.Fatalf("明确填写的参数不应被覆盖、也不应查询账户: %+v calls=%d", s2.Sim, calls)
	}
	// 读取失败：回退默认值，创建仍然成功
	r.svc.d.AccountRules = func(ctx context.Context, symbol string) (*exchange.AccountRules, error) {
		return nil, errors.New("没有 Key")
	}
	id3, err := r.svc.Create(rotatingSpec("fallback"))
	if err != nil {
		t.Fatal(err)
	}
	rec3, _ := r.st.GetBot(id3)
	s3, _ := r.svc.loadSpec(rec3)
	if *s3.Sim.MakerFee != 0 || *s3.Sim.TakerFee != 0.0004 {
		t.Fatalf("读取失败应使用默认费率: %+v", s3.Sim)
	}
}

func TestHTTPAccountRulesEndpoint(t *testing.T) {
	r := newRig(t)
	rec, m := r.do("GET", "/api/bots/account-rules?symbol=ethusdc", nil)
	if rec.Code != 200 || m["available"] != false {
		t.Fatalf("未配置时应返回 available=false: %s", rec.Body.String())
	}
	r.svc.d.AccountRules = func(ctx context.Context, symbol string) (*exchange.AccountRules, error) {
		return &exchange.AccountRules{MakerFee: 0.0002, TakerFee: 0.0005, MaintMarginRate: 0.005, MaxLeverage: 75}, nil
	}
	_, m = r.do("GET", "/api/bots/account-rules?symbol=ethusdc", nil)
	if m["available"] != true || m["maker_fee"] != 0.0002 || m["max_leverage"] != float64(75) {
		t.Fatalf("返回不符: %v", m)
	}
	if rec, _ := r.do("GET", "/api/bots/account-rules", nil); rec.Code != 400 {
		t.Fatalf("缺少 symbol 应返回 400")
	}
}
