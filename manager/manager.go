// Package manager 是运行时调度层：为每个交易对启动一个独立的网格交易协程，
// 周期性调用策略引擎的 OnTick，把产生的事件写入存储，并通过风控包装的
// 交易所实例保证所有下单都经过硬约束校验。
//
// Manager 支持在运行期间热切换底层交易所（绑定/解绑 API Key 时调用
// SetExchange），不需要重启进程。切换交易所时会先停止所有正在运行的网格
// （避免旧交易所上的挂单/仓位被新交易所的调度循环误操作）。
package manager

import (
	"context"
	"fmt"
	"log"
	"regexp"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"gridbot/exchange"
	"gridbot/risk"
	"gridbot/store"
	"gridbot/strategy"
)

// maxConsecutiveErrors 是某个网格连续执行失败多少次后自动停止（保护措施：
// 避免交易对拼写错误、API失效等问题导致无人值守时一直空转刷错误日志）。
//
// 只统计 isTransientError 判断为"不是临时性"的失败——也就是看起来像是
// 配置错误（交易对拼写错误、API密钥失效/权限不足、签名错误等重试也没用
// 的问题）才会很快触发暂停，这类问题继续空转没有意义，早点停下来提醒人
// 介入比较好。
const maxConsecutiveErrors = 5

// maxConsecutiveTransientErrors 是"临时性"失败（网络超时、交易所服务端
// 一过性错误等，大概率等一等自己就好）连续出现多少次才会触发暂停。
//
// 背景：之前所有失败不分青红皂白都计入同一个只有5次容错的计数器，交易所
// 一次几十秒的短暂抽风就能把网格永久停掉，必须靠人工发现、手动重启才能
// 恢复——这段时间里风控的止损保护也跟着完全失效，因为止损检查也是跟着
// tick走的。这里改成单独计数、给更高的容忍次数，让网格能够扛过这类短暂
// 抖动、自动恢复，不需要人工介入；但也不是无限重试，持续失败太久（默认
// tick间隔5秒 × 360 = 半小时）还是会停下来，避免真出问题时无人察觉。
const maxConsecutiveTransientErrors = 360

// isTransientError 判断一个 OnTick 失败看起来是不是"临时性"的——网络超时、
// 连接被重置、交易所服务端自己返回的"未知错误/服务不可用/请求过于频繁"
// 这类，大概率换个时间重试就好，不是需要人去介入修复的配置/权限问题。
//
// 故意保守：只对明确认识的几种模式放宽，其它一律按原来的方式处理（5次
// 就暂停）——没见过的错误宁可谨慎地快速停下来提醒人，也不要错误地把真正
// 的问题当成"无所谓，等等就好"而无限期放任不管。
func isTransientError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	patterns := []string{
		"context deadline exceeded",
		"context canceled",
		"timeout",
		"connection reset",
		"connection refused",
		"i/o timeout",
		"eof",
		"[-1000]", // Binance: UNKNOWN，服务端处理请求时发生未知错误
		"[-1001]", // Binance: DISCONNECTED
		"[-1003]", // Binance: TOO_MANY_REQUESTS
		"[-1016]", // Binance: SERVICE_SHUTTING_DOWN
		"502 ", "503 ", "504 ",
	}
	for _, p := range patterns {
		if strings.Contains(msg, p) {
			return true
		}
	}
	return false
}

// Trader 是单个交易对的运行状态
type Trader struct {
	Symbol  string
	engine  strategy.Strategy
	cancel  context.CancelFunc
	running bool

	mu sync.RWMutex
	// 盈亏快照写入的节流状态（见 recordPnL）
	pnlRecorded     bool
	pnlLastWrite    time.Time
	pnlLastRealized float64
	pnlLastPrune    time.Time
	// peakPnLPct 按持仓方向（多/空）分别记录历史最高浮盈百分比，
	// 用于风控引擎的回撤保护判断——neutral模式下多空仓位是独立的，
	// 不能共用一个峰值，否则会出现"多头刚开仓但空头已经在回撤"这类误判。
	peakPnLPct map[exchange.PositionSide]float64
	// lastPrice 记录"上一个tick周期"观察到的价格，用于风控引擎判断
	// 单次波动幅度是否触发极端行情熔断——不能用"当前价"和自己比较，
	// 那样永远不会触发。
	lastPrice float64
	// dailyBaselinePnL/dailyBaselineDate 用于计算"当日已实现盈亏"：
	// 每天第一次tick时把当时的累计已实现盈亏记为基准，之后
	// (当前累计已实现盈亏 - 基准) 就是当日盈亏，供风控引擎的
	// 每日亏损熔断使用。
	dailyBaselinePnL  float64
	dailyBaselineDate string

	// snap 是策略循环线程在每个周期末尾生成的快照缓存。旧引擎内部没有加锁，
	// HTTP 线程直接调用 engine.Snapshot 会与循环线程同时读写网格层的 map（数据竞争，
	// 严重时是 Go 的 "concurrent map read and map write" 致命错误），所以对外一律读这份缓存。
	snapMu   sync.Mutex
	snap     strategy.Snapshot
	haveSnap bool

	consecutiveErrors int
	// consecutiveTransientErrors 单独计数"看起来是临时性"的失败（网络超时、
	// 交易所服务端一过性错误等），不计入上面那个会触发快速自动暂停的计数器。
	// 见 maxConsecutiveTransientErrors 的注释。
	consecutiveTransientErrors int
	lastError                  string
	tickInterval               time.Duration
}

