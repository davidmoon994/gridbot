package bots

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"gridbot/exchange"
	"gridbot/exchange/virtual"
	"gridbot/manager"
	"gridbot/marketdata"
	"gridbot/risk"
	"gridbot/store"
	"gridbot/strategy/rotating"
)

// Deps 是 Service 的外部依赖（便于测试时替换）。
type Deps struct {
	Store *store.Store
	Hub   *marketdata.Hub
	// Reader 返回只读行情通道（真实的币安适配器，用公开接口即可）。懒加载，只取一次。
	Reader func() (virtual.MarketReader, error)
	// StartFeed 为某个交易对运行行情源，阻塞直到 ctx 结束。默认连接币安公共 WebSocket。
	StartFeed func(ctx context.Context, symbol string, hub *marketdata.Hub)
	// DataDir 存放每个旧策略机器人自己的数据库文件。
	DataDir string
	// AccountRules 读取真实账户的手续费率和维持保证金率（可选，需要在控制台配置了带 Key 的币安账户）。
	// 创建机器人时，没有明确填写的费率会用它补上。
	AccountRules func(ctx context.Context, symbol string) (*exchange.AccountRules, error)
	// RecordDir 非空时录制行情（每个交易对一个 .jsonl.gz 文件），默认关闭。
	RecordDir string
	// Tick >0 时覆盖每个机器人自己的 tick_interval_sec（仅用于测试）。
	// 负数表示手动模式：不启动后台循环，测试里用 Step 驱动。
	Tick         time.Duration
	SampleEvery  time.Duration // 净值采样间隔，默认 30 秒
	PersistEvery time.Duration // 状态持久化间隔，默认 10 秒
	Now          func() time.Time
	Logf         func(format string, args ...any)
}

// Service 管理全部机器人。
type Service struct {
	d Deps

	mu     sync.Mutex
	rts    map[string]*runtime
	feeds  map[string]*feedRef
	reader virtual.MarketReader
}

type feedRef struct {
	cancel context.CancelFunc
	count  int
	rec    *marketdata.Recorder
}

type logEntry struct {
	kind, msg string
	t         time.Time
}

type runtime struct {
	id   string
	spec Spec
	vex  *virtual.Virtual

	eng      *rotating.Engine // 新策略
	mgr      *manager.Manager // 旧策略（每个机器人一个 Manager，数据库也是各自独立的文件）
	legacySt *store.Store

	unsub  func()
	cancel context.CancelFunc
	done   chan struct{}

	mu          sync.Mutex
	logq        []logEntry
	halted      bool
	peak        float64
	peakMin     float64 // 回撤基准的下限：初始为本金；手动解除停机时重置为当时的净值
	alerts      map[string]bool
	lastPersist time.Time
	lastSample  time.Time
	lastErr     string
}

// New 创建 Service。
func New(d Deps) *Service {
	if d.SampleEvery <= 0 {
		d.SampleEvery = 30 * time.Second
	}
	if d.PersistEvery <= 0 {
		d.PersistEvery = 10 * time.Second
	}
	if d.Now == nil {
		d.Now = time.Now
	}
	if d.Logf == nil {
		d.Logf = func(string, ...any) {}
	}
	if d.StartFeed == nil {
		logf := d.Logf
		d.StartFeed = func(ctx context.Context, symbol string, hub *marketdata.Hub) {
			_ = (&marketdata.BinanceFeed{Symbols: []string{symbol}, Hub: hub, Logf: logf}).Run(ctx)
		}
	}
	if d.Hub == nil {
		d.Hub = marketdata.NewHub()
	}
	return &Service{d: d, rts: map[string]*runtime{}, feeds: map[string]*feedRef{}}
}

// Hub 返回行情中心（测试里用来直接发布事件）。
func (s *Service) Hub() *marketdata.Hub { return s.d.Hub }

func (s *Service) now() time.Time { return s.d.Now() }

func (s *Service) getReader() (virtual.MarketReader, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.reader != nil {
		return s.reader, nil
	}
	if s.d.Reader == nil {
		return nil, errors.New("bots: 未配置只读行情通道")
	}
	r, err := s.d.Reader()
	if err != nil {
		return nil, err
	}
	s.reader = r
	return r, nil
}

