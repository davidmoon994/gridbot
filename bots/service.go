package bots

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"runtime/debug"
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
	// Reader 返回某个交易所的只读行情通道（该交易所的适配器，用公开接口即可）。每个交易所只取一次。
	// exchangeType 为 "binance_futures" 或 "okx"。
	Reader func(exchangeType string) (virtual.MarketReader, error)
	// StartFeed 为某个交易所的某个交易对运行行情源，阻塞直到 ctx 结束。默认连接该交易所的公共 WebSocket。
	StartFeed func(ctx context.Context, exchangeType, symbol string, hub *marketdata.Hub)
	// DataDir 存放每个旧策略机器人自己的数据库文件。
	DataDir string
	// AccountRules 读取真实账户的手续费率和维持保证金率（可选，需要在控制台配置了带 Key 的币安账户）。
	// 创建机器人时，没有明确填写的费率会用它补上。
	AccountRules func(ctx context.Context, symbol string) (*exchange.AccountRules, error)
	// BuildAccount 根据已绑定的真实账号（币安/OKX 实盘 API）构造交易所适配器，真实账号的机器人用它下单。
	BuildAccount func(a store.TradingAccount) (exchange.Exchange, error)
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

	mu      sync.Mutex
	rts     map[string]*runtime
	feeds   map[string]*feedRef
	readers map[string]virtual.MarketReader // 每个交易所一个只读行情通道
	hubs    map[string]*marketdata.Hub      // 每个交易所一个行情中心（默认交易所用 d.Hub）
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
	id         string
	spec       Spec
	legacyLive *legacyLiveVenue // 旧策略的实盘场所（其它为 nil）
	vex        *virtual.Virtual // 小金库（实盘机器人为 nil）
	feedEx     string           // 小金库机器人订阅行情的交易所
	v          venue            // 机器人实际交易的场所：虚拟金库或真实账号
	live       *liveVenue       // 真实账号的场所（虚拟机器人为 nil）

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
		d.StartFeed = func(ctx context.Context, exchangeType, symbol string, hub *marketdata.Hub) {
			if exchangeType == "okx" {
				_ = (&marketdata.OKXFeed{Symbols: []string{symbol}, Hub: hub, Logf: logf}).Run(ctx)
				return
			}
			_ = (&marketdata.BinanceFeed{Symbols: []string{symbol}, Hub: hub, Logf: logf}).Run(ctx)
		}
	}
	if d.Hub == nil {
		d.Hub = marketdata.NewHub()
	}
	return &Service{d: d, rts: map[string]*runtime{}, feeds: map[string]*feedRef{},
		readers: map[string]virtual.MarketReader{}, hubs: map[string]*marketdata.Hub{}}
}

// defaultExchange 是没有指定账号时（测试、历史数据）使用的交易所。
const defaultExchange = "binance_futures"

// Hub 返回默认交易所（币安）的行情中心（测试里用来直接发布事件）。
func (s *Service) Hub() *marketdata.Hub { return s.d.Hub }