// Manager 管理所有交易对的 Trader 实例，以及当前生效的交易所连接
type Manager struct {
	rk *risk.Engine
	st *store.Store

	exMu       sync.RWMutex
	rawEx      exchange.Exchange
	guardedEx  *risk.GuardedExchange
	exchangeID string // 当前交易所标识，如 "paper"/"binance_futures"/"okx"
	isTestnet  bool   // 当前生效的凭证是测试网还是实盘（同一个exchangeID可能对应两套凭证）
	quoteAsset string // 当前交易所的计价货币，用于从余额列表里找到"净值"

	mu      sync.RWMutex
	traders map[string]*Trader

	rejects *rejectLimiter // 风控拒绝日志限流（同一类原因 10 分钟只记一次）
	// writePnL 写一行盈亏快照。默认写数据库；测试里替换成计数器，避免为了数“写了几次”真的写上千次库。
	writePnL func(symbol string, realized, positionQuote float64, at time.Time) error
	// now 返回当前时间，默认 time.Now；风控拒绝限流用它判断窗口，测试里换成可控时钟，不依赖真实时间的快慢。
	now func() time.Time
}

// New 创建一个尚未绑定交易所的 Manager，调用方需紧接着调用 SetExchange
// 设置初始交易所（通常是模拟盘或恢复的已绑定交易所）。
func New(rk *risk.Engine, st *store.Store) *Manager {
	return &Manager{
		rk:       rk,
		st:       st,
		traders:  map[string]*Trader{},
		rejects:  newRejectLimiter(rejectLogEvery),
		writePnL: st.RecordPnLSnapshot,
		now:      time.Now,
	}
}

// SetExchange 切换当前生效的交易所。会先停止所有正在运行的网格策略，
// 因为旧交易所上未成交的挂单/仓位在切换后不再被追踪，继续运行可能导致状态不一致。
// exchangeID 用于展示和持久化标识（如 "paper"/"binance_futures"/"okx"）；
// testnet 标记这次切换用的是测试网还是实盘凭证（同一个exchangeID可以有两套独立凭证，
// 详见 store.ExchangeCredential 的 (exchange_type, testnet) 复合主键设计）。
func (m *Manager) SetExchange(rawEx exchange.Exchange, exchangeID string, testnet bool, quoteAsset string) {
	for _, sym := range m.ListSymbols() {
		m.StopGrid(sym)
	}

	m.exMu.Lock()
	defer m.exMu.Unlock()
	m.rawEx = rawEx
	m.exchangeID = exchangeID
	m.isTestnet = testnet
	m.quoteAsset = quoteAsset
	m.guardedEx = risk.NewGuardedExchange(rawEx, m.rk, m.buildAccountState(), m.onRiskReject)
}

