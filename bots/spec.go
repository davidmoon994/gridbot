// Package bots 把"策略 + 虚拟交易所 + 金库"组合成一个个独立运行的机器人单元，
// 由 Service 统一管理：创建、启动、停止、删除、状态持久化与恢复、净值采样与报警，
// 并通过 HTTP 接口提供给控制台。
//
// 每个机器人互不共享状态：自己的金库、自己的虚拟交易所、自己的台账与事件。
// 同一个交易对的行情只连一份，广播给所有订阅它的机器人（行情中心）。
package bots

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"gridbot/exchange/virtual"
	"gridbot/strategy"
	"gridbot/strategy/rotating"
)

// 策略类型标识。
const (
	StrategyRotating  = rotating.TypeRotatingGrid  // 新：轮换固定步长网格
	StrategyLegacy    = strategy.TypeEMAATRGrid    // 旧：EMA/ATR 动态网格
	StrategyShortOnly = rotating.TypeShortOnlyGrid // 固定步长只做空网格
)

// VaultSpec 是金库（虚拟账户）的设置。
type VaultSpec struct {
	Principal   float64 `json:"principal"`    // 金库本金
	Leverage    float64 `json:"leverage"`     // 杠杆，默认 10
	MergeProfit bool    `json:"merge_profit"` // 落袋利润是否并入容量口径净值（默认否，进入利润池）
	// EquityFloorPct 是账户保底开关：净值从峰值回撤达到该百分比时，新策略冻结（停止开新单，持仓与止盈单保留）。
	// 0 = 关闭（默认）。需要在控制台手动「解除停机」，解除时回撤基准重置为当前净值。
	EquityFloorPct float64 `json:"equity_floor_pct"`
}

// SimSpec 是模拟撮合的设置。费率用指针区分"没填（用默认）"和"明确填 0"。
type SimSpec struct {
	FillModel          string   `json:"fill_model"`           // trade_through（默认）| touch
	OrderLatencyMs     int      `json:"order_latency_ms"`     // 默认 200
	CancelLatencyMs    int      `json:"cancel_latency_ms"`    // 默认 200
	MakerFee           *float64 `json:"maker_fee"`            // 默认按计价币种
	TakerFee           *float64 `json:"taker_fee"`            // 默认按计价币种
	MaintMarginRate    float64  `json:"maint_margin_rate"`    // 默认 0.005
	LiquidationFeeRate float64  `json:"liquidation_fee_rate"` // 默认 0（请按交易所实际设置）
	SlippageTicks      int      `json:"slippage_ticks"`       // 吃单滑点，默认 0
}

// Spec 是一个机器人的完整静态配置（JSON 存数据库）。
type Spec struct {
	Name            string          `json:"name"`
	StrategyType    string          `json:"strategy_type"`
	Symbol          string          `json:"symbol"`
	QuoteAsset      string          `json:"quote_asset"` // 留空则按交易对后缀推断
	Params          json.RawMessage `json:"params"`      // 策略自己的参数（见 catalog.go）
	Vault           VaultSpec       `json:"vault"`
	Sim             SimSpec         `json:"sim"`
	TickIntervalSec int             `json:"tick_interval_sec"` // 策略周期，默认 2 秒

	// AccountID 是机器人所属的交易所账号（在控制台里绑定的币安/OKX API）。
	// 机器人先选账号、再选资金类型（RunMode）：
	//   - 小金库（vault）：虚拟资金，但用这个账号所在交易所的真实行情，以及这个账号的手续费率和交易规则；
	//   - 实盘（live）：用这个账号的 API 真实下单，Vault.Principal 的含义是“分配资金上限”。
	// 为空只用于测试和历史数据：用币安公共行情的小金库。
	AccountID string `json:"account_id"`
	// RunMode 是资金类型：vault（小金库，虚拟资金，默认）| live（实盘，真实资金）。
	RunMode string `json:"run_mode"`
	// ConfirmedLive 创建实盘机器人时必须为 true，是防止误操作的最后一道确认。
	ConfirmedLive bool `json:"confirmed_live"`
	// ParamsFrozen 为 true 表示 Params 已经包含全部参数（含默认值），不会再套用代码里的默认值。
	// 创建时冻结：以后优化代码、修改默认值、新增参数，都不会改变这个机器人的行为。
	// 约定：新增参数必须“零值 = 旧行为”，这样旧机器人缺这个字段时行为不变。
	ParamsFrozen bool `json:"params_frozen"`
}

