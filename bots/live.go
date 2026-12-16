package bots

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"gridbot/exchange"
	"gridbot/exchange/virtual"
	"gridbot/manager"
	"gridbot/risk"
	"gridbot/store"
	"gridbot/strategy"
	"gridbot/strategy/rotating"
)

// venue 是机器人运行时需要的“交易场所”：虚拟金库和真实账号都实现它。
type venue interface {
	exchange.Exchange
	Account() virtual.AccountView
	Stats() virtual.Stats
	DrainFunding() float64
	SetBanked(float64)
	Liquidated() bool
}

var _ venue = (*virtual.Virtual)(nil)
var _ venue = (*liveVenue)(nil)

// acctView 是摘要/详情页读取账户数据所需的最小接口。
type acctView interface {
	exchange.Exchange
	Account() virtual.AccountView
	Stats() virtual.Stats
}

// livePrefix 给每个真实账号机器人生成独立的订单号前缀，例如 rg3k9x2ab。
// 由完整的机器人 ID 哈希得到，保证同一账号上不同机器人的订单互不干扰
// （两个机器人在同一毫秒创建时 ID 只差一个后缀，不能只取其中的数字）。
// 前缀只含小写字母和数字（不带 - 或 _）：OKX 的订单号只允许字母数字，会把其它字符直接清洗掉，
// 带了符号就会导致对账时认不出自己的单。
func livePrefix(id string) string {
	h := fnv.New32a()
	_, _ = h.Write([]byte(id))
	return "rg" + fmt.Sprintf("%07s", strconv.FormatUint(uint64(h.Sum32()), 36))
}

// liveVenue 把真实交易所适配器包装成机器人的“场所”。
// 真实账号没有金库，账户视图由策略自己的台账（已实现盈亏、落袋、持仓）加上最新价算出来，
// 口径与虚拟金库一致：净值 = 分配资金 + 已实现净盈亏 + 浮盈亏。
type liveVenue struct {
	exchange.Exchange // 真实适配器；机器人已停止时可以为 nil（只用来读台账）
	spec              Spec

	mu          sync.Mutex
	eng         *rotating.Engine
	lastPrice   float64
	fundingRate float64
	fundingOK   bool
	fundingAt   time.Time
}

func newLiveVenue(ex exchange.Exchange, spec Spec) *liveVenue {
	return &liveVenue{Exchange: ex, spec: spec}
}

// GetTicker 透传并记住最新价，账户视图的浮盈亏用它，避免为展示再多发请求。
func (l *liveVenue) GetTicker(ctx context.Context, symbol string) (*exchange.Ticker, error) {
	tk, err := l.Exchange.GetTicker(ctx, symbol)
	if err == nil && tk != nil && tk.Price > 0 {
		l.mu.Lock()
		l.lastPrice = tk.Price
		l.mu.Unlock()
	}
	return tk, err
}

func (l *liveVenue) price() float64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.lastPrice
}

// fundingRateNow 给 start_direction=auto 用：读不到就返回 false，策略会退回“先做多”。
// 结果缓存 1 分钟。注意：它会在策略初始化（持锁）时被调用，所以不能回头读策略状态。
func (l *liveVenue) fundingRateNow() (float64, bool) {
	fp, ok := l.Exchange.(exchange.FundingRateProvider)
	if !ok {
		return 0, false
	}
	l.mu.Lock()
	if l.fundingOK && time.Since(l.fundingAt) < time.Minute {
		r := l.fundingRate
		l.mu.Unlock()
		return r, true
	}
	l.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	r, err := fp.GetFundingRate(ctx, l.spec.Symbol)
	if err != nil {
		return 0, false
	}
	l.mu.Lock()
	l.fundingRate, l.fundingOK, l.fundingAt = r, true, time.Now()
	l.mu.Unlock()
	return r, true
}