// buildAccountState 构造供风控引擎使用的账户状态查询函数。
// 注意：函数体内通过 m.RawExchange()/m.QuoteAsset() 动态读取当前交易所，
// 而不是在闭包创建时固定捕获，这样 SetExchange 切换后立刻对风控生效。
func (m *Manager) buildAccountState() risk.AccountStateProvider {
	return func(ctx context.Context, symbol string, orderQuoteAmount float64) (risk.AccountState, error) {
		rawEx := m.RawExchange()
		quoteAsset := m.QuoteAsset()

		balances, err := rawEx.GetBalances(ctx)
		if err != nil {
			return risk.AccountState{}, err
		}
		var equity float64
		for _, b := range balances {
			if b.Asset == quoteAsset {
				equity = b.Total
				break
			}
		}
		if equity == 0 && len(balances) > 0 {
			equity = balances[0].Total // 找不到指定计价资产时退化取第一个余额，避免风控因equity=0而全部拒单
		}

		m.mu.RLock()
		t, hasTrader := m.traders[symbol]
		m.mu.RUnlock()

		var trader *Trader
		if hasTrader {
			trader = t
		}
		positions, err := m.currentPositions(ctx, rawEx, trader, symbol)
		if err != nil {
			return risk.AccountState{}, err
		}
		var symbolPositionQuote, usedMargin float64
		for _, p := range positions {
			symbolPositionQuote += absF(p.Quantity) * p.MarkPrice
			usedMargin += p.MarginUsed
		}
		ticker, err := rawEx.GetTicker(ctx, symbol)
		if err != nil {
			return risk.AccountState{}, err
		}

		// PrevPrice 用"上一个tick周期"记录的价格，而不是当前价格本身，
		// 否则极端行情熔断永远不会触发（自己和自己比较，波动恒为0）。
		prevPrice := ticker.Price
		var dailyPnL float64
		var peakPct, curPct float64
		if hasTrader {
			t.mu.RLock()
			if t.lastPrice > 0 {
				prevPrice = t.lastPrice
			}
			baseline := t.dailyBaselinePnL
			baselineDate := t.dailyBaselineDate
			if len(positions) > 0 {
				peakPct = t.peakPnLPct[positions[0].PositionSide]
			}
			t.mu.RUnlock()

			today := time.Now().Format("2006-01-02")
			if baselineDate == today {
				currentRealized := t.engine.Core(ticker.Price).RealizedPnL
				dailyPnL = currentRealized - baseline
			}
		}
		if len(positions) > 0 && positions[0].EntryPrice > 0 {
			curPct = (ticker.Price - positions[0].EntryPrice) / positions[0].EntryPrice * 100 * positions[0].Leverage
		}

		return risk.AccountState{
			EquityQuote:             equity,
			UsedMarginQuote:         usedMargin,
			SymbolPositionQuote:     symbolPositionQuote,
			DailyRealizedPnL:        dailyPnL,
			LastPrice:               ticker.Price,
			PrevPrice:               prevPrice,
			PeakUnrealizedPnLPct:    peakPct,
			CurrentUnrealizedPnLPct: curPct,
		}, nil
	}
}

func absF(v float64) float64 {
	if v < 0 {
		return -v
	}
	return v
}

// RawExchange 暴露当前生效的原始（未包装）交易所实例，供 API 层查询余额/持仓等只读信息
func (m *Manager) RawExchange() exchange.Exchange {
	m.exMu.RLock()
	defer m.exMu.RUnlock()
	return m.rawEx
}

func (m *Manager) guardedExchange() *risk.GuardedExchange {
	m.exMu.RLock()
	defer m.exMu.RUnlock()
	return m.guardedEx
}

// ExchangeID 返回当前生效交易所的标识
func (m *Manager) ExchangeID() string {
	m.exMu.RLock()
	defer m.exMu.RUnlock()
	return m.exchangeID
}

// IsTestnet 判断当前生效的凭证是测试网还是实盘
func (m *Manager) IsTestnet() bool {
	m.exMu.RLock()
	defer m.exMu.RUnlock()
	return m.isTestnet
}

// IsSpotExchange 判断当前生效交易所是否为现货交易所（标识以 "_spot" 结尾）
func (m *Manager) IsSpotExchange() bool {
	return strings.HasSuffix(m.ExchangeID(), "_spot")
}

// currentPositions 统一获取"当前持仓"，屏蔽现货/合约的差异：
//   - 合约：直接查询交易所返回的真实持仓；
//   - 现货：交易所没有原生"持仓"概念（钱包余额可能还混有与本网格无关的资产），
//     改用网格引擎自己的记账数据（PositionSummary）合成一个虚拟持仓，
//     PositionSide 固定为多头（现货只能做多）。
func (m *Manager) currentPositions(ctx context.Context, rawEx exchange.Exchange, t *Trader, symbol string) ([]exchange.Position, error) {
	if !m.IsSpotExchange() {
		return rawEx.GetPositions(ctx, symbol)
	}
	if t == nil {
		return nil, nil
	}
	qty, avgEntry := t.engine.PositionSummary()
	if qty <= 0 {
		return nil, nil
	}
	ticker, err := rawEx.GetTicker(ctx, symbol)
	if err != nil {
		return nil, err
	}
	return []exchange.Position{{
		Symbol:        symbol,
		PositionSide:  exchange.PositionLong,
		Quantity:      qty,
		EntryPrice:    avgEntry,
		MarkPrice:     ticker.Price,
		Leverage:      1,
		MarginUsed:    qty * avgEntry, // 现货没有杠杆，占用资金=全部名义价值
		UnrealizedPnL: (ticker.Price - avgEntry) * qty,
	}}, nil
}

// QuoteAsset 返回当前交易所的计价货币
func (m *Manager) QuoteAsset() string {
	m.exMu.RLock()
	defer m.exMu.RUnlock()
	return m.quoteAsset
}