// 资金类型。
const (
	RunVault = "vault" // 小金库：虚拟资金
	RunLive  = "live"  // 实盘：真实资金
)

// IsReal 报告机器人是否用真实资金下单（实盘）。小金库机器人即使选了账号也不下真实订单。
func (s Spec) IsReal() bool { return s.RunMode == RunLive }

// QuoteAssetOf 按交易对后缀推断计价币种。
func QuoteAssetOf(symbol string) string {
	s := strings.ToUpper(symbol)
	for _, q := range []string{"USDC", "USDT", "BUSD", "FDUSD"} {
		if strings.HasSuffix(s, q) {
			return q
		}
	}
	return "USDT"
}

// defaultFees 是各计价币种的默认费率（仅供参考，请按你账户的实际费率覆盖）：
// USDT 本位合约 maker 0.02% / taker 0.05%；USDC 本位 maker 0% / taker 0.04%。
func defaultFees(quote string) (maker, taker float64) {
	if quote == "USDC" {
		return 0, 0.0004
	}
	return 0.0002, 0.0005
}

// Normalize 补默认值并校验，返回可用的 Spec。
func (s Spec) Normalize() (Spec, error) {
	s.Name = strings.TrimSpace(s.Name)
	s.Symbol = strings.ToUpper(strings.TrimSpace(s.Symbol))
	if s.Name == "" {
		return s, errors.New("名称不能为空")
	}
	if s.Symbol == "" {
		return s, errors.New("交易对不能为空")
	}
	switch s.StrategyType {
	case StrategyRotating, StrategyShortOnly, StrategyLegacy:
	default:
		return s, fmt.Errorf("未知的策略类型 %q", s.StrategyType)
	}
	switch s.RunMode {
	case "":
		s.RunMode = RunVault
	case RunVault, RunLive:
	default:
		return s, fmt.Errorf("未知的资金类型 %q（可选 vault 小金库 / live 实盘）", s.RunMode)
	}
	if s.IsReal() {
		if s.AccountID == "" {
			return s, errors.New("实盘机器人必须选择一个已绑定的 API 账号")
		}
		if !s.ConfirmedLive {
			return s, errors.New("机器人会用真实资金下单，必须勾选确认后才能创建")
		}
	}
	if s.QuoteAsset == "" {
		s.QuoteAsset = QuoteAssetOf(s.Symbol)
	}
	if s.Vault.Principal <= 0 {
		return s, errors.New("金库本金必须大于 0")
	}
	if s.Vault.Leverage <= 0 {
		s.Vault.Leverage = 10
	}
	if s.Vault.EquityFloorPct < 0 || s.Vault.EquityFloorPct >= 100 {
		return s, errors.New("账户保底回撤必须在 [0, 100) 之间（0 表示关闭）")
	}
	if s.TickIntervalSec <= 0 {
		s.TickIntervalSec = 2
	}
	switch s.Sim.FillModel {
	case "":
		s.Sim.FillModel = string(virtual.FillTradeThrough)
	case string(virtual.FillTradeThrough), string(virtual.FillTouch):
	default:
		return s, fmt.Errorf("未知的成交口径 %q（可选 trade_through / touch）", s.Sim.FillModel)
	}
	if s.Sim.OrderLatencyMs < 0 || s.Sim.CancelLatencyMs < 0 {
		return s, errors.New("延迟不能为负")
	}
	// 零值的延迟视为"用默认 200ms"；想关闭延迟请填 1（1 毫秒）。
	if s.Sim.OrderLatencyMs == 0 {
		s.Sim.OrderLatencyMs = 200
	}
	if s.Sim.CancelLatencyMs == 0 {
		s.Sim.CancelLatencyMs = 200
	}
	mk, tk := defaultFees(s.QuoteAsset)
	if s.Sim.MakerFee == nil {
		s.Sim.MakerFee = &mk
	}
	if s.Sim.TakerFee == nil {
		s.Sim.TakerFee = &tk
	}
	if *s.Sim.MakerFee < 0 || *s.Sim.TakerFee < 0 {
		return s, errors.New("手续费率不能为负")
	}
	if s.Sim.MaintMarginRate <= 0 {
		s.Sim.MaintMarginRate = 0.005
	}
	if len(s.Params) == 0 {
		s.Params = json.RawMessage(`{}`)
	}
	switch s.StrategyType {
	case StrategyRotating, StrategyShortOnly:
		if _, err := s.RotatingConfig(); err != nil {
			return s, err
		}
	case StrategyLegacy:
		if _, err := s.LegacyConfig(); err != nil {
			return s, err
		}
	}
	return s, nil
}