// ---- 创建 / 删除 ----

// Create 保存一个新机器人（不启动）。返回机器人 ID。
func (s *Service) Create(spec Spec) (string, error) {
	note := s.fillFromAccount(&spec)
	spec, err := spec.Normalize()
	if err != nil {
		return "", err
	}
	id := fmt.Sprintf("bot-%d", s.now().UnixMilli())
	for { // 同一毫秒创建多个时避免冲突
		if r, _ := s.d.Store.GetBot(id); r == nil {
			break
		}
		id += "x"
	}
	b, _ := json.Marshal(spec)
	if err := s.d.Store.SaveBot(store.BotRecord{ID: id, Name: spec.Name, StrategyType: spec.StrategyType, Symbol: spec.Symbol, SpecJSON: string(b), CreatedAt: s.now()}); err != nil {
		return "", err
	}
	_ = s.d.Store.LogBotEvent(id, "created", fmt.Sprintf("创建机器人：%s，策略 %s，金库 %.2f %s", spec.Name, spec.StrategyType, spec.Vault.Principal, spec.QuoteAsset), s.now())
	if note != "" {
		_ = s.d.Store.LogBotEvent(id, "info", note, s.now())
	}
	return id, nil
}

// fillFromAccount 用真实账户的费率和维持保证金率补全没有明确填写的模拟参数。返回一条说明（可为空）。
func (s *Service) fillFromAccount(spec *Spec) string {
	if s.d.AccountRules == nil || (spec.Sim.MakerFee != nil && spec.Sim.TakerFee != nil && spec.Sim.MaintMarginRate > 0) {
		return ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	r, err := s.d.AccountRules(ctx, strings.ToUpper(strings.TrimSpace(spec.Symbol)))
	if err != nil {
		return "未能读取账户费率，使用默认值：" + err.Error()
	}
	var used []string
	if spec.Sim.MakerFee == nil {
		v := r.MakerFee
		spec.Sim.MakerFee = &v
		used = append(used, fmt.Sprintf("maker %.4f%%", v*100))
	}
	if spec.Sim.TakerFee == nil {
		v := r.TakerFee
		spec.Sim.TakerFee = &v
		used = append(used, fmt.Sprintf("taker %.4f%%", v*100))
	}
	if spec.Sim.MaintMarginRate <= 0 && r.MaintMarginRate > 0 {
		spec.Sim.MaintMarginRate = r.MaintMarginRate
		used = append(used, fmt.Sprintf("维持保证金率 %.2f%%", r.MaintMarginRate*100))
	}
	if len(used) == 0 {
		return ""
	}
	return "已采用币安账户的真实参数：" + strings.Join(used, "，")
}

// Delete 停止并删除机器人及其全部数据。
func (s *Service) Delete(id string) error {
	if err := s.stop(id, false); err != nil {
		return err
	}
	if err := s.d.Store.DeleteBot(id); err != nil {
		return err
	}
	if s.d.DataDir != "" {
		_ = os.Remove(s.legacyDBPath(id))
	}
	return nil
}

func (s *Service) legacyDBPath(id string) string {
	return filepath.Join(s.d.DataDir, "bots", id+".db")
}

// ---- 启动 / 停止 ----

func (s *Service) loadSpec(rec *store.BotRecord) (Spec, error) {
	var spec Spec
	if err := json.Unmarshal([]byte(rec.SpecJSON), &spec); err != nil {
		return spec, fmt.Errorf("机器人配置损坏: %w", err)
	}
	return spec.Normalize()
}

// Start 启动机器人：恢复金库与策略状态、订阅行情、初始化策略并开始运行。
func (s *Service) Start(id string) error {
	s.mu.Lock()
	if _, ok := s.rts[id]; ok {
		s.mu.Unlock()
		return errors.New("机器人已在运行")
	}
	s.mu.Unlock()

	rec, err := s.d.Store.GetBot(id)
	if err != nil {
		return err
	}
	if rec == nil {
		return fmt.Errorf("机器人 %s 不存在", id)
	}
	spec, err := s.loadSpec(rec)
	if err != nil {
		return err
	}
	reader, err := s.getReader()
	if err != nil {
		return fmt.Errorf("无法获取行情通道: %w", err)
	}

	rt := &runtime{id: id, spec: spec, alerts: map[string]bool{}, done: make(chan struct{})}
	rt.vex = virtual.New(spec.VirtualConfig(), reader, virtual.Hooks{Log: func(kind, msg string) { rt.enqueueLog(kind, msg, s.now()) }})
	if rec.VaultState != "" {
		var snap virtual.Snapshot
		if err := json.Unmarshal([]byte(rec.VaultState), &snap); err != nil {
			return fmt.Errorf("金库状态损坏: %w", err)
		}
		rt.vex.Restore(snap)
	}

	ctx, cancel := context.WithCancel(context.Background())
	rt.cancel = cancel
	rt.unsub = s.d.Hub.Subscribe(spec.Symbol, rt.vex.Handle)
	s.acquireFeed(spec.Symbol)
	fail := func(err error) error {
		rt.unsub()
		cancel()
		s.releaseFeed(spec.Symbol)
		if rt.legacySt != nil {
			rt.legacySt.Close()
		}
		return err
	}

	switch spec.StrategyType {
	case StrategyRotating:
		cfg, err := spec.RotatingConfig()
		if err != nil {
			return fail(err)
		}
		rt.eng = rotating.New(cfg, rotating.Env{
			Equity:      rt.vex.CapacityEquity,
			FundingRate: func() (float64, bool) { return rt.vex.FundingRate(spec.Symbol) },
			Now:         s.now,
		})
		if rec.StrategyState != "" {
			if err := rt.eng.ImportState([]byte(rec.StrategyState)); err != nil {
				return fail(fmt.Errorf("策略状态损坏: %w", err))
			}
		}
		evs, err := rt.eng.Initialize(ctx, rt.vex)
		if err != nil {
			return fail(fmt.Errorf("策略初始化失败: %w", err))
		}
		for _, e := range evs {
			rt.enqueueLog(e.Type, e.Message, e.Time)
		}
	case StrategyLegacy:
		cfg, err := spec.LegacyConfig()
		if err != nil {
			return fail(err)
		}
		if s.d.DataDir == "" {
			return fail(errors.New("旧策略机器人需要配置数据目录"))
		}
		if err := os.MkdirAll(filepath.Join(s.d.DataDir, "bots"), 0o755); err != nil {
			return fail(err)
		}
		rt.legacySt, err = store.Open(s.legacyDBPath(id))
		if err != nil {
			return fail(fmt.Errorf("打开机器人数据库失败: %w", err))
		}
		rt.mgr = manager.New(risk.NewEngine(risk.DefaultLimits()), rt.legacySt)
		rt.mgr.SetExchange(rt.vex, "virtual", false, spec.QuoteAsset)
		if _, err := rt.mgr.StartGrid(cfg, time.Duration(spec.TickIntervalSec)*time.Second); err != nil {
			return fail(fmt.Errorf("启动旧策略失败: %w", err))
		}
	}

	s.mu.Lock()
	s.rts[id] = rt
	s.mu.Unlock()
	_ = s.d.Store.SetBotEnabled(id, true)
	rt.enqueueLog("started", "机器人已启动", s.now())
	s.flushLogs(rt)

	if s.d.Tick >= 0 {
		interval := time.Duration(spec.TickIntervalSec) * time.Second
		if s.d.Tick > 0 {
			interval = s.d.Tick
		}
		go s.loop(ctx, rt, interval)
	} else {
		close(rt.done)
	}
	return nil
}

// Stop 停止机器人（保留金库状态与持仓，下次启动继续）。
func (s *Service) Stop(id string) error { return s.stop(id, true) }

func (s *Service) stop(id string, markDisabled bool) error {
	s.mu.Lock()
	rt, ok := s.rts[id]
	if ok {
		delete(s.rts, id)
	}
	s.mu.Unlock()
	if !ok {
		if markDisabled {
			_ = s.d.Store.SetBotEnabled(id, false)
		}
		return nil
	}
	rt.cancel()
	<-rt.done
	rt.unsub()
	s.releaseFeed(rt.spec.Symbol)
	if rt.mgr != nil {
		rt.mgr.StopGrid(rt.spec.Symbol)
	}
	s.persist(rt)
	if markDisabled {
		rt.enqueueLog("stopped", "机器人已停止（金库与持仓状态已保存）", s.now())
	}
	s.flushLogs(rt)
	if rt.legacySt != nil {
		rt.legacySt.Close()
	}
	if markDisabled {
		return s.d.Store.SetBotEnabled(id, false)
	}
	return nil
}

// Shutdown 在进程退出前停止全部机器人，但保留"启用"标记，下次启动自动恢复。
func (s *Service) Shutdown() {
	s.mu.Lock()
	ids := make([]string, 0, len(s.rts))
	for id := range s.rts {
		ids = append(ids, id)
	}
	s.mu.Unlock()
	for _, id := range ids {
		_ = s.stop(id, false)
	}
}

// RestoreEnabled 启动全部"启用"状态的机器人（进程启动时调用）。
func (s *Service) RestoreEnabled() {
	recs, err := s.d.Store.ListBots()
	if err != nil {
		s.d.Logf("恢复机器人失败: %v", err)
		return
	}
	for _, r := range recs {
		if !r.Enabled {
			continue
		}
		if err := s.Start(r.ID); err != nil {
			s.d.Logf("恢复机器人 %s(%s) 失败: %v", r.Name, r.ID, err)
			_ = s.d.Store.LogBotEvent(r.ID, "error", "自动恢复失败: "+err.Error(), s.now())
			continue
		}
		s.d.Logf("已恢复机器人: %s (%s)", r.Name, r.ID)
	}
}

// ---- 行情源引用计数 ----

func (s *Service) acquireFeed(symbol string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if f, ok := s.feeds[symbol]; ok {
		f.count++
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	ref := &feedRef{cancel: cancel, count: 1}
	if s.d.RecordDir != "" {
		if err := os.MkdirAll(s.d.RecordDir, 0o755); err != nil {
			s.d.Logf("无法创建行情录制目录 %s: %v", s.d.RecordDir, err)
		} else {
			path := filepath.Join(s.d.RecordDir, fmt.Sprintf("%s-%s.jsonl.gz", symbol, s.now().UTC().Format("20060102-150405")))
			if rec, err := marketdata.NewSymbolRecorder(s.d.Hub, symbol, path); err != nil {
				s.d.Logf("无法开始录制行情 %s: %v", path, err)
			} else {
				ref.rec = rec
				s.d.Logf("正在录制 %s 行情到 %s", symbol, path)
			}
		}
	}
	s.feeds[symbol] = ref
	go s.d.StartFeed(ctx, symbol, s.d.Hub)
}

func (s *Service) releaseFeed(symbol string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f, ok := s.feeds[symbol]
	if !ok {
		return
	}
	f.count--
	if f.count <= 0 {
		f.cancel()
		if f.rec != nil {
			if err := f.rec.Close(); err != nil {
				s.d.Logf("关闭行情录制文件失败: %v", err)
			}
		}
		delete(s.feeds, symbol)
	}
}

// ---- 周期 ----

func (rt *runtime) enqueueLog(kind, msg string, t time.Time) {
	rt.mu.Lock()
	rt.logq = append(rt.logq, logEntry{kind: kind, msg: msg, t: t})
	rt.mu.Unlock()
}

func (s *Service) flushLogs(rt *runtime) {
	rt.mu.Lock()
	q := rt.logq
	rt.logq = nil
	rt.mu.Unlock()
	for _, e := range q {
		_ = s.d.Store.LogBotEvent(rt.id, e.kind, e.msg, e.t)
	}
}

func (s *Service) loop(ctx context.Context, rt *runtime, interval time.Duration) {
	defer close(rt.done)
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			s.step(ctx, rt)
		}
	}
}