// StartGrid 为指定交易对启动（或重启）移动网格策略
// StartGrid 为指定交易对启动（或重启）移动网格策略。
// 返回值里的 Config 是校正过 MarketType 之后的最终版本（Go 结构体按值传递，
// 调用方传入的 cfg 不会被这里的修改影响，所以需要显式返回校正结果，
// 供调用方展示/持久化时使用准确的数据，而不是调用方自己那份未校正的副本）。
func (m *Manager) StartGrid(cfg strategy.Config, tickInterval time.Duration) (strategy.Config, error) {
	// MarketType 以"当前实际生效的交易所"为准，不信任调用方传入的值——
	// 避免界面/客户端状态过期导致"现货交易所却按合约语义启动网格"这种错配。
	if m.IsSpotExchange() {
		cfg.MarketType = "spot"
	} else {
		cfg.MarketType = "futures"
	}
	if err := cfg.Validate(); err != nil {
		return cfg, err
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	if existing, ok := m.traders[cfg.Symbol]; ok && existing.running {
		existing.cancel()
	}

	engine := strategy.NewEngine(cfg)
	// 从本地数据库接着上一次记录的累计已实现盈亏往下算，而不是每次启动/重启
	// 都假装"从没盈利过"从0开始——不这样做的话，24小时/一周/一季度/半年/
	// 一年窗口盈亏会在每次重启时被腰斩：重启前的盈亏凭空消失，窗口里的
	// "今天"看起来会比实际少赚很多。
	if points, err := m.st.PnLHistory(cfg.Symbol, 1); err == nil && len(points) > 0 {
		engine.SeedRealizedPnL(points[0].RealizedPnL)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t := &Trader{
		Symbol:       cfg.Symbol,
		engine:       engine,
		cancel:       cancel,
		running:      true,
		tickInterval: tickInterval,
		peakPnLPct:   map[exchange.PositionSide]float64{},
	}
	// 循环线程启动之前先生成一份初始快照，这时还没有并发，可以安全读取。
	if lv, ok := t.engine.(strategy.LegacyViewer); ok {
		t.snap, t.haveSnap = lv.Snapshot(0), true
	}
	m.traders[cfg.Symbol] = t

	_ = m.st.SaveGridConfig(cfg.Symbol, cfg, true)
	_ = m.st.LogEvent(cfg.Symbol, "info", "启动移动网格策略", time.Now())

	go m.runLoop(ctx, t)
	return cfg, nil
}

// StopGrid 停止某交易对的网格策略（不会自动撤单/平仓，避免误操作导致仓位失控）
func (m *Manager) StopGrid(symbol string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if t, ok := m.traders[symbol]; ok && t.running {
		t.cancel()
		t.running = false
		_ = m.st.LogEvent(symbol, "info", "停止移动网格策略", time.Now())
	}
	// 持久化停止状态：不这样做的话，下次程序重启时 restoreGrids 只看数据库里
	// 保存的 enabled 字段，会把这个已经被手动停止的网格当成"之前在跑的"
	// 重新拉起来——"停止"就变成了只在这次进程运行期间有效，不是真正停止。
	_ = m.st.SetGridEnabled(symbol, false)
}

// DeleteGrid 彻底删除一个交易对：必须先停止（不允许删除正在运行的网格，
// 避免删掉之后这个交易对的仓位/挂单彻底失去追踪），删除本地数据库里的全部
// 记录（配置、事件日志、已实现盈亏历史），并从内存里移除。
//
// 跟 StopGrid 一样，这里不会、也没有能力去撤销/平掉交易所上任何遗留的挂单
// 或持仓——删除前务必自己去交易所确认清楚，软件这边删掉之后就再也不会
// 提示你处理它们了。
func (m *Manager) DeleteGrid(symbol string) error {
	m.mu.Lock()
	t, ok := m.traders[symbol]
	if !ok {
		m.mu.Unlock()
		return fmt.Errorf("交易对 %s 不存在", symbol)
	}
	if t.running {
		m.mu.Unlock()
		return fmt.Errorf("交易对 %s 正在运行中，请先停止再删除", symbol)
	}
	delete(m.traders, symbol)
	m.mu.Unlock()

	return m.st.DeleteGridData(symbol)
}

func (m *Manager) runLoop(ctx context.Context, t *Trader) {
	ticker := time.NewTicker(t.tickInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			m.safeTick(ctx, t)
		}
	}
}

// safeTick 执行一个周期。策略代码 panic 时只停止这一个网格，其它网格和机器人不受影响——
// 否则一个未捕获的 panic 会让整个进程退出，所有机器人一起停。
func (m *Manager) safeTick(ctx context.Context, t *Trader) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("[故障隔离] %s 内部错误（panic），已停止该网格，其它网格不受影响: %v\n%s", t.Symbol, r, debug.Stack())
			_ = m.st.LogEvent(t.Symbol, "auto_paused", fmt.Sprintf("策略内部错误（panic），已自动停止该网格，不影响其它网格: %v", r), time.Now())
			go m.StopGrid(t.Symbol) // 另起协程，避免 panic 时持有的锁阻塞当前循环
		}
	}()
	m.tick(ctx, t)
}

