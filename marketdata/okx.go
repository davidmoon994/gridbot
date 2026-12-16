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

// okxQuoteAssets 与 exchange 包里 OKX 适配器识别报价货币的列表保持一致（有测试对照）。
var okxQuoteAssets = []string{"USDT", "USDC", "USD", "BUSD"}

// OKXInstID 把 "ETHUSDC" 这样的交易对换成 OKX 永续合约的 ID "ETH-USDC-SWAP"。
func OKXInstID(symbol string) string {
	up := strings.ToUpper(symbol)
	for _, q := range okxQuoteAssets {
		if strings.HasSuffix(up, q) && len(up) > len(q) {
			return strings.TrimSuffix(up, q) + "-" + q + "-SWAP"
		}
	}
	return up
}

// OKXFeed 订阅 OKX 永续合约的公共行情（不需要 API Key），发布与币安行情源相同格式的事件：
//
//	trades        → KindTrade（成交，数量单位是合约张数）
//	bbo-tbt       → KindBook（最优买卖价）
//	mark-price    → KindMark（标记价，带上最近一次的资金费率）
//	funding-rate  → 更新资金费率，并在已知标记价时发出 KindMark
//
// 只有收到真正的行情数据才算“已连接”：连上了但不推数据（订阅被拒、频道不可用）、
// 或只有心跳回复而没有数据，都会被读超时判定为卡死并重连，同时留下日志。
type OKXFeed struct {
	BaseURL     string        // 默认 wss://ws.okx.com:8443/ws/v5/public
	Symbols     []string      // 如 ETHUSDC
	MaxLife     time.Duration // 默认 23 小时
	ReadTimeout time.Duration // 超过这么久没有行情数据就重连，默认 45 秒
	PingEvery   time.Duration // OKX 连接 30 秒没有数据会被断开，所以要定期发 "ping"，默认 20 秒
	Hub         *Hub
	Logf        func(format string, args ...any)

	mu      sync.Mutex
	up      bool
	mark    map[string]float64 // 各交易对最近的标记价
	funding map[string]okxFund // 各交易对最近的资金费率
}

type okxFund struct {
	rate float64
	next time.Time
}

func (f *OKXFeed) logf(format string, args ...any) {
	if f.Logf != nil {
		f.Logf(format, args...)
	}
}

func (f *OKXFeed) setUp(up bool, note string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.up == up {
		return
	}
	f.up = up
	f.Hub.Publish(Event{Kind: KindStatus, Time: time.Now(), Connected: up, Note: note})
}

// Run 阻塞运行直到 ctx 结束；自动重连（指数退避，最长 30 秒）。
func (f *OKXFeed) Run(ctx context.Context) error {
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
		f.logf("OKX 行情连接结束: %v", err)
		f.setUp(false, fmt.Sprintf("okx: %v", err))
		if time.Since(started) > time.Minute {
			backoff = time.Second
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

func (f *OKXFeed) session(ctx context.Context) error {
	base := f.BaseURL
	if base == "" {
		base = "wss://ws.okx.com:8443/ws/v5/public"
	}
	conn, _, err := websocket.DefaultDialer.DialContext(ctx, base, nil)
	if err != nil {
		return fmt.Errorf("连接失败: %w", err)
	}
	defer conn.Close()
	readTimeout, maxLife, pingEvery := f.ReadTimeout, f.MaxLife, f.PingEvery
	if readTimeout <= 0 {
		readTimeout = 45 * time.Second
	}
	if maxLife <= 0 {
		maxLife = 23 * time.Hour
	}
	if pingEvery <= 0 {
		pingEvery = 20 * time.Second
	}
	inst := map[string]string{} // instId → 交易对
	var args []map[string]string
	for _, s := range f.Symbols {
		id := OKXInstID(s)
		inst[id] = strings.ToUpper(s)
		for _, ch := range []string{"trades", "bbo-tbt", "mark-price", "funding-rate"} {
			args = append(args, map[string]string{"channel": ch, "instId": id})
		}
	}
	if err := conn.WriteJSON(map[string]any{"op": "subscribe", "args": args}); err != nil {
		return fmt.Errorf("发送订阅失败: %w", err)
	}
	deadline := time.Now().Add(maxLife)
	stop := make(chan struct{})
	defer close(stop)
	var wmu sync.Mutex
	go func() { // 心跳 + ctx/到期时关闭连接让阻塞的读立刻返回
		t := time.NewTicker(pingEvery)
		defer t.Stop()
		life := time.NewTimer(time.Until(deadline))
		defer life.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ctx.Done():
				_ = conn.Close()
				return
			case <-life.C:
				_ = conn.Close()
				return
			case <-t.C:
				wmu.Lock()
				_ = conn.WriteMessage(websocket.TextMessage, []byte("ping"))
				wmu.Unlock()
			}
		}
	}()

	_ = conn.SetReadDeadline(time.Now().Add(readTimeout))
	for {
		_, msg, err := conn.ReadMessage()
		if err != nil {
			if time.Now().After(deadline) {
				return errors.New("连接到期，主动重连")
			}
			return err
		}
		if string(msg) == "pong" { // 心跳回复不算行情数据，不刷新读超时
			continue
		}
		evs, kind, perr := f.parse(msg, inst)
		switch {
		case perr != nil:
			return perr // 订阅被拒绝等：重连并留下原因
		case kind == "event":
			continue // 订阅确认
		}
		if len(evs) == 0 {
			continue
		}
		_ = conn.SetReadDeadline(time.Now().Add(readTimeout)) // 只有真正的行情数据才刷新超时
		if !f.isUp() {
			f.setUp(true, "")
			f.logf("OKX 行情已连接: %s", strings.Join(f.Symbols, ","))
		}
		for _, ev := range evs {
			f.Hub.Publish(ev)
		}
	}
}