// Step 手动推进一个周期（仅测试用，配合 Tick<0 的手动模式）。
func (s *Service) Step(id string) error {
	s.mu.Lock()
	rt, ok := s.rts[id]
	s.mu.Unlock()
	if !ok {
		return fmt.Errorf("机器人 %s 未在运行", id)
	}
	s.step(context.Background(), rt)
	return nil
}

func (s *Service) step(ctx context.Context, rt *runtime) {
	changed := false
	if rt.eng != nil && !rt.halted {
		evs, err := rt.eng.OnTick(ctx, rt.vex)
		rt.mu.Lock()
		if err != nil {
			if rt.lastErr != err.Error() {
				rt.lastErr = err.Error()
				rt.logq = append(rt.logq, logEntry{"error", "策略周期出错: " + err.Error(), s.now()})
			}
		} else {
			rt.lastErr = ""
		}
		rt.mu.Unlock()
		for _, e := range evs {
			rt.enqueueLog(e.Type, e.Message, e.Time)
			changed = true
		}
		rt.eng.AddFunding(rt.vex.DrainFunding())
		rt.vex.SetBanked(rt.eng.Banked())
	}
	if rt.vex.Liquidated() && !rt.halted {
		rt.halted = true
		rt.enqueueLog("liquidation", "金库已被强平，策略停止运行（需要在控制台调整本金或重建机器人）", s.now())
		changed = true
	}
	acc := rt.vex.Account()
	s.checkAlerts(rt, acc)
	s.checkFloor(ctx, rt, acc)

	now := s.now()
	if now.Sub(rt.lastSample) >= s.d.SampleEvery {
		rt.lastSample = now
		st := rt.vex.Stats()
		_ = s.d.Store.RecordBotEquity(rt.id, store.EquityPoint{
			Time: now, Equity: acc.Equity, CapacityEquity: acc.CapacityEquity, Unrealized: acc.Unrealized, UsedMargin: acc.UsedMargin,
			RealizedNet: acc.Wallet - acc.Principal, Fees: acc.Fees, Funding: acc.Funding, Banked: acc.Banked, Trips: st.ClosingFills,
		})
	}
	s.flushLogs(rt)
	if changed || now.Sub(rt.lastPersist) >= s.d.PersistEvery {
		s.persist(rt)
		rt.lastPersist = now
	}
}

