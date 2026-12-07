package marketdata

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

// BinanceFeed 订阅币安 U 本位合约的公共行情（不需要 API Key）。
//
// 币安自 2026-03-06 起把 U 本位合约的 WebSocket 拆成三个入口，2026-04-23 起旧入口
// （wss://fstream.binance.com/stream、/ws）只会推送 /public 的数据，/market 的数据不再推送：
//
//	/public  <symbol>@bookTicker    最优买卖价
//	/market  <symbol>@aggTrade      聚合成交
//	/market  <symbol>@markPrice@1s  标记价格与资金费率
//
// 一个连接只能属于其中一个入口，所以这里为每个入口各开一条连接（连接内是多个交易对的组合流），
// 两条连接各自独立重连。两条都收到过数据才算“行情已连接”；任何一条断开都会发布断线状态事件。
// 每条连接最长约 24 小时，会在 MaxLife 到期前主动重连；断线后指数退避自动重连。
// 断线和恢复会各发布一个 KindStatus 事件，下游据此记录数据缺口。
//
// 某条连接“连上了但不推数据”（比如用了已下线的旧入口）会被 ReadTimeout 判定为卡死并重连，
// 同时在日志里留下记录，而不是悄悄只剩一路数据。
type BinanceFeed struct {
	BaseURL      string        // 默认 wss://fstream.binance.com，后面会拼上 /public 或 /market
	Symbols      []string      // 如 ETHUSDC、SOLUSDT
	MarkInterval string        // "1s"（默认）或 ""（3 秒）
	MaxLife      time.Duration // 默认 23 小时
	ReadTimeout  time.Duration // 超过这么久没有任何消息就判定为卡死并重连，默认 45 秒
	Hub          *Hub
	Logf         func(format string, args ...any)

	mu    sync.Mutex
	up    map[string]bool // 各连接当前是否在线
	allUp bool            // 上一次对外发布的整体状态
}

func (f *BinanceFeed) logf(format string, args ...any) {
	if f.Logf != nil {
		f.Logf(format, args...)
	}
}

// feedChannel 是币安的一个行情入口；name 同时是 URL 路径（public / market）。
type feedChannel struct {
	name    string
	streams []string
}

// feedChannelCount 是 channels() 返回的入口数量，整体“已连接”要求这么多条都在线。
const feedChannelCount = 2

func (f *BinanceFeed) channels() []feedChannel {
	mark := "markPrice"
	if f.MarkInterval == "" || f.MarkInterval == "1s" {
		mark = "markPrice@1s"
	}
	var pub, mkt []string
	for _, s := range f.Symbols {
		l := strings.ToLower(s)
		pub = append(pub, l+"@bookTicker")
		mkt = append(mkt, l+"@aggTrade", l+"@"+mark)
	}
	return []feedChannel{{name: "public", streams: pub}, {name: "market", streams: mkt}}
}

func (f *BinanceFeed) channelURL(c feedChannel) string {
	base := strings.TrimRight(f.BaseURL, "/")
	if base == "" {
		base = "wss://fstream.binance.com"
	}
	return base + "/" + c.name + "/stream?streams=" + strings.Join(c.streams, "/")
}

// setUp 记录某条连接的在线状态；只有“整体是否全部在线”发生变化时才发布状态事件。
// 发布在锁内进行，保证状态事件的先后顺序与实际一致（下游处理函数不会回调到这里，不会死锁）。
func (f *BinanceFeed) setUp(name string, up bool, note string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.up == nil {
		f.up = map[string]bool{}
	}
	f.up[name] = up
	all := len(f.up) == feedChannelCount
	for _, v := range f.up {
		all = all && v
	}
	if all == f.allUp {
		return
	}
	f.allUp = all
	f.Hub.Publish(Event{Kind: KindStatus, Time: time.Now(), Connected: all, Note: note})
}

// Run 阻塞运行直到 ctx 结束；自动重连。
func (f *BinanceFeed) Run(ctx context.Context) error {
	if len(f.Symbols) == 0 {
		return errors.New("marketdata: 没有要订阅的交易对")
	}
	var wg sync.WaitGroup
	for _, c := range f.channels() {
		wg.Add(1)
		go func(c feedChannel) {
			defer wg.Done()
			f.runChannel(ctx, c)
		}(c)
	}
	wg.Wait()
	return nil
}

func (f *BinanceFeed) runChannel(ctx context.Context, c feedChannel) {
	backoff := time.Second
	for ctx.Err() == nil {
		started := time.Now()
		err := f.session(ctx, c)
		if ctx.Err() != nil {
			return
		}
		f.logf("行情连接结束[%s]: %v", c.name, err)
		f.setUp(c.name, false, fmt.Sprintf("%s: %v", c.name, err))
		if time.Since(started) > time.Minute {
			backoff = time.Second // 连接稳定过一阵，重置退避
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		if backoff < 30*time.Second {
			backoff *= 2
		}
	}
}

func (f *BinanceFeed) session(ctx context.Context, c feedChannel) error {
	conn, _, err := websocket.DefaultDialer.DialContext(ctx, f.channelURL(c), nil)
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

	first := true
	for {
		_ = conn.SetReadDeadline(time.Now().Add(readTimeout))
		_, msg, err := conn.ReadMessage()
		if err != nil {
			if time.Now().After(deadline) {
				return errors.New("连接到期，主动重连")
			}
			return err
		}
		if first { // 收到第一条消息才算在线：只连上不推数据的连接不能算“已连接”
			first = false
			f.setUp(c.name, true, "")
			f.logf("行情已连接[%s]: %s", c.name, strings.Join(f.Symbols, ","))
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