// Account 用策略台账拼出账户视图。资金费暂不计入（真实资金费由交易所直接记在账户里）。
func (l *liveVenue) Account() virtual.AccountView {
	acc := virtual.AccountView{Asset: l.spec.QuoteAsset, Principal: l.spec.Vault.Principal}
	if l.eng == nil {
		acc.Wallet, acc.Equity, acc.CapacityEquity = acc.Principal, acc.Principal, acc.Principal
		acc.Available = acc.Principal
		return acc
	}
	px := l.price()
	v := l.eng.View(px)
	var qty float64
	for _, lot := range v.Lots {
		qty += lot.Qty
	}
	lev := l.spec.Vault.Leverage
	if lev <= 0 {
		lev = 1
	}
	used := qty * px / lev
	net := v.RealizedNet
	if !l.spec.Vault.MergeProfit {
		net -= v.Banked
	}
	acc.Wallet = acc.Principal + v.RealizedNet
	acc.Unrealized = v.Unrealized
	acc.Equity = acc.Wallet + v.Unrealized
	acc.CapacityEquity = acc.Principal + net + v.Unrealized
	acc.UsedMargin = used
	acc.Available = math.Max(0, acc.CapacityEquity-used)
	acc.RealizedGross = v.RealizedNet + v.Fees
	acc.Fees = v.Fees
	acc.Banked = v.Banked
	if acc.CapacityEquity > 0 {
		acc.MarginShare = used / acc.CapacityEquity
	}
	return acc
}

// Stats 用台账里的趟数近似：每趟 = 一次入场 + 一次平仓，没平的仓位只算入场。
func (l *liveVenue) Stats() virtual.Stats {
	if l.eng == nil {
		return virtual.Stats{}
	}
	v := l.eng.View(0)
	return virtual.Stats{Fills: v.Trips*2 + len(v.Lots), ClosingFills: v.Trips}
}

// 以下几个方法让 liveVenue 满足 venue：真实账号里这些事情由交易所自己处理。
func (l *liveVenue) DrainFunding() float64 { return 0 }
func (l *liveVenue) SetBanked(float64)     {}
func (l *liveVenue) Liquidated() bool      { return false }

// ---- 启动前的安全检查 ----

// checkHedgeMode 新策略同时持有多头和空头，账号必须真的是双向持仓。
// 这里查的是交易所的实际设置，而不是控制台里绑定时勾选的选项。
func checkHedgeMode(ctx context.Context, ex exchange.Exchange) error {
	hc, ok := ex.(exchange.HedgeModeChecker)
	if !ok {
		return errors.New("该交易所适配器无法查询持仓模式，为安全起见不允许启动")
	}
	hedge, err := hc.IsHedgeMode(ctx)
	if err != nil {
		return fmt.Errorf("无法确认账号的持仓模式: %w", err)
	}
	if !hedge {
		return errors.New("该币安账号当前是单向持仓。新策略需要双向持仓：请在币安合约的“偏好设置 → 持仓模式”改成双向持仓（Hedge Mode），并确认控制台里绑定该账号时选了“双向持仓”")
	}
	return nil
}

// checkCleanSymbol 首次启动时，要求这个账号在该交易对上没有任何持仓和挂单。
// 否则新机器人的对账会和别人（另一个机器人或你手动的单）混在一起。
func checkCleanSymbol(ctx context.Context, ex exchange.Exchange, symbol string) error {
	pos, err := ex.GetPositions(ctx, symbol)
	if err != nil {
		return fmt.Errorf("读取持仓失败: %w", err)
	}
	for _, p := range pos {
		if math.Abs(p.Quantity) > 1e-12 {
			return fmt.Errorf("该账号在 %s 上已有持仓（%s %.8g），请先平掉或改用别的交易对：新机器人只管理自己开的仓", symbol, p.PositionSide, p.Quantity)
		}
	}
	oo, err := ex.GetOpenOrders(ctx, symbol)
	if err != nil {
		return fmt.Errorf("读取挂单失败: %w", err)
	}
	if len(oo) > 0 {
		return fmt.Errorf("该账号在 %s 上已有 %d 张挂单，请先撤掉：新机器人只管理自己下的单", symbol, len(oo))
	}
	return nil
}