// persist 保存策略状态和虚拟账户状态。
func (s *Service) persist(rt *runtime) {
	var strat string
	if rt.eng != nil {
		if b, err := rt.eng.ExportState(); err == nil {
			strat = string(b)
		}
	}
	vb, err := json.Marshal(rt.vex.Snapshot())
	if err != nil {
		s.d.Logf("序列化金库状态失败: %v", err)
		return
	}
	if err := s.d.Store.SaveBotState(rt.id, strat, string(vb)); err != nil {
		s.d.Logf("保存机器人状态失败 %s: %v", rt.id, err)
	}
}

// ---- 报警（只通知，不改变交易） ----

func (s *Service) checkAlerts(rt *runtime, acc virtual.AccountView) {
	fire := func(key string, cond, rearm bool, msg string) {
		rt.mu.Lock()
		defer rt.mu.Unlock()
		if cond && !rt.alerts[key] {
			rt.alerts[key] = true
			rt.logq = append(rt.logq, logEntry{"alert", msg, s.now()})
		} else if rearm {
			rt.alerts[key] = false
		}
	}
	rt.mu.Lock()
	if rt.peakMin == 0 {
		rt.peakMin = acc.Principal
	}
	if rt.peak < rt.peakMin {
		rt.peak = rt.peakMin
	}
	if acc.Equity > rt.peak {
		rt.peak = acc.Equity
	}
	peak := rt.peak
	rt.mu.Unlock()
	if peak > 0 {
		dd := (peak - acc.Equity) / peak
		for _, th := range []float64{0.20, 0.35} {
			fire(fmt.Sprintf("dd%.0f", th*100), dd >= th, dd < th*0.9,
				fmt.Sprintf("权益回撤达到 %.0f%%（净值 %.2f，峰值 %.2f）", th*100, acc.Equity, peak))
		}
	}
	if rt.eng != nil {
		v := rt.eng.View(0)
		net := int(math.Abs(float64(v.NetLots)))
		fire("net30", net >= 30, net < 27, fmt.Sprintf("净持仓达到 %d 笔（多 %d / 空 %d）", net, v.LongLots, v.ShortLots))
		if m := v.Config.StopLineRatio; m > 0 {
			fire("margin80", acc.MarginShare >= 0.8*m && !v.Stopped, acc.MarginShare < 0.7*m,
				fmt.Sprintf("保证金占比 %.1f%% 已接近停机线 %.0f%%", acc.MarginShare*100, m*100))
		}
	}
}

