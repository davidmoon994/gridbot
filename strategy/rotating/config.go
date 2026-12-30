// Package rotating 实现「轮换固定步长网格」策略（rotating_grid）。
//
// 规格见《GridBot 规格说明书 v1.0》第 3 节。要点：
//   - 固定格线 = Origin + k×步长；P0（锚点）在落袋/换向/偏离时滚动到当前价附近；
//   - 每轮只开一个方向，始终保持 B 张基础入场单；入场成交后立刻挂止盈单；
//   - 本轮新开且仍未止盈的单数达到 K，换方向；
//   - 没有每方向上限、没有驱逐、没有强制止损；多空总保证金/金库净值 ≥ 停机线时停止开新单；
//   - 止盈单永远不会被自动撤销。
package rotating

import (
	"errors"
	"fmt"
	"math"
	"regexp"

	"gridbot/exchange"
)

// TypeRotatingGrid 是本策略的类型标识。
const TypeRotatingGrid = "rotating_grid"

// TypeShortOnlyGrid 是固定步长只做空策略的类型标识。
const TypeShortOnlyGrid = "short_only_grid"

// Direction 是本轮的方向。
type Direction string

const (
	DirLong  Direction = "long"
	DirShort Direction = "short"
)

func (d Direction) opposite() Direction {
	if d == DirLong {
		return DirShort
	}
	return DirLong
}

// Config 是控制台可设置的参数（JSON 存数据库）。
type Config struct {
	Symbol        string  `json:"symbol"`
	Leverage      float64 `json:"leverage"` // 默认 10
	ShortOnly     bool    `json:"short_only"`
	TakeProfitPct float64 `json:"take_profit_pct"` // 只做空策略按每笔入场价计算的止盈价格百分比
	StopLossPct   float64 `json:"stop_loss_pct"`   // 只做空策略按每笔入场价计算的止损价格百分比；0 关闭

	// StartDirection: "auto"（收资金费的一方先开）/ "long" / "short"
	StartDirection string `json:"start_direction"`

	// 步长二选一：StepAbs（固定数额，计价货币）优先；否则用 StepPct（占启动价的百分比，如 0.2 = 0.2%）。
	// 启动时换算成固定数额并锁定。
	StepAbs float64 `json:"step_abs"`
	StepPct float64 `json:"step_pct"`

	// AmountQuote 是每格下单的名义价值（计价货币）；启动时按启动价换算成固定数量并锁定。
	AmountQuote float64 `json:"amount_quote"`

	BaseOrders        int     `json:"base_orders"`         // B：始终保持的基础入场单数，默认 6
	MaxUnclosedLots   int     `json:"max_unclosed_lots"`   // 只做空：未止盈持仓上限；0=不限制
	RoundLimit        int     `json:"round_limit"`         // K：本轮未止盈单数达到 K 换方向，默认 20
	ProfitTarget      float64 `json:"profit_target"`       // T：纯利润达到即落袋并重置 P0（计价货币）；<=0 关闭
	IdleReanchorGrids int     `json:"idle_reanchor_grids"` // D：偏离 P0 达到 D 格重置 P0，默认 6；<0 关闭；0=紧跟价格
	StopLineRatio     float64 `json:"stop_line_ratio"`     // m：多空总保证金/金库净值 >= m 停止开新单；<=0 关闭
	StopLineResume    bool    `json:"stop_line_resume"`    // 触发停机线后，保证金占比降到 m 的 80% 以下且能再开一笔时自动恢复（默认关闭，即永久停机）

	// MakerFeeRate 用于估算纯利润（入场、止盈都按 maker）。真实手续费由金库/交易所口径另行记账。
	MakerFeeRate float64 `json:"maker_fee_rate"`
	TakerFeeRate float64 `json:"taker_fee_rate"`

	// IDPrefix 是本机器人所有订单号（clientOrderId）的前缀，默认 "rg"。
	// 同一个真实账号上跑多个机器人时，每个机器人必须用不同的前缀，
	// 否则对账会把别人的挂单当成自己的去认领或撤销。只允许字母、数字，可以以 "-" 结尾，总长 2~16。
	IDPrefix string `json:"id_prefix"`
}

var idPrefixRe = regexp.MustCompile(`^[A-Za-z0-9]{2,15}-?$`)