func (m *Manager) tick(ctx context.Context, t *Trader) {
	// 无论从哪条路径退出（含强制平仓后的提前返回），都在循环线程里刷新一次快照缓存，
	// 保证 HTTP 读到的是最新状态（见 Trader.snap 的说明）。
	var snapPrice float64
	defer m.refreshSnap(t, &snapPrice)
	guardedEx := m.guardedExchange()
	rawEx := m.RawExchange()
	if guardedEx == nil || rawEx == nil {
		return
	}

	// 每天第一次tick时重置"当日已实现盈亏"基准，必须在调用 OnTick 之前完成，
	// 因为 OnTick 内部下单会触发风控校验，风控校验需要用到当天的基准值。
	today := time.Now().Format("2006-01-02")
	t.mu.Lock()
	if t.dailyBaselineDate != today {
		t.dailyBaselineDate = today
		t.dailyBaselinePnL = t.engine.Core(0).RealizedPnL
	}
	t.mu.Unlock()

	// 独立检测一次极端行情 + 止损保护，完全不依赖本轮 OnTick 是否成功——
	// 这两项都要先于 OnTick 执行，而且无论 OnTick 本轮成不成功都要照常跑完。
	//
	// 背景：之前止损检查（ShouldForceClose）是写在 OnTick 成功之后才会走到的
	// 代码路径里的。只要 OnTick 本轮因为任何原因失败（哪怕是我们现在特意
	// 放宽容忍、允许自动重试的"临时性"失败，比如交易所一次持续几分钟甚至
	// 更久的服务异常），这一整个tick周期止损保护就会被跳过——容忍失败的
	// 时间窗口拉得越长（比如半小时），止损失效的时间窗口就跟着拉得一样长，
	// 恰恰是在交易所不稳定、最需要这道保护兜底的时候，它反而最可能失效。
	// 现在把它提到最前面、独立执行，跟 OnTick 本轮是否成功彻底脱钩。
	ticker, tickerErr := rawEx.GetTicker(ctx, t.Symbol)
	if tickerErr == nil {
		snapPrice = ticker.Price
	}
	if tickerErr == nil {
		t.mu.RLock()
		prevPrice := t.lastPrice
		t.mu.RUnlock()
		m.rk.CheckPriceMove(ticker.Price, prevPrice)

		t.mu.Lock()
		t.lastPrice = ticker.Price
		t.mu.Unlock()

		m.checkStopLoss(ctx, guardedEx, rawEx, t, ticker.Price)
	}

	events, err := t.engine.OnTick(ctx, guardedEx)
	if err != nil {
		transient := isTransientError(err)

		t.mu.Lock()
		t.lastError = err.Error()
		if transient {
			t.consecutiveTransientErrors++
		} else {
			t.consecutiveErrors++
		}
		count, transientCount := t.consecutiveErrors, t.consecutiveTransientErrors
		t.mu.Unlock()

		if transient {
			_ = m.st.LogEvent(t.Symbol, "warning", fmt.Sprintf(
				"（判定为临时性失败，第%d次，不计入快速暂停计数）%s", transientCount, err.Error()), time.Now())
		} else {
			_ = m.st.LogEvent(t.Symbol, "error", err.Error(), time.Now())
		}

		if count >= maxConsecutiveErrors {
			_ = m.st.LogEvent(t.Symbol, "auto_paused", fmt.Sprintf(
				"连续 %d 次执行失败（非临时性错误），已自动停止该网格，请检查交易对拼写/网络/交易所凭证是否正确后手动重新启动",
				count), time.Now())
			log.Printf("[自动暂停] %s 连续 %d 次执行失败（非临时性错误），已自动停止", t.Symbol, count)
			m.StopGrid(t.Symbol)
		} else if transientCount >= maxConsecutiveTransientErrors {
			_ = m.st.LogEvent(t.Symbol, "auto_paused", fmt.Sprintf(
				"连续 %d 次临时性失败（约%d分钟），交易所可能持续异常，已自动停止该网格，请检查网络/交易所状态后手动重新启动",
				transientCount, transientCount*int(t.tickInterval/time.Second)/60), time.Now())
			log.Printf("[自动暂停] %s 连续 %d 次临时性失败，已自动停止", t.Symbol, transientCount)
			m.StopGrid(t.Symbol)
		}
		return
	}
	t.mu.Lock()
	t.consecutiveErrors = 0
	t.consecutiveTransientErrors = 0
	t.mu.Unlock()

	for _, e := range events {
		_ = m.st.LogEvent(t.Symbol, e.Type, e.Message, e.Time)
	}

	if ticker2, err := rawEx.GetTicker(ctx, t.Symbol); err == nil {
		core := t.engine.Core(ticker2.Price)
		m.recordPnL(t, core.RealizedPnL, core.TotalPositionQuote, time.Now())
		snapPrice = ticker2.Price
	}
}

// refreshSnap 在循环线程里重新生成旧版快照缓存。
func (m *Manager) refreshSnap(t *Trader, price *float64) {
	lv, ok := t.engine.(strategy.LegacyViewer)
	if !ok {
		return
	}
	snap := lv.Snapshot(*price)
	t.snapMu.Lock()
	t.snap, t.haveSnap = snap, true
	t.snapMu.Unlock()
}