// checkBalance 首次启动时，要求分配资金真的躺在账号的可用余额里。
func checkBalance(ctx context.Context, ex exchange.Exchange, asset string, need float64) error {
	bals, err := ex.GetBalances(ctx)
	if err != nil {
		return fmt.Errorf("读取账户余额失败: %w", err)
	}
	for _, b := range bals {
		if strings.EqualFold(b.Asset, asset) {
			if b.Available+1e-9 < need {
				return fmt.Errorf("%s 可用余额 %.2f 小于分配资金 %.2f，请调低分配资金或先充值/划转", asset, b.Available, need)
			}
			return nil
		}
	}
	return fmt.Errorf("账号里没有 %s 余额（需要至少 %.2f）", asset, need)
}

// checkNoConflict 同一个账号的同一个交易对只允许一个机器人运行：
// 双向持仓下多空仓位是按交易对合并的，两个机器人会互相搞乱对方的台账。
func (s *Service) checkNoConflict(id string, spec Spec) error {
	recs, err := s.d.Store.ListBots()
	if err != nil {
		return err
	}
	for i := range recs {
		r := &recs[i]
		if r.ID == id {
			continue
		}
		o, err := s.loadSpec(r)
		if err != nil || !o.IsReal() || o.AccountID != spec.AccountID || o.Symbol != spec.Symbol {
			continue
		}
		if s.IsRunning(r.ID) || r.Enabled {
			return fmt.Errorf("机器人「%s」已经在账号「%s」的 %s 上运行，同一账号同一交易对只允许一个机器人", r.Name, s.accountName(spec.AccountID), spec.Symbol)
		}
	}
	return nil
}

