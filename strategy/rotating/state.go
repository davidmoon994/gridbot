package rotating

import "time"

// Lot 是一笔已成交、尚未止盈的仓位（台账的基本单位）。
// 每个 Lot 必须有且只有一张止盈单；止盈单永远不会被自动撤销。
type Lot struct {
	ID           string    `json:"id"`
	Dir          Direction `json:"dir"`
	Slot         int       `json:"slot"` // 入场格位（相对 Origin 的格线序号）
	Qty          float64   `json:"qty"`
	EntryPrice   float64   `json:"entry_price"`
	TPPrice      float64   `json:"tp_price"`
	Round        int       `json:"round"` // 所属轮次
	TPClientID   string    `json:"tp_client_id,omitempty"`
	TPOrderID    string    `json:"tp_order_id,omitempty"`    // 为空表示止盈单尚未挂上（需要补挂）
	StopPending  bool      `json:"stop_pending,omitempty"`   // 止损已触发，等待撤止盈/平仓成功
	StopOrderID  string    `json:"stop_order_id,omitempty"`  // 已提交的市价止损单；用于防止重试时重复下单
	StopClientID string    `json:"stop_client_id,omitempty"` // 请求超时重试时复用同一客户端订单号
	OpenedAt     time.Time `json:"opened_at"`
}

// Entry 是一张挂着的基础入场单。
type Entry struct {
	Dir      Direction `json:"dir"`
	Slot     int       `json:"slot"`
	Price    float64   `json:"price"`
	Qty      float64   `json:"qty"`
	ClientID string    `json:"client_id"`
	OrderID  string    `json:"order_id"`
	Round    int       `json:"round"`
	// Canceling：已经提交撤单，但还没有确认最终状态。撤单可能因为延迟而与成交竞争，
	// 所以必须等 GetOrder 返回 canceled（丢弃）或 filled（记入台账）后才能忘掉它。
	Canceling bool `json:"canceling,omitempty"`
}

// State 是策略的全部可持久化状态（JSON 序列化后存数据库，重启恢复）。
type State struct {
	Initialized bool      `json:"initialized"`
	Origin      float64   `json:"origin"` // 0 号格线价格（启动价，已按 tick 对齐）
	Step        float64   `json:"step"`
	Qty         float64   `json:"qty"`
	Dir         Direction `json:"dir"`
	Anchor      int       `json:"anchor"` // P0 对应的格线序号 A
	Round       int       `json:"round"`

	Profit      float64 `json:"profit"`       // 自上次落袋以来的纯利润
	Banked      float64 `json:"banked"`       // 已落袋的纯利润累计
	Locks       int     `json:"locks"`        // 落袋次数
	Flips       int     `json:"flips"`        // 换向次数
	Reanchors   int     `json:"reanchors"`    // 偏离重锚次数
	RealizedNet float64 `json:"realized_net"` // 累计已实现净盈亏（含手续费、资金费）
	Trips       int     `json:"trips"`        // 完成的止盈趟数
	Fees        float64 `json:"fees"`         // 累计估算手续费（按 maker 费率，止盈时记入；旧状态里没有这个字段，视为 0）

	// MarginBlocked：交易所因可用保证金不足拒绝了入场单。这是正常状态（常见于没有设置停机线时），
	// 引擎不再刷屏报错，等止盈释放保证金后自动继续。
	MarginBlocked bool `json:"margin_blocked,omitempty"`

	Stopped    bool   `json:"stopped"`             // 已停止开新单（停机线或账户保底触发）
	StopKind   string `json:"stop_kind,omitempty"` // "line"=停机线（可自动恢复）| "floor"=账户保底（需手动解除）
	StopReason string `json:"stop_reason,omitempty"`

	NextSeq int      `json:"next_seq"`
	Lots    []*Lot   `json:"lots"`
	Entries []*Entry `json:"entries"`
}