// checkStopLoss 更新历史最高浮盈百分比（按持仓方向分别记录），并检查是否需要
// 触发回撤保护性强平——真正对交易所下达市价平仓单，不只是记录日志。
//
// currentPositions 会根据当前是否为现货交易所自动选择数据来源（合约查交易所
// 真实持仓；现货用网格引擎自己的记账合成虚拟持仓）。
//
// 故意独立于 OnTick 调用、独立于 engine 内部状态，哪怕本轮 OnTick 失败（无论
// 是被判定为临时性、允许继续容忍重试的失败，还是即将触发自动暂停的失败），
// 止损检查都照常执行——止损保护不能被"网格这一轮没能正常跑完"连带拖累失效。
func (m *Manager) checkStopLoss(ctx context.Context, guardedEx, rawEx exchange.Exchange, t *Trader, currentPrice float64) {
	positions, err := m.currentPositions(ctx, rawEx, t, t.Symbol)
	if err != nil {
		return
	}
	for _, p := range positions {
		if p.EntryPrice <= 0 {
			continue
		}
		pct := (currentPrice - p.EntryPrice) / p.EntryPrice * 100 * p.Leverage
		if p.PositionSide == exchange.PositionShort {
			pct = -pct
		}

		t.mu.Lock()
		if pct > t.peakPnLPct[p.PositionSide] {
			t.peakPnLPct[p.PositionSide] = pct
		}
		curPeak := t.peakPnLPct[p.PositionSide]
		t.mu.Unlock()

		state := risk.AccountState{
			PeakUnrealizedPnLPct:    curPeak,
			CurrentUnrealizedPnLPct: pct,
			StopLossPct:             t.engine.StopLossPct(), // 这个网格自己配置的止损线，0=用默认值
		}
		shouldClose, reason := m.rk.ShouldForceClose(state)
		if !shouldClose {
			continue
		}

		_ = m.st.LogEvent(t.Symbol, "force_close", reason, time.Now())
		log.Printf("[强制平仓保护] %s(%s): %s", t.Symbol, p.PositionSide, reason)

		closeSide := exchange.SideSell
		if p.PositionSide == exchange.PositionShort {
			closeSide = exchange.SideBuy
		}
		closeOrder, closeErr := guardedEx.PlaceOrder(ctx, exchange.OrderRequest{
			Symbol:       t.Symbol,
			Side:         closeSide,
			PositionSide: p.PositionSide,
			Type:         exchange.OrderTypeMarket,
			Quantity:     p.Quantity,
			ReduceOnly:   true,
			// 用毫秒级时间戳（13位）而不是纳秒级（19位）：币安要求
			// ClientOrderID总长度不超过36个字符，"symbol-FORCECLOSE-纳秒时间戳"
			// 这种拼法对长一点的交易对名称很容易超限（之前线上就是因为超限
			// 导致强平下单直接失败，风控保护形同虚设），换成更短的标签
			// 和毫秒精度，留出安全余量。
			ClientOrderID: fmt.Sprintf("%s-FC-%d", t.Symbol, time.Now().UnixMilli()),
		})
		if closeErr != nil {
			_ = m.st.LogEvent(t.Symbol, "error", "强平下单失败: "+closeErr.Error(), time.Now())
			log.Printf("[强平下单失败] %s(%s): %v", t.Symbol, p.PositionSide, closeErr)
			continue
		}
		_ = m.st.LogEvent(t.Symbol, "force_close", fmt.Sprintf("已对 %s 方向下达市价平仓单，数量=%.6f", p.PositionSide, p.Quantity), time.Now())

		// 把这次强平的盈亏记进已实现盈亏。成交均价优先用订单回报里的真实值；
		// 市价单刚下出去时交易所往往还没回填均价，这时退而用下单时刻的行情价
		// 估算，并在日志里注明是估算值（不含手续费）。
		closePx, pxSource := currentPrice, "市价估算"
		if closeOrder != nil && closeOrder.AvgFillPrice > 0 {
			closePx, pxSource = closeOrder.AvgFillPrice, "成交均价"
		}
		pnl := (closePx - p.EntryPrice) * p.Quantity
		if p.PositionSide == exchange.PositionShort {
			pnl = -pnl
		}
		t.engine.AddRealizedPnL(pnl)
		_ = m.st.LogEvent(t.Symbol, "force_close", fmt.Sprintf(
			"强平盈亏已计入已实现盈亏：成本=%.4f 平仓价=%.4f（%s）数量=%.6f 盈亏=%.4f",
			p.EntryPrice, closePx, pxSource, p.Quantity, pnl), time.Now())

		t.mu.Lock()
		t.peakPnLPct[p.PositionSide] = 0
		t.mu.Unlock()

		// 只精确清理这个方向涉及的层（已成交的持仓层+其配对止盈挂单），
		// 不影响该网格上其它方向、其它未成交层的正常挂单——之前这里统一
		// 调用 ForceReset 把整个网格所有层全部撤单清空重建，代价是只要
		// 有一层触发保护线，其它运行正常的层也会被一起打断重来，震荡
		// 行情下这道保护线容易被频繁触发，等于让"网格被腰斩重建"变成
		// 了家常便饭，额外增加撤单/重挂成本和吃单手续费。
		for _, ev := range t.engine.ResetPositionSide(ctx, guardedEx, p.PositionSide) {
			_ = m.st.LogEvent(t.Symbol, ev.Type, ev.Message, ev.Time)
			log.Printf("[%s] %s: %s", t.Symbol, ev.Type, ev.Message)
		}
	}
}