// checkFloor 是账户保底开关：净值从峰值回撤达到设定比例，冻结新策略（停止开新单，持仓和止盈单保留）。
func (s *Service) checkFloor(ctx context.Context, rt *runtime, acc virtual.AccountView) {
	floor := rt.spec.Vault.EquityFloorPct
	if floor <= 0 || rt.eng == nil || rt.halted {
		return
	}
	rt.mu.Lock()
	peak := rt.peak
	rt.mu.Unlock()
	if peak <= 0 {
		return
	}
	dd := (peak - acc.Equity) / peak * 100
	if dd < floor {
		return
	}
	evs := rt.eng.Freeze(ctx, rt.vex, fmt.Sprintf("账户保底：权益回撤 %.1f%% 达到设定的 %.0f%%（净值 %.2f，峰值 %.2f）", dd, floor, acc.Equity, peak))
	for _, e := range evs {
		rt.enqueueLog(e.Type, e.Message, e.Time)
		rt.enqueueLog("alert", e.Message, e.Time)
	}
}

// Resume 手动解除停机/冻结（仅新策略）。回撤基准重置为当前净值，避免刚解除又立刻触发保底。
func (s *Service) Resume(id string) error {
	s.mu.Lock()
	rt, ok := s.rts[id]
	s.mu.Unlock()
	if !ok {
		return errors.New("机器人未在运行")
	}
	if rt.eng == nil {
		return errors.New("只有轮换固定步长网格支持解除停机")
	}
	if !rt.eng.ClearStop() {
		return errors.New("机器人当前没有处于停机/冻结状态")
	}
	acc := rt.vex.Account()
	rt.mu.Lock()
	rt.peakMin, rt.peak = acc.Equity, acc.Equity // 回撤基准重置为当前净值
	rt.alerts = map[string]bool{}
	rt.mu.Unlock()
	rt.enqueueLog("resume", "已手动解除停机/冻结，回撤基准重置为当前净值", s.now())
	s.flushLogs(rt)
	s.persist(rt)
	return nil
}