// VirtualConfig 由 Spec 生成虚拟交易所配置。
func (s Spec) VirtualConfig() virtual.Config {
	return virtual.Config{
		Name: "virtual", QuoteAsset: s.QuoteAsset, Principal: s.Vault.Principal, Leverage: s.Vault.Leverage,
		FillModel:          virtual.FillModel(s.Sim.FillModel),
		OrderLatency:       time.Duration(s.Sim.OrderLatencyMs) * time.Millisecond,
		CancelLatency:      time.Duration(s.Sim.CancelLatencyMs) * time.Millisecond,
		MakerFee:           deref(s.Sim.MakerFee),
		TakerFee:           deref(s.Sim.TakerFee),
		MaintMarginRate:    s.Sim.MaintMarginRate,
		LiquidationFeeRate: s.Sim.LiquidationFeeRate,
		TakerSlippageTicks: s.Sim.SlippageTicks,
		MergeProfit:        s.Vault.MergeProfit,
	}
}

func deref(p *float64) float64 {
	if p == nil {
		return 0
	}
	return *p
}

// RotatingConfig 把通用字段和策略参数合成 rotating.Config。
// 参数里没写的字段用推荐默认值：偏离重锚 6 格、停机线 20%。
func (s Spec) RotatingConfig() (rotating.Config, error) {
	cfg := rotating.Config{IdleReanchorGrids: 6, StopLineRatio: 0.2}
	if s.ParamsFrozen {
		cfg = rotating.Config{} // 已冻结：参数完整，不套用代码里的默认值
	}
	if err := json.Unmarshal(s.Params, &cfg); err != nil {
		return cfg, fmt.Errorf("策略参数解析失败: %w", err)
	}
	cfg.Symbol = s.Symbol
	cfg.Leverage = s.Vault.Leverage
	cfg.TakerFeeRate = deref(s.Sim.TakerFee)
	if s.StrategyType == StrategyShortOnly {
		cfg.ShortOnly = true
		cfg.StartDirection = "short"
		cfg.RoundLimit = int(^uint(0) >> 1) // 只做空策略不因轮换策略的回合上限停止铺单
		cfg.ProfitTarget = 0
		cfg.IdleReanchorGrids = 0 // 只做空阶梯跟随价格向下移动
	}
	if cfg.MakerFeeRate == 0 && s.Sim.MakerFee != nil {
		cfg.MakerFeeRate = *s.Sim.MakerFee
	}
	cfg = cfg.WithDefaults()
	if err := cfg.Validate(); err != nil {
		return cfg, err
	}
	return cfg, nil
}