// Snapshot 返回某交易对当前网格状态快照
func (m *Manager) Snapshot(ctx context.Context, symbol string) (strategy.Snapshot, bool) {
	m.mu.RLock()
	t, ok := m.traders[symbol]
	m.mu.RUnlock()
	if !ok {
		return strategy.Snapshot{}, false
	}
	// 旧版快照结构只有旧策略（ema_atr_grid）提供；新策略走各自的详情接口。
	if _, ok := t.engine.(strategy.LegacyViewer); !ok {
		return strategy.Snapshot{}, false
	}
	// 读循环线程生成的快照缓存，不直接访问引擎内部状态（见 Trader.snap 的说明）。
	t.snapMu.Lock()
	snap, have := t.snap, t.haveSnap
	t.snapMu.Unlock()
	if !have {
		return strategy.Snapshot{}, false
	}
	if snap.StopLossPct <= 0 {
		// 没有单独配置的网格（含旧配置）：显示风控引擎实际在用的默认止损线
		snap.StopLossPct = m.rk.DefaultStopLossPct()
	}
	if !t.running {
		// 网格没有运行时，"当前使用的杠杆倍数"这个说法本身就没有意义——
		// 配置里存的杠杆值跟"现在实际生效"是两回事，显示成0而不是配置里
		// 的旧值，避免让人以为一个没在跑的网格还在按某个杠杆承担风险。
		snap.Leverage = 0
		snap.StopLossPct = 0
	}
	return snap, true
}

// PnLWindow 是固定几个时间窗口的已实现盈亏变化量（不是累计总盈亏，是"这个
// 窗口期间新增了多少"）。
type PnLWindow struct {
	Last24h  float64 `json:"last_24h"`
	Last7d   float64 `json:"last_7d"`
	Last90d  float64 `json:"last_90d"`  // 一季度，按90天算
	Last180d float64 `json:"last_180d"` // 半年，按180天算
	Last365d float64 `json:"last_365d"` // 一年
}

// PnLWindows 计算某个交易对最近24小时/一周/一季度/半年/一年的已实现盈亏变化。
//
// 完全基于本地数据库里的历史快照计算，跟这个网格现在是不是在运行、engine
// 实例还在不在内存里都没有关系——网格哪怕已经停止运行，只要数据库里有
// 历史记录，这几个窗口的数字依然是准的，不会因为网格被停掉或者进程重启
// 就归零或者消失。
//
// 每个窗口 = 当前累计已实现盈亏 - 窗口起点那一刻的累计已实现盈亏。如果数据库
// 里压根没有那么早的记录（比如这个网格运行的时间比查询的窗口还短），起点
// 按0算——这种情况下窗口期里确实没有更早的基准可减，全部历史都应该算在
// 这个窗口以内，而不是漏算。
func (m *Manager) PnLWindows(symbol string) (PnLWindow, bool, error) {
	latestPoints, err := m.st.PnLHistory(symbol, 1)
	if err != nil {
		return PnLWindow{}, false, err
	}
	if len(latestPoints) == 0 {
		return PnLWindow{}, false, nil
	}
	latest := latestPoints[0].RealizedPnL
	now := time.Now()

	window := func(d time.Duration) (float64, error) {
		base, found, err := m.st.RealizedPnLAsOf(symbol, now.Add(-d))
		if err != nil {
			return 0, err
		}
		if !found {
			base = 0
		}
		return latest - base, nil
	}

	var w PnLWindow
	for _, pair := range []struct {
		dst *float64
		d   time.Duration
	}{
		{&w.Last24h, 24 * time.Hour},
		{&w.Last7d, 7 * 24 * time.Hour},
		{&w.Last90d, 90 * 24 * time.Hour},
		{&w.Last180d, 180 * 24 * time.Hour},
		{&w.Last365d, 365 * 24 * time.Hour},
	} {
		v, err := window(pair.d)
		if err != nil {
			return w, true, err
		}
		*pair.dst = v
	}
	return w, true, nil
}

// ListSymbols 返回当前所有已配置的交易对
func (m *Manager) ListSymbols() []string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]string, 0, len(m.traders))
	for s := range m.traders {
		out = append(out, s)
	}
	return out
}