// WithDefaults 返回填充了默认值的副本。
func (c Config) WithDefaults() Config {
	if c.Leverage <= 0 {
		c.Leverage = 10
	}
	if c.StartDirection == "" {
		c.StartDirection = "auto"
	}
	if c.BaseOrders <= 0 {
		c.BaseOrders = 6
	}
	if c.RoundLimit <= 0 {
		c.RoundLimit = 20
	}
	if c.IDPrefix == "" {
		c.IDPrefix = "rg"
	}
	// 注意：IdleReanchorGrids 的 0 是合法取值（紧跟价格），所以这里不填默认值；
	// 推荐默认值 6 由控制台的参数声明提供。
	return c
}

// Validate 校验静态参数（不涉及交易所规则）。
func (c Config) Validate() error {
	if c.Symbol == "" {
		return errors.New("rotating: symbol 不能为空")
	}
	if c.Leverage <= 0 {
		return errors.New("rotating: leverage 必须 > 0")
	}
	if c.ShortOnly {
		if c.TakeProfitPct <= 0 || c.TakeProfitPct >= 100 {
			return errors.New("short_only: take_profit_pct 必须大于 0 且小于 100")
		}
		if c.StopLossPct < 0 || c.StopLossPct >= 100 {
			return errors.New("short_only: stop_loss_pct 必须在 [0,100) 之间，0 表示关闭")
		}
	}
	switch c.StartDirection {
	case "auto", "long", "short":
	default:
		return fmt.Errorf("rotating: start_direction 非法: %q", c.StartDirection)
	}
	if c.IDPrefix != "" && !idPrefixRe.MatchString(c.IDPrefix) {
		return fmt.Errorf("rotating: id_prefix %q 非法（只允许字母数字，可以以 - 结尾，总长 2~16）", c.IDPrefix)
	}
	if c.StepAbs <= 0 && c.StepPct <= 0 {
		return errors.New("rotating: step_abs 和 step_pct 至少设置一个")
	}
	if c.AmountQuote <= 0 {
		return errors.New("rotating: amount_quote 必须 > 0")
	}
	if c.BaseOrders <= 0 || c.RoundLimit <= 0 {
		return errors.New("rotating: base_orders 与 round_limit 必须 > 0")
	}
	if c.MaxUnclosedLots < 0 {
		return errors.New("rotating: max_unclosed_lots 不能为负数")
	}
	if c.StopLineRatio < 0 || c.StopLineRatio > 1 {
		return errors.New("rotating: stop_line_ratio 应在 [0,1]")
	}
	if c.MakerFeeRate < 0 {
		return errors.New("rotating: maker_fee_rate 不能为负")
	}
	if c.TakerFeeRate < 0 {
		return errors.New("rotating: taker_fee_rate 不能为负")
	}
	return nil
}

// resolve 按交易所规则和启动价，把步长与数量换算成可下单的固定值。
func (c Config) resolve(info *exchange.SymbolInfo, startPrice float64) (step, qty float64, err error) {
	tick := info.TickSize
	if tick <= 0 {
		tick = math.Pow(10, -float64(info.PricePrecision))
	}
	step = c.StepAbs
	if step <= 0 {
		step = startPrice * c.StepPct / 100
	}
	// 步长取 tick 的整数倍，至少 2 个 tick，避免相邻格线取整后重合。
	n := math.Round(step / tick)
	if n < 2 {
		n = 2
	}
	step = round8(n * tick)

	stepQty := info.StepSize
	if stepQty <= 0 {
		stepQty = math.Pow(10, -float64(info.QuantityPrecision))
	}
	raw := c.AmountQuote / startPrice
	qty = round8(math.Floor(raw/stepQty+1e-9) * stepQty)
	if qty <= 0 || qty < info.MinQuantity-1e-12 {
		return 0, 0, fmt.Errorf("rotating: 每格金额 %.4f 在价格 %.4f 下换算的数量 %.8f 低于最小下单量 %.8f", c.AmountQuote, startPrice, qty, info.MinQuantity)
	}
	if info.MinNotional > 0 && qty*startPrice < info.MinNotional-1e-9 {
		return 0, 0, fmt.Errorf("rotating: 单笔名义价值 %.4f 低于交易所最小名义价值 %.4f", qty*startPrice, info.MinNotional)
	}
	return step, qty, nil
}

func round8(v float64) float64 { return math.Round(v*1e8) / 1e8 }
