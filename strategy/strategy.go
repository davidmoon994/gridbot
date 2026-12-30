package strategy

import (
	"context"

	"gridbot/exchange"
)

// Strategy 是机器人（manager.Trader）可以运行的任何策略都要实现的统一接口。
//
// 设计原则：接口里只放"manager 在每个周期里必须知道的通用能力"，不放任何某个
// 策略独有的概念（格线层、中心价、轮次……）。策略独有的状态通过各自的快照/详情
// 方法对外暴露（见下面的 LegacyViewer 以及后续新策略的详情接口）。
//
// 目前的实现：
//   - ema_atr_grid（旧策略，*Engine）：EMA/ATR 动态网格，行为保持不变。
//   - 后续会新增 rotating_grid（轮换固定步长网格）。
type Strategy interface {
	// Type 返回策略类型标识，例如 "ema_atr_grid"。
	Type() string

	// Initialize 在策略第一次运行（或重启后）时对账并建立初始挂单。
	Initialize(ctx context.Context, ex exchange.Exchange) ([]Event, error)
	// OnTick 每个周期调用一次：检测成交、补挂止盈、补挂入场单等。
	OnTick(ctx context.Context, ex exchange.Exchange) ([]Event, error)

	// ForceReset 撤销该策略的全部挂单并清空内部状态，下一个周期重新初始化。
	ForceReset(ctx context.Context, ex exchange.Exchange) error
	// ResetPositionSide 只清理某个持仓方向涉及的状态和挂单（风控强平后调用）。
	ResetPositionSide(ctx context.Context, ex exchange.Exchange, posSide exchange.PositionSide) []Event

	// PositionSummary 返回策略自己记账的持仓数量和均价。
	PositionSummary() (qty, avgEntryPrice float64)
	// StopLossPct 返回该策略自行配置的止损比例；具体计算口径由策略定义，0 表示未设置。
	StopLossPct() float64

	// AddRealizedPnL 累加一笔已实现盈亏；SeedRealizedPnL 在启动时设置累计起点。
	AddRealizedPnL(delta float64)
	SeedRealizedPnL(v float64)

	// Core 返回 manager 记录盈亏曲线、做每日亏损熔断所需的通用数值。
	Core(currentPrice float64) Core
}

// Core 是所有策略都能提供的、manager 通用逻辑（盈亏快照、每日亏损等）需要的数值。
type Core struct {
	RealizedPnL        float64 // 累计已实现盈亏
	UnrealizedPnL      float64 // 按 currentPrice 估算的浮动盈亏
	TotalPositionQuote float64 // 当前持仓名义价值
}

// LegacyViewer 是旧策略（ema_atr_grid）额外提供的、返回旧版快照结构的接口，
// 供现有的 /api/grids 系列接口和前端使用。新策略会提供自己的详情接口，不需要实现它。
type LegacyViewer interface {
	Snapshot(currentPrice float64) Snapshot
}

// 编译期断言：旧引擎实现了统一接口和旧版快照接口。
var (
	_ Strategy     = (*Engine)(nil)
	_ LegacyViewer = (*Engine)(nil)
)

// TypeEMAATRGrid 是旧策略（EMA/ATR 动态网格）的类型标识。
const TypeEMAATRGrid = "ema_atr_grid"