// IsRunning 判断某交易对策略是否在运行
func (m *Manager) IsRunning(symbol string) bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	t, ok := m.traders[symbol]
	return ok && t.running
}

// Store 暴露存储层，供 API 查询事件/历史
func (m *Manager) Store() *store.Store { return m.st }

// ---- 盈亏快照与风控拒绝日志的节流 ----

const (
	// pnlRecordInterval 盈亏快照最多每分钟写一行；累计已实现盈亏一变就立刻写。
	// 这份历史只用来：重启后接着上次的累计盈亏往下算，以及算 24 小时/一周/一季度/半年/一年窗口盈亏，
	// 分钟精度足够。每个周期（2 秒）写一行的话，一个机器人一天 4.3 万行、约 40MB，
	// 而且每次写库都是一次磁盘同步。
	pnlRecordInterval = time.Minute
	// pnlKeepFor 盈亏快照保留时长：一年窗口再加一点余量。
	pnlKeepFor    = 400 * 24 * time.Hour
	pnlPruneEvery = 6 * time.Hour
	// rejectLogEvery 同一类风控拒绝原因最多每 10 分钟记一次。
	rejectLogEvery = 10 * time.Minute
)

// shouldRecordPnL 决定本周期要不要写盈亏快照：第一次、累计已实现盈亏变了、或距上次写入满一分钟。
func shouldRecordPnL(recorded bool, lastWrite time.Time, lastRealized, realized float64, now time.Time) bool {
	return !recorded || realized != lastRealized || now.Sub(lastWrite) >= pnlRecordInterval
}

func (m *Manager) recordPnL(t *Trader, realized, positionQuote float64, now time.Time) {
	t.mu.Lock()
	write := shouldRecordPnL(t.pnlRecorded, t.pnlLastWrite, t.pnlLastRealized, realized, now)
	prune := now.Sub(t.pnlLastPrune) >= pnlPruneEvery
	if write {
		t.pnlRecorded, t.pnlLastWrite, t.pnlLastRealized = true, now, realized
	}
	if prune {
		t.pnlLastPrune = now
	}
	t.mu.Unlock()
	if write {
		_ = m.writePnL(t.Symbol, realized, positionQuote, now)
	}
	if prune {
		if n, err := m.st.PrunePnLHistory(now.Add(-pnlKeepFor)); err == nil && n > 0 {
			log.Printf("[清理] %s 的盈亏历史已删除 %d 条超过 %d 天的旧记录", t.Symbol, n, int(pnlKeepFor/(24*time.Hour)))
		}
	}
}

// rejectLimiter 对风控拒绝做限流：同一个交易对、同一类原因，窗口内只放行第一条，
// 之后被合并的次数在窗口结束后的下一条里一起报告。
type rejectLimiter struct {
	mu     sync.Mutex
	window time.Duration
	last   map[string]rejectState
}

type rejectState struct {
	at         time.Time
	suppressed int
}

func newRejectLimiter(window time.Duration) *rejectLimiter {
	return &rejectLimiter{window: window, last: map[string]rejectState{}}
}

var digitsRe = regexp.MustCompile(`[0-9]+(\.[0-9]+)?`)

// allow 返回是否应该记录这一条；suppressed 是此前被合并掉的同类拒绝次数。
// 原因文本里的数字（比如“预计仓位占净值 56.0%”）每次都在微调，所以判断“同一类”时先把数字抹掉。
func (r *rejectLimiter) allow(symbol, reason string, now time.Time) (ok bool, suppressed int) {
	key := symbol + "|" + digitsRe.ReplaceAllString(reason, "#")
	r.mu.Lock()
	defer r.mu.Unlock()
	st, seen := r.last[key]
	if seen && now.Sub(st.at) < r.window {
		st.suppressed++
		r.last[key] = st
		return false, 0
	}
	r.last[key] = rejectState{at: now}
	return true, st.suppressed
}

// onRiskReject 处理一次风控拒绝。
// 引擎每个周期都会重新尝试挂同一批被拒绝的单：不限流的话，每次拒绝都写一行数据库、打一行日志，
// 在慢磁盘上能把一个周期拖到几百毫秒，数据库和日志也会无限增长。同一类原因 10 分钟只记一次。
func (m *Manager) onRiskReject(symbol, reason string) {
	ok, suppressed := m.rejects.allow(symbol, reason, m.now())
	if !ok {
		return
	}
	msg := reason
	if suppressed > 0 {
		msg = fmt.Sprintf("%s（过去 %d 分钟内同类拒绝重复了 %d 次，已合并）", reason, int(rejectLogEvery/time.Minute), suppressed)
	}
	_ = m.st.LogEvent(symbol, "risk_reject", msg, time.Now())
	log.Printf("[风控拒绝] %s: %s", symbol, msg)
}