// ---- 金库操作 ----

// AdjustVault 增减金库本金（运行中或已停止都可以）。
func (s *Service) AdjustVault(id string, delta float64) error {
	s.mu.Lock()
	rt, running := s.rts[id]
	s.mu.Unlock()
	if running {
		if err := rt.vex.Adjust(delta); err != nil {
			return err
		}
		rt.enqueueLog("vault", fmt.Sprintf("金库本金调整 %+.4f", delta), s.now())
		s.flushLogs(rt)
		s.persist(rt)
		return nil
	}
	rec, err := s.d.Store.GetBot(id)
	if err != nil {
		return err
	}
	if rec == nil {
		return fmt.Errorf("机器人 %s 不存在", id)
	}
	spec, err := s.loadSpec(rec)
	if err != nil {
		return err
	}
	v := virtual.New(spec.VirtualConfig(), nil, virtual.Hooks{})
	if rec.VaultState != "" {
		var snap virtual.Snapshot
		if err := json.Unmarshal([]byte(rec.VaultState), &snap); err != nil {
			return err
		}
		v.Restore(snap)
	}
	if err := v.Adjust(delta); err != nil {
		return err
	}
	vb, _ := json.Marshal(v.Snapshot())
	if err := s.d.Store.SaveBotState(id, rec.StrategyState, string(vb)); err != nil {
		return err
	}
	_ = s.d.Store.LogBotEvent(id, "vault", fmt.Sprintf("金库本金调整 %+.4f（机器人已停止）", delta), s.now())
	return nil
}

// IsRunning 报告机器人是否在运行。
func (s *Service) IsRunning(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.rts[id]
	return ok
}

// ---- 查询 ----

// Events 返回最近事件。
func (s *Service) Events(id string, limit int) ([]store.BotEvent, error) {
	return s.d.Store.RecentBotEvents(id, limit)
}

// Equity 返回净值采样序列。
func (s *Service) Equity(id string, limit int) ([]store.EquityPoint, error) {
	return s.d.Store.BotEquity(id, limit)
}

var _ exchange.Exchange = (*virtual.Virtual)(nil)
