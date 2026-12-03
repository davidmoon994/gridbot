// Package marketdata 是行情中心：把币安（或回放文件、测试数据）的行情统一成 Event，
// 广播给所有订阅者（每个机器人的虚拟交易所各订阅一份）。
//
// 设计要点：
//   - 同步、按顺序分发：每个订阅者看到完全相同的事件序列，所以并行对比公平，回放结果可复现；
//   - 订阅者回调必须很快返回（只做内存里的撮合和记账），不能做网络或磁盘 IO；
//   - 事件自带时间戳，下游的"虚拟时钟"只用事件时间，不依赖本机时钟。
package marketdata

import (
	"sync"
	"time"
)

// Kind 是事件类型。
type Kind string

const (
	KindTrade  Kind = "trade"  // 逐笔（聚合）成交
	KindBook   Kind = "book"   // 最优买卖价
	KindMark   Kind = "mark"   // 标记价格与资金费率
	KindStatus Kind = "status" // 行情连接状态变化（断线/恢复）
)

// Event 是一个行情事件。只有与 Kind 对应的字段有意义。
type Event struct {
	Kind   Kind      `json:"k"`
	Symbol string    `json:"s,omitempty"`
	Time   time.Time `json:"t"`

	// KindTrade
	Price      float64 `json:"p,omitempty"`
	Qty        float64 `json:"q,omitempty"`
	BuyerMaker bool    `json:"m,omitempty"` // true=卖方主动（打到买盘）

	// KindBook
	Bid    float64 `json:"b,omitempty"`
	Ask    float64 `json:"a,omitempty"`
	BidQty float64 `json:"bq,omitempty"`
	AskQty float64 `json:"aq,omitempty"`

	// KindMark
	MarkPrice   float64   `json:"mp,omitempty"`
	FundingRate float64   `json:"fr,omitempty"`
	NextFunding time.Time `json:"nf,omitempty"`

	// KindStatus
	Connected bool   `json:"c,omitempty"`
	Note      string `json:"n,omitempty"`
}

// Handler 处理一个事件。
type Handler func(Event)

// Hub 把事件同步广播给订阅者。
type Hub struct {
	mu   sync.RWMutex
	subs map[int]sub
	next int
}

type sub struct {
	symbol string // 空串 = 订阅全部交易对（状态事件对所有订阅者都发）
	fn     Handler
}

func NewHub() *Hub { return &Hub{subs: map[int]sub{}} }

// Subscribe 订阅某个交易对（symbol 为空表示全部）。返回取消订阅的函数。
func (h *Hub) Subscribe(symbol string, fn Handler) (unsubscribe func()) {
	h.mu.Lock()
	id := h.next
	h.next++
	h.subs[id] = sub{symbol: symbol, fn: fn}
	h.mu.Unlock()
	return func() {
		h.mu.Lock()
		delete(h.subs, id)
		h.mu.Unlock()
	}
}

// Publish 按订阅顺序同步分发事件。
func (h *Hub) Publish(ev Event) {
	h.mu.RLock()
	ids := make([]int, 0, len(h.subs))
	for id := range h.subs {
		ids = append(ids, id)
	}
	h.mu.RUnlock()
	sortInts(ids) // 订阅顺序固定，保证行为可复现
	for _, id := range ids {
		h.mu.RLock()
		s, ok := h.subs[id]
		h.mu.RUnlock()
		if !ok {
			continue
		}
		if ev.Kind == KindStatus || s.symbol == "" || s.symbol == ev.Symbol {
			s.fn(ev)
		}
	}
}

func sortInts(a []int) {
	for i := 1; i < len(a); i++ {
		for j := i; j > 0 && a[j-1] > a[j]; j-- {
			a[j-1], a[j] = a[j], a[j-1]
		}
	}
}