// startReal 启动一个跑在真实账号（测试网/实盘）上的机器人。
func (s *Service) startReal(id string, rec *store.BotRecord, spec Spec) error {
	setupCtx, cancelSetup := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancelSetup()

	ex, acct, err := s.accountExchange(spec.AccountID)
	if err != nil {
		return err
	}
	if err := checkHedgeMode(setupCtx, ex); err != nil {
		return err
	}
	if err := s.checkNoConflict(id, spec); err != nil {
		return err
	}
	if spec.StrategyType == StrategyLegacy {
		return s.startLegacyLive(id, spec, ex, acct, setupCtx)
	}
	cfg, err := spec.RotatingConfig()
	if err != nil {
		return err
	}
	cfg.IDPrefix = livePrefix(id)

	fresh := rec.StrategyState == ""
	if fresh {
		if err := checkCleanSymbol(setupCtx, ex, spec.Symbol); err != nil {
			return err
		}
		if err := checkBalance(setupCtx, ex, spec.QuoteAsset, spec.Vault.Principal); err != nil {
			return err
		}
	}

	rt := &runtime{id: id, spec: spec, alerts: map[string]bool{}, done: make(chan struct{})}
	lv := newLiveVenue(ex, spec)
	rt.v, rt.live = lv, lv
	rt.eng = rotating.New(cfg, rotating.Env{
		Capital:     spec.Vault.Principal,
		MergeProfit: spec.Vault.MergeProfit,
		FundingRate: lv.fundingRateNow,
		Now:         s.now,
	})
	lv.eng = rt.eng
	if !fresh {
		if err := rt.eng.ImportState([]byte(rec.StrategyState)); err != nil {
			return fmt.Errorf("策略状态损坏: %w", err)
		}
	}
	evs, err := rt.eng.Initialize(setupCtx, lv)
	if err != nil {
		return fmt.Errorf("策略初始化失败: %w", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	rt.cancel = cancel
	for _, e := range evs {
		rt.enqueueLog(e.Type, e.Message, e.Time)
	}
	rt.enqueueLog("started", fmt.Sprintf("机器人已启动（%s 账号「%s」，订单号前缀 %s）", supportedExchanges[acct.ExchangeType], acct.Name, cfg.IDPrefix), s.now())
	s.mu.Lock()
	s.rts[id] = rt
	s.mu.Unlock()
	_ = s.d.Store.SetBotEnabled(id, true)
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

// stopReal 停止真实账号机器人时的收尾：只撤入场单，持仓和止盈单留在交易所。
// 下次启动时引擎会对账并继续管理这些止盈单。
func (s *Service) stopReal(rt *runtime) {
	if rt.legacyLive != nil {
		s.stopLegacyLive(rt)
		return
	}
	if rt.live == nil || rt.eng == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	evs := rt.eng.CancelEntries(ctx, rt.live)
	for _, e := range evs {
		rt.enqueueLog(e.Type, e.Message, e.Time)
	}
	v := rt.eng.View(0)
	rt.enqueueLog("info", fmt.Sprintf("已撤销入场单；仍有 %d 笔持仓的止盈单保留在交易所（多 %d / 空 %d）", len(v.Lots), v.LongLots, v.ShortLots), s.now())
}

// offlineLive 机器人没在运行时，用保存的策略状态还原台账，用来在列表/详情里显示数字。
func (s *Service) offlineLive(rec *store.BotRecord, spec Spec) (*liveVenue, error) {
	lv := newLiveVenue(nil, spec)
	if rec.StrategyState == "" {
		return lv, nil
	}
	cfg, err := spec.RotatingConfig()
	if err != nil {
		return nil, err
	}
	e := rotating.New(cfg, rotating.Env{})
	if err := e.ImportState([]byte(rec.StrategyState)); err != nil {
		return nil, fmt.Errorf("策略状态损坏: %w", err)
	}
	lv.eng = e
	return lv, nil
}

// accountName 返回账号的显示名称；账号已被解绑时给出提示。
func (s *Service) accountName(id string) string {
	if id == "" {
		return "虚拟金库"
	}
	if a, _ := s.d.Store.GetAccount(id); a != nil {
		return a.Name
	}
	return "（账号已解绑）"
}

// rulesFor 读取某个运行账号的手续费率等规则：真实账号读它自己的，虚拟金库沿用控制台当前生效的账号。
func (s *Service) rulesFor(ctx context.Context, accountID, symbol string) (*exchange.AccountRules, error) {
	if accountID != "" {
		ex, _, err := s.accountExchange(accountID)
		if err != nil {
			return nil, err
		}
		p, ok := ex.(exchange.AccountRulesProvider)
		if !ok {
			return nil, errors.New("该账号不支持读取费率")
		}
		return p.GetAccountRules(ctx, symbol)
	}
	if s.d.AccountRules == nil {
		return nil, errors.New("未配置可读取账户规则的币安账户")
	}
	return s.d.AccountRules(ctx, symbol)
}

// ---- 旧策略（EMA/ATR 网格）的实盘 ----

// legacyLiveVenue 把真实交易所适配器包装成旧策略机器人的“场所”。
// 账户视图用旧策略自己的台账快照（已实现盈亏、浮盈亏、持仓名义价值）拼出来，口径和小金库一致。
type legacyLiveVenue struct {
	exchange.Exchange
	spec Spec
	mgr  *manager.Manager
}

func (l *legacyLiveVenue) Account() virtual.AccountView {
	acc := virtual.AccountView{Asset: l.spec.QuoteAsset, Principal: l.spec.Vault.Principal}
	acc.Wallet, acc.Equity, acc.CapacityEquity, acc.Available = acc.Principal, acc.Principal, acc.Principal, acc.Principal
	if l.mgr == nil {
		return acc
	}
	snap, ok := l.mgr.Snapshot(context.Background(), l.spec.Symbol)
	if !ok {
		return acc
	}
	lev := l.spec.Vault.Leverage
	if lev <= 0 {
		lev = 1
	}
	used := snap.TotalPositionQuote / lev
	acc.Wallet = acc.Principal + snap.RealizedPnL
	acc.Unrealized = snap.UnrealizedPnL
	acc.Equity = acc.Wallet + acc.Unrealized
	acc.CapacityEquity = acc.Equity
	acc.RealizedGross = snap.RealizedPnL
	acc.UsedMargin = used
	acc.Available = math.Max(0, acc.Equity-used)
	if acc.Equity > 0 {
		acc.MarginShare = used / acc.Equity
	}
	return acc
}
func (l *legacyLiveVenue) Stats() virtual.Stats  { return virtual.Stats{} }
func (l *legacyLiveVenue) DrainFunding() float64 { return 0 }
func (l *legacyLiveVenue) SetBanked(float64)     {}
func (l *legacyLiveVenue) Liquidated() bool      { return false }

var _ venue = (*legacyLiveVenue)(nil)

// startLegacyLive 启动一个跑在真实账号上的旧策略机器人。
// 旧策略靠订单号做精确匹配来管理自己的单，OKX 会清洗订单号（删掉 - 和 _），匹配不上会误判订单状态，
// 对真钱不安全，所以旧策略的实盘只开放给币安合约账号；OKX 账号上请用新策略，或在小金库里用旧策略。
func (s *Service) startLegacyLive(id string, spec Spec, ex exchange.Exchange, acct *store.TradingAccount, setupCtx context.Context) error {
	if acct.ExchangeType != "binance_futures" {
		return fmt.Errorf("旧策略的实盘目前只支持币安合约账号（它靠订单号精确匹配自己的单，OKX 会改写订单号，匹配不上，对真钱不安全）。"+
			"账号「%s」是 %s：请改用新策略，或选择“小金库”用旧策略", acct.Name, supportedExchanges[acct.ExchangeType])
	}
	cfg, err := spec.LegacyConfig()
	if err != nil {
		return err
	}
	dbPath := s.legacyDBPath(id)
	if _, statErr := os.Stat(dbPath); os.IsNotExist(statErr) { // 第一次启动：账号在这个交易对上必须是干净的，且余额够分配资金
		if err := checkCleanSymbol(setupCtx, ex, spec.Symbol); err != nil {
			return err
		}
		if err := checkBalance(setupCtx, ex, spec.QuoteAsset, spec.Vault.Principal); err != nil {
			return err
		}
	}
	if err := os.MkdirAll(filepath.Join(s.d.DataDir, "bots"), 0o755); err != nil {
		return err
	}
	rt := &runtime{id: id, spec: spec, alerts: map[string]bool{}, done: make(chan struct{})}
	lv := &legacyLiveVenue{Exchange: ex, spec: spec}
	rt.v, rt.legacyLive = lv, lv
	if rt.legacySt, err = store.Open(dbPath); err != nil {
		return fmt.Errorf("打开机器人数据库失败: %w", err)
	}
	rt.mgr = manager.New(risk.NewEngine(risk.DefaultLimits()), rt.legacySt)
	lv.mgr = rt.mgr
	rt.mgr.SetExchange(ex, acct.ExchangeType, false, spec.QuoteAsset)
	interval := time.Duration(spec.TickIntervalSec) * time.Second
	if _, err := rt.mgr.StartGrid(cfg, interval); err != nil {
		rt.legacySt.Close()
		return fmt.Errorf("启动旧策略失败: %w", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	rt.cancel = cancel
	rt.enqueueLog("started", fmt.Sprintf("机器人已启动（%s 账号「%s」，实盘，旧策略）", supportedExchanges[acct.ExchangeType], acct.Name), s.now())
	s.mu.Lock()
	s.rts[id] = rt
	s.mu.Unlock()
	_ = s.d.Store.SetBotEnabled(id, true)
	s.flushLogs(rt)
	if s.d.Tick >= 0 {
		if s.d.Tick > 0 {
			interval = s.d.Tick
		}
		go s.loop(ctx, rt, interval)
	} else {
		close(rt.done)
	}
	return nil
}

// stopLegacyLive 旧策略实盘机器人停止时：引擎已经停掉，这里只撤入场单，持仓和止盈单保留在交易所。
func (s *Service) stopLegacyLive(rt *runtime) {
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	oo, err := rt.legacyLive.GetOpenOrders(ctx, rt.spec.Symbol)
	if err != nil {
		rt.enqueueLog("error", "停止时读取挂单失败，入场单可能还在交易所，请到交易所确认: "+err.Error(), s.now())
		return
	}
	n, failed := 0, 0
	for _, o := range oo {
		if !strategy.IsEntryClientID(rt.spec.Symbol, o.ClientOrderID) {
			continue
		}
		if err := rt.legacyLive.CancelOrder(ctx, rt.spec.Symbol, o.ExchangeOrderID); err != nil {
			failed++
		} else {
			n++
		}
	}
	msg := fmt.Sprintf("已撤销 %d 张入场单；持仓和止盈单保留在交易所", n)
	if failed > 0 {
		msg += fmt.Sprintf("（另有 %d 张撤销失败，请到交易所确认）", failed)
	}
	rt.enqueueLog("info", msg, s.now())
}