// hubFor 返回某个交易所的行情中心。每个交易所一个，避免两个交易所的同名交易对（如 ETHUSDC）串行情。
func (s *Service) hubFor(exchangeType string) *marketdata.Hub {
	if exchangeType == "" || exchangeType == defaultExchange {
		return s.d.Hub
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	h, ok := s.hubs[exchangeType]
	if !ok {
		h = marketdata.NewHub()
		s.hubs[exchangeType] = h
	}
	return h
}

// exchangeTypeOf 返回机器人所属账号的交易所类型；没有账号时用默认交易所。账号不存在要报错，
// 不能悄悄改用别的交易所的行情。
func (s *Service) exchangeTypeOf(spec Spec) (string, error) {
	if spec.AccountID == "" {
		return defaultExchange, nil
	}
	a, err := s.d.Store.GetAccount(spec.AccountID)
	if err != nil {
		return "", err
	}
	if a == nil {
		return "", errors.New("机器人所属的账号不存在（可能已被解绑），请重新创建机器人或重新绑定账号")
	}
	return a.ExchangeType, nil
}

func (s *Service) now() time.Time { return s.d.Now() }

func (s *Service) getReader(exchangeType string) (virtual.MarketReader, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if r, ok := s.readers[exchangeType]; ok {
		return r, nil
	}
	if s.d.Reader == nil {
		return nil, errors.New("bots: 未配置只读行情通道")
	}
	r, err := s.d.Reader(exchangeType)
	if err != nil {
		return nil, err
	}
	s.readers[exchangeType] = r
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
	if spec.AccountID != "" { // 机器人必须属于一个已绑定的账号：创建时就拒绝不存在的账号，而不是等到启动才报错
		if a, err := s.d.Store.GetAccount(spec.AccountID); err != nil {
			return "", err
		} else if a == nil {
			return "", errors.New("所选的 API 账号不存在（可能已被解绑），请重新选择账号")
		}
	}
	if spec, err = spec.Freeze(); err != nil { // 创建时冻结参数，之后改默认值不影响这个机器人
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
	created := fmt.Sprintf("创建机器人：%s，策略 %s，金库 %.2f %s", spec.Name, spec.StrategyType, spec.Vault.Principal, spec.QuoteAsset)
	if spec.AccountID != "" {
		kind, money := "小金库（虚拟资金）", "金库本金"
		if spec.IsReal() {
			kind, money = "实盘（真实资金）", "分配资金"
		}
		created = fmt.Sprintf("创建机器人：%s，策略 %s，账号「%s」，%s，%s %.2f %s", spec.Name, spec.StrategyType, s.accountName(spec.AccountID), kind, money, spec.Vault.Principal, spec.QuoteAsset)
	}
	_ = s.d.Store.LogBotEvent(id, "created", created, s.now())
	if note != "" {
		_ = s.d.Store.LogBotEvent(id, "info", note, s.now())
	}
	return id, nil
}

// fillFromAccount 用真实账户的费率和维持保证金率补全没有明确填写的模拟参数。返回一条说明（可为空）。
func (s *Service) fillFromAccount(spec *Spec) string {
	if (spec.AccountID != "" && s.d.BuildAccount == nil) || (spec.AccountID == "" && s.d.AccountRules == nil) ||
		(spec.Sim.MakerFee != nil && spec.Sim.TakerFee != nil && spec.Sim.MaintMarginRate > 0) {
		return ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	r, err := s.rulesFor(ctx, spec.AccountID, strings.ToUpper(strings.TrimSpace(spec.Symbol)))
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
func (s *Service) Delete(id string) error { return s.delete(id, false) }

// DeleteForce 同 Delete，但即使真实账号上还有这个机器人的持仓/止盈单也照删（之后这些仓位需要手动处理）。
func (s *Service) DeleteForce(id string) error { return s.delete(id, true) }

func (s *Service) delete(id string, force bool) error {
	if rec, _ := s.d.Store.GetBot(id); rec != nil {
		if spec, err := s.loadSpec(rec); err == nil && spec.IsReal() && !force {
			if lv, err := s.offlineLive(rec, spec); err == nil && lv.eng != nil {
				// 入场单在停止时会被撤掉，不用保护；要保护的是已经成交的持仓和它们的止盈单。
				if v := lv.eng.View(0); len(v.Lots) > 0 {
					return fmt.Errorf("该机器人在交易所还有 %d 笔持仓（及对应的止盈单），直接删除会丢掉对它们的管理。"+
						"请先在币安手动平仓并撤掉止盈单，确认无误后再用“强制删除”", len(v.Lots))
				}
			}
		}
	}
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
	if spec.IsReal() {
		return s.startReal(id, rec, spec)
	}
	exType, err := s.exchangeTypeOf(spec)
	if err != nil {
		return err
	}
	reader, err := s.getReader(exType)
	if err != nil {
		return fmt.Errorf("无法获取行情通道: %w", err)
	}

	rt := &runtime{id: id, spec: spec, alerts: map[string]bool{}, done: make(chan struct{})}
	rt.vex = virtual.New(spec.VirtualConfig(), reader, virtual.Hooks{Log: func(kind, msg string) { rt.enqueueLog(kind, msg, s.now()) }})
	rt.v = rt.vex
	if rec.VaultState != "" {
		var snap virtual.Snapshot
		if err := json.Unmarshal([]byte(rec.VaultState), &snap); err != nil {
			return fmt.Errorf("金库状态损坏: %w", err)
		}
		rt.vex.Restore(snap)
	}

	ctx, cancel := context.WithCancel(context.Background())
	rt.cancel = cancel
	rt.feedEx = exType
	rt.unsub = s.hubFor(exType).Subscribe(spec.Symbol, rt.vex.Handle)
	s.acquireFeed(exType, spec.Symbol)
	fail := func(err error) error {
		rt.unsub()
		cancel()
		s.releaseFeed(exType, spec.Symbol)
		if rt.legacySt != nil {
			rt.legacySt.Close()
		}
		return err
	}

	switch spec.StrategyType {
	case StrategyRotating, StrategyShortOnly:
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
	if rt.unsub != nil { // 实盘机器人不订阅行情
		rt.unsub()
		s.releaseFeed(rt.feedEx, rt.spec.Symbol)
	}
	if rt.mgr != nil { // 旧策略：先停掉引擎，再撤单，否则引擎会把刚撤的单又挂回去
		rt.mgr.StopGrid(rt.spec.Symbol)
	}
	s.stopReal(rt) // 实盘：只撤入场单，持仓和止盈单保留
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

func feedKey(exchangeType, symbol string) string { return exchangeType + "|" + symbol }

func (s *Service) acquireFeed(exchangeType, symbol string) {
	hub := s.hubFor(exchangeType) // 先取（内部会加锁），再加锁登记
	s.mu.Lock()
	defer s.mu.Unlock()
	key := feedKey(exchangeType, symbol)
	if f, ok := s.feeds[key]; ok {
		f.count++
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	ref := &feedRef{cancel: cancel, count: 1}
	if s.d.RecordDir != "" {
		if err := os.MkdirAll(s.d.RecordDir, 0o755); err != nil {
			s.d.Logf("无法创建行情录制目录 %s: %v", s.d.RecordDir, err)
		} else {
			// 默认交易所（币安）沿用原来的文件名 {交易对}-{时间}.jsonl.gz，保证旧录制文件和回放工具照常可用；
			// 其它交易所加上交易所前缀，避免两个交易所的同名交易对录制到同一个文件。
			name := symbol
			if exchangeType != "" && exchangeType != defaultExchange {
				name = exchangeType + "-" + symbol
			}
			path := filepath.Join(s.d.RecordDir, fmt.Sprintf("%s-%s.jsonl.gz", name, s.now().UTC().Format("20060102-150405")))
			if rec, err := marketdata.NewSymbolRecorder(hub, symbol, path); err != nil {
				s.d.Logf("无法开始录制行情 %s: %v", path, err)
			} else {
				ref.rec = rec
				s.d.Logf("正在录制 %s 行情到 %s", symbol, path)
			}
		}
	}
	s.feeds[key] = ref
	go s.d.StartFeed(ctx, exchangeType, symbol, hub)
}

func (s *Service) releaseFeed(exchangeType, symbol string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f, ok := s.feeds[feedKey(exchangeType, symbol)]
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
		delete(s.feeds, feedKey(exchangeType, symbol))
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
			s.safeStep(ctx, rt)
		}
	}
}

// safeStep 执行一个周期，并把任何 panic 限制在当前机器人内：
// 否则一个机器人的策略代码出错会让整个进程退出，所有机器人（包括真实账号的）一起停。
func (s *Service) safeStep(ctx context.Context, rt *runtime) {
	defer func() {
		if r := recover(); r != nil {
			s.failBot(rt, r, debug.Stack())
		}
	}()
	s.step(ctx, rt)
}

// failBot 处理机器人的内部错误：停止这一个机器人（真实账号会撤掉入场单、保留持仓和止盈单），
// 并标记为未启用，避免重启后又反复崩溃。其它机器人完全不受影响。
func (s *Service) failBot(rt *runtime, reason any, stack []byte) {
	already := rt.halted
	rt.halted = true
	msg := fmt.Sprintf("机器人内部错误（panic），已自动停止，不影响其它机器人: %v", reason)
	rt.mu.Lock()
	rt.lastErr = msg
	rt.mu.Unlock()
	s.d.Logf("[故障隔离] 机器人 %s 发生内部错误并已停止，其它机器人不受影响: %v\n%s", rt.id, reason, stack)
	rt.enqueueLog("error", msg, s.now())
	if !already {
		go func() { _ = s.Stop(rt.id) }() // 另起协程：stop 要等当前循环退出，不能在循环里同步调用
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
	s.safeStep(context.Background(), rt)
	return nil
}

func (s *Service) step(ctx context.Context, rt *runtime) {
	changed := false
	if rt.eng != nil && !rt.halted {
		evs, err := rt.eng.OnTick(ctx, rt.v)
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
		rt.eng.AddFunding(rt.v.DrainFunding())
		rt.v.SetBanked(rt.eng.Banked())
	}
	if rt.v.Liquidated() && !rt.halted {
		rt.halted = true
		rt.enqueueLog("liquidation", "金库已被强平，策略停止运行（需要在控制台调整本金或重建机器人）", s.now())
		changed = true
	}
	acc := rt.v.Account()
	s.checkAlerts(rt, acc)
	s.checkFloor(ctx, rt, acc)

	now := s.now()
	if now.Sub(rt.lastSample) >= s.d.SampleEvery {
		rt.lastSample = now
		st := rt.v.Stats()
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
	var vb []byte
	if rt.vex != nil { // 真实账号没有金库状态，只保存策略台账
		var err error
		if vb, err = json.Marshal(rt.vex.Snapshot()); err != nil {
			s.d.Logf("序列化金库状态失败: %v", err)
			return
		}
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
	evs := rt.eng.Freeze(ctx, rt.v, fmt.Sprintf("账户保底：权益回撤 %.1f%% 达到设定的 %.0f%%（净值 %.2f，峰值 %.2f）", dd, floor, acc.Equity, peak))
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
	acc := rt.v.Account()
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
	if running && rt.vex == nil {
		return errors.New("真实账号的机器人没有金库，不支持调整本金；分配资金需要停止后删除重建")
	}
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
	if spec.IsReal() {
		return errors.New("真实账号的机器人没有金库，不支持调整本金；分配资金需要删除重建")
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
