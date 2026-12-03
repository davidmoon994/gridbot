package marketdata

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/gorilla/websocket"
)

// BinanceFeed 订阅币安 U 本位合约的公共行情（不需要 API Key）：
//
//	<symbol>@aggTrade      聚合成交
//	<symbol>@bookTicker    最优买卖价
//	<symbol>@markPrice@1s  标记价格与资金费率
//
// 连接最长约 24 小时，会在 MaxLife 到期前主动重连；断线后指数退避自动重连。
// 断线和恢复会各发布一个 KindStatus 事件，下游据此记录数据缺口。
type BinanceFeed struct {
	BaseURL      string        // 默认 wss://fstream.binance.com
	Symbols      []string      // 如 ETHUSDC、SOLUSDT
	MarkInterval string        // "1s"（默认）或 ""（3 秒）
	MaxLife      time.Duration // 默认 23 小时
	ReadTimeout  time.Duration // 超过这么久没有任何消息就判定为卡死并重连，默认 45 秒
	Hub          *Hub
	Logf         func(format string, args ...any)
}

func (f *BinanceFeed) logf(format string, args ...any) {
	if f.Logf != nil {
		f.Logf(format, args...)
	}
}

func (f *BinanceFeed) url() string {
	base := f.BaseURL
	if base == "" {
		base = "wss://fstream.binance.com"
	}
	mark := "markPrice"
	if f.MarkInterval == "" || f.MarkInterval == "1s" {
		mark = "markPrice@1s"
	}
	var streams []string
	for _, s := range f.Symbols {
		l := strings.ToLower(s)
		streams = append(streams, l+"@aggTrade", l+"@bookTicker", l+"@"+mark)
	}
	return base + "/stream?streams=" + strings.Join(streams, "/")
}

// Run 阻塞运行直到 ctx 结束；自动重连。
func (f *BinanceFeed) Run(ctx context.Context) error {
	if len(f.Symbols) == 0 {
		return errors.New("marketdata: 没有要订阅的交易对")
	}
	backoff := time.Second
	for ctx.Err() == nil {
		started := time.Now()
		err := f.session(ctx)
		if ctx.Err() != nil {
			return nil
		}
		f.logf("行情连接结束: %v", err)
		f.Hub.Publish(Event{Kind: KindStatus, Time: time.Now(), Connected: false, Note: fmt.Sprint(err)})
		if time.Since(started) > time.Minute {
			backoff = time.Second // 连接稳定过一阵，重置退避
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(backoff):
		}
		if backoff < 30*time.Second {
			backoff *= 2
		}
	}
	return nil
}

func (f *BinanceFeed) session(ctx context.Context) error {
	conn, _, err := websocket.DefaultDialer.DialContext(ctx, f.url(), nil)
	if err != nil {
		return fmt.Errorf("连接失败: %w", err)
	}
	defer conn.Close()
	readTimeout := f.ReadTimeout
	if readTimeout <= 0 {
		readTimeout = 45 * time.Second
	}
	maxLife := f.MaxLife
	if maxLife <= 0 {
		maxLife = 23 * time.Hour
	}
	deadline := time.Now().Add(maxLife)
	conn.SetPingHandler(func(data string) error { // 服务器每隔几分钟发 ping，必须回 pong
		_ = conn.SetReadDeadline(time.Now().Add(readTimeout))
		return conn.WriteControl(websocket.PongMessage, []byte(data), time.Now().Add(5*time.Second))
	})
	go func() { // ctx 结束时让阻塞的读立刻返回
		select {
		case <-ctx.Done():
			_ = conn.Close()
		case <-time.After(time.Until(deadline)):
			_ = conn.Close()
		}
	}()

	f.Hub.Publish(Event{Kind: KindStatus, Time: time.Now(), Connected: true})
	f.logf("行情已连接: %s", strings.Join(f.Symbols, ","))
	for {
		_ = conn.SetReadDeadline(time.Now().Add(readTimeout))
		_, msg, err := conn.ReadMessage()
		if err != nil {
			if time.Now().After(deadline) {
				return errors.New("连接到期，主动重连")
			}
			return err
		}
		ev, ok, perr := ParseBinanceMessage(msg)
		if perr != nil {
			f.logf("忽略无法解析的行情消息: %v", perr)
			continue
		}
		if ok {
			f.Hub.Publish(ev)
		}
	}
}

// ---- 消息解析 ----

type combined struct {
	Stream string          `json:"stream"`
	Data   json.RawMessage `json:"data"`
}

// rawMsg 的字段刻意用 RawMessage 并为大小写不同的键各留一个字段：币安的消息里
// "a"（聚合成交 ID，数字）和 "A"（卖一数量，字符串）、"p"（标记价）和 "P"（预估结算价）只差大小写，
// 而 encoding/json 在没有精确匹配时会按不区分大小写匹配，容易互相串位。
type rawMsg struct {
	E  string `json:"e"`
	EV int64  `json:"E"`
	S  string `json:"s"`
	T  int64  `json:"T"`

	Pl json.RawMessage `json:"p"` // aggTrade 价格 / markPrice 标记价
	PU json.RawMessage `json:"P"` // markPrice 预估结算价（不使用）
	Ql json.RawMessage `json:"q"` // aggTrade 数量
	QU json.RawMessage `json:"Q"`
	Ml json.RawMessage `json:"m"` // aggTrade：买方是否为挂单方
	MU json.RawMessage `json:"M"`
	Al json.RawMessage `json:"a"` // aggTrade 成交 ID / bookTicker 卖一价
	AU json.RawMessage `json:"A"` // bookTicker 卖一数量
	Bl json.RawMessage `json:"b"` // bookTicker 买一价
	BU json.RawMessage `json:"B"` // bookTicker 买一数量
	R  json.RawMessage `json:"r"` // markPrice 资金费率
}

func num(raw json.RawMessage) float64 {
	s := strings.Trim(string(raw), `"`)
	v, _ := strconv.ParseFloat(s, 64)
	return v
}

// ParseBinanceMessage 把币安合约 WebSocket 的一条消息（组合流或单流）解析成 Event。
// 不认识的事件类型返回 ok=false。
func ParseBinanceMessage(b []byte) (ev Event, ok bool, err error) {
	var c combined
	data := b
	if json.Unmarshal(b, &c) == nil && len(c.Data) > 0 {
		data = c.Data
	}
	var m rawMsg
	if err := json.Unmarshal(data, &m); err != nil {
		return Event{}, false, err
	}
	ms := func(v int64) time.Time { return time.UnixMilli(v).UTC() }
	switch m.E {
	case "aggTrade":
		t := m.T
		if t == 0 {
			t = m.EV
		}
		return Event{Kind: KindTrade, Symbol: m.S, Time: ms(t), Price: num(m.Pl), Qty: num(m.Ql), BuyerMaker: string(m.Ml) == "true"}, true, nil
	case "bookTicker":
		t := m.T
		if t == 0 {
			t = m.EV
		}
		return Event{Kind: KindBook, Symbol: m.S, Time: ms(t), Bid: num(m.Bl), BidQty: num(m.BU), Ask: num(m.Al), AskQty: num(m.AU)}, true, nil
	case "markPriceUpdate":
		return Event{Kind: KindMark, Symbol: m.S, Time: ms(m.EV), MarkPrice: num(m.Pl), FundingRate: num(m.R), NextFunding: ms(m.T)}, true, nil
	}
	return Event{}, false, nil
}