func (f *OKXFeed) isUp() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.up
}

type okxArg struct {
	Channel string `json:"channel"`
	InstID  string `json:"instId"`
}

// parse 解析一条消息。kind = "event" 表示订阅确认之类的控制消息；订阅失败返回 error。
func (f *OKXFeed) parse(b []byte, inst map[string]string) (evs []Event, kind string, err error) {
	var m struct {
		Event string          `json:"event"`
		Code  string          `json:"code"`
		Msg   string          `json:"msg"`
		Arg   okxArg          `json:"arg"`
		Data  json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, "", nil // 不认识的消息直接忽略
	}
	if m.Event == "error" {
		return nil, "event", fmt.Errorf("OKX 拒绝了订阅: %s %s", m.Code, m.Msg)
	}
	if m.Event != "" {
		return nil, "event", nil
	}
	sym := inst[m.Arg.InstID]
	if sym == "" || len(m.Data) == 0 {
		return nil, "", nil
	}
	ms := func(s string) time.Time {
		v, _ := strconv.ParseInt(s, 10, 64)
		return time.UnixMilli(v).UTC()
	}
	fl := func(s string) float64 { v, _ := strconv.ParseFloat(s, 64); return v }
	switch m.Arg.Channel {
	case "trades":
		var d []struct{ Px, Sz, Side, Ts string }
		if json.Unmarshal(m.Data, &d) != nil {
			return nil, "", nil
		}
		for _, t := range d {
			evs = append(evs, Event{Kind: KindTrade, Symbol: sym, Time: ms(t.Ts), Price: fl(t.Px), Qty: fl(t.Sz), BuyerMaker: t.Side == "sell"})
		}
	case "bbo-tbt":
		var d []struct {
			Asks, Bids [][]string
			Ts         string
		}
		if json.Unmarshal(m.Data, &d) != nil {
			return nil, "", nil
		}
		for _, t := range d {
			if len(t.Asks) == 0 || len(t.Bids) == 0 || len(t.Asks[0]) < 2 || len(t.Bids[0]) < 2 {
				continue
			}
			evs = append(evs, Event{Kind: KindBook, Symbol: sym, Time: ms(t.Ts), Bid: fl(t.Bids[0][0]), BidQty: fl(t.Bids[0][1]), Ask: fl(t.Asks[0][0]), AskQty: fl(t.Asks[0][1])})
		}
	case "mark-price":
		var d []struct{ MarkPx, Ts string }
		if json.Unmarshal(m.Data, &d) != nil {
			return nil, "", nil
		}
		f.mu.Lock()
		if f.mark == nil {
			f.mark = map[string]float64{}
		}
		for _, t := range d {
			f.mark[sym] = fl(t.MarkPx)
			fd := f.funding[sym]
			evs = append(evs, Event{Kind: KindMark, Symbol: sym, Time: ms(t.Ts), MarkPrice: fl(t.MarkPx), FundingRate: fd.rate, NextFunding: fd.next})
		}
		f.mu.Unlock()
	case "funding-rate":
		var d []struct{ FundingRate, NextFundingTime, Ts string }
		if json.Unmarshal(m.Data, &d) != nil {
			return nil, "", nil
		}
		f.mu.Lock()
		if f.funding == nil {
			f.funding = map[string]okxFund{}
		}
		for _, t := range d {
			fd := okxFund{rate: fl(t.FundingRate), next: ms(t.NextFundingTime)}
			f.funding[sym] = fd
			if mk := f.mark[sym]; mk > 0 {
				evs = append(evs, Event{Kind: KindMark, Symbol: sym, Time: ms(t.Ts), MarkPrice: mk, FundingRate: fd.rate, NextFunding: fd.next})
			}
		}
		f.mu.Unlock()
	}
	return evs, "", nil
}