// legacyParams 是旧策略的控制台参数（字段名与原 /api/grids 接口一致）。
type legacyParams struct {
	GridCount              int     `json:"grid_count"`
	EMAPeriod              int     `json:"ema_period"`
	ATRPeriod              int     `json:"atr_period"`
	ATRSpacingMultiplier   float64 `json:"atr_spacing_multiplier"`
	MinSpacingPercent      float64 `json:"min_spacing_percent"`
	MaxSpacingPercent      float64 `json:"max_spacing_percent"`
	RecenterThresholdGrids float64 `json:"recenter_threshold_grids"`
	MinRecenterIntervalSec int     `json:"min_recenter_interval_sec"`
	PerGridQuoteAmount     float64 `json:"per_grid_quote_amount"`
	Mode                   string  `json:"mode"`
	MaxTotalPositionQuote  float64 `json:"max_total_position_quote"`
	StopLossPct            float64 `json:"stop_loss_pct"`
}

// LegacyConfig 把参数转成旧策略的 strategy.Config。默认值与原控制台一致。
func (s Spec) LegacyConfig() (strategy.Config, error) {
	p, err := s.legacyParamsResolved()
	if err != nil {
		return strategy.Config{}, err
	}
	cfg := strategy.Config{
		Symbol: s.Symbol, GridCount: p.GridCount, EMAPeriod: p.EMAPeriod, ATRPeriod: p.ATRPeriod,
		ATRSpacingMultiplier: p.ATRSpacingMultiplier, MinSpacingPercent: p.MinSpacingPercent, MaxSpacingPercent: p.MaxSpacingPercent,
		RecenterThresholdGrids: p.RecenterThresholdGrids, MinRecenterIntervalSec: p.MinRecenterIntervalSec,
		PerGridQuoteAmount: p.PerGridQuoteAmount, Leverage: s.Vault.Leverage, Mode: strategy.Mode(p.Mode),
		MaxTotalPositionQuote: p.MaxTotalPositionQuote, StopLossPct: p.StopLossPct, MarketType: "futures",
	}
	if err := cfg.Validate(); err != nil {
		return cfg, err
	}
	return cfg, nil
}

// legacyParamsResolved 返回旧策略的完整参数：未冻结时先套用默认值，已冻结时只用保存的值。
func (s Spec) legacyParamsResolved() (legacyParams, error) {
	p := legacyParams{}
	if !s.ParamsFrozen {
		p = legacyParams{GridCount: 8, EMAPeriod: 20, ATRPeriod: 14, ATRSpacingMultiplier: 0.6, MinSpacingPercent: 0.5,
			MaxSpacingPercent: 3.05, RecenterThresholdGrids: 6, MinRecenterIntervalSec: 900, PerGridQuoteAmount: 50,
			Mode: string(strategy.ModeNeutral), MaxTotalPositionQuote: 2000, StopLossPct: 15}
	}
	if err := json.Unmarshal(s.Params, &p); err != nil {
		return p, fmt.Errorf("策略参数解析失败: %w", err)
	}
	return p, nil
}

// Freeze 把策略参数连同所有默认值完整写进配置，并标记为已冻结。
// 这样以后即使代码里的默认值改了，这个机器人也保持创建时的行为，改动一个策略不会悄悄影响别的机器人。
func (s Spec) Freeze() (Spec, error) {
	if s.ParamsFrozen {
		return s, nil
	}
	switch s.StrategyType {
	case StrategyRotating, StrategyShortOnly:
		cfg, err := s.RotatingConfig()
		if err != nil {
			return s, err
		}
		b, err := json.Marshal(cfg)
		if err != nil {
			return s, err
		}
		s.Params = b
	case StrategyLegacy:
		p, err := s.legacyParamsResolved()
		if err != nil {
			return s, err
		}
		b, err := json.Marshal(p)
		if err != nil {
			return s, err
		}
		s.Params = b
	}
	s.ParamsFrozen = true
	return s, nil
}
