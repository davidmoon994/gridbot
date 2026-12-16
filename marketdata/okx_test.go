package marketdata

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

type okxCollector struct {
	mu     sync.Mutex
	events []Event
	status []bool
}

func newOKXCollector(h *Hub) *okxCollector {
	c := &okxCollector{}
	h.Subscribe("", func(ev Event) {
		c.mu.Lock()
		defer c.mu.Unlock()
		if ev.Kind == KindStatus {
			c.status = append(c.status, ev.Connected)
			return
		}
		c.events = append(c.events, ev)
	})
	return c
}

func (c *okxCollector) snap() ([]Event, []bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]Event(nil), c.events...), append([]bool(nil), c.status...)
}

func okxWSURL(srv *httptest.Server) string { return "ws" + strings.TrimPrefix(srv.URL, "http") }

func TestOKXInstID(t *testing.T) {
	for in, want := range map[string]string{
		"ETHUSDC": "ETH-USDC-SWAP", "ethusdt": "ETH-USDT-SWAP", "SOLUSDT": "SOL-USDT-SWAP", "BTCUSD": "BTC-USD-SWAP", "WEIRD": "WEIRD",
	} {
		if got := OKXInstID(in); got != want {
			t.Errorf("OKXInstID(%q) = %q, want %q", in, got, want)
		}
	}
}

// 订阅内容正确、四个频道都能解析成统一的事件、心跳会发出、状态只在真正收到数据后才变为已连接。
func TestOKXFeedSubscribesParsesAndPings(t *testing.T) {
	var mu sync.Mutex
	var subscribe map[string]any
	pings := 0
	up := websocket.Upgrader{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer c.Close()
		_, msg, err := c.ReadMessage()
		if err != nil {
			return
		}
		mu.Lock()
		_ = json.Unmarshal(msg, &subscribe)
		mu.Unlock()
		_ = c.WriteMessage(websocket.TextMessage, []byte(`{"event":"subscribe","arg":{"channel":"trades","instId":"ETH-USDC-SWAP"}}`))
		send := func(s string) { _ = c.WriteMessage(websocket.TextMessage, []byte(s)) }
		// 资金费率先到（标记价还未知，不应发出 mark 事件），随后标记价到达，应带上资金费率
		send(`{"arg":{"channel":"funding-rate","instId":"ETH-USDC-SWAP"},"data":[{"instId":"ETH-USDC-SWAP","fundingRate":"-0.0001234","nextFundingTime":"1700006400000","ts":"1700000000000"}]}`)
		send(`{"arg":{"channel":"mark-price","instId":"ETH-USDC-SWAP"},"data":[{"instId":"ETH-USDC-SWAP","markPx":"1430.45","ts":"1700000001000"}]}`)
		send(`{"arg":{"channel":"trades","instId":"ETH-USDC-SWAP"},"data":[{"instId":"ETH-USDC-SWAP","px":"1430.50","sz":"3","side":"sell","ts":"1700000002000"}]}`)
		send(`{"arg":{"channel":"bbo-tbt","instId":"ETH-USDC-SWAP"},"data":[{"asks":[["1430.60","12","0","1"]],"bids":[["1430.50","7","0","1"]],"ts":"1700000003000"}]}`)
		send(`{"arg":{"channel":"trades","instId":"UNKNOWN-USDC-SWAP"},"data":[{"px":"1","sz":"1","side":"buy","ts":"1700000004000"}]}`) // 没订阅的合约，忽略
		for {                                                                                                                            // 回复心跳
			_, m, err := c.ReadMessage()
			if err != nil {
				return
			}
			if string(m) == "ping" {
				mu.Lock()
				pings++
				mu.Unlock()
				_ = c.WriteMessage(websocket.TextMessage, []byte("pong"))
			}
		}
	}))
	defer srv.Close()

	hub := NewHub()
	col := newOKXCollector(hub)
	feed := &OKXFeed{BaseURL: okxWSURL(srv), Symbols: []string{"ETHUSDC"}, Hub: hub, PingEvery: 40 * time.Millisecond}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = feed.Run(ctx) }()

	waitFor(t, "收到全部事件和至少一次心跳", func() bool {
		ev, _ := col.snap()
		mu.Lock()
		defer mu.Unlock()
		return len(ev) >= 3 && pings >= 1
	})
	ev, st := col.snap()
	mu.Lock()
	args, _ := subscribe["args"].([]any)
	mu.Unlock()
	if subscribe["op"] != "subscribe" || len(args) != 4 {
		t.Fatalf("应订阅 1 个合约 × 4 个频道: %v", subscribe)
	}
	chans := map[string]bool{}
	for _, a := range args {
		m := a.(map[string]any)
		if m["instId"] != "ETH-USDC-SWAP" {
			t.Errorf("订阅的合约不对: %v", m)
		}
		chans[m["channel"].(string)] = true
	}
	for _, want := range []string{"trades", "bbo-tbt", "mark-price", "funding-rate"} {
		if !chans[want] {
			t.Errorf("缺少频道 %s", want)
		}
	}
	byKind := map[Kind]Event{}
	for _, e := range ev {
		byKind[e.Kind] = e
		if e.Symbol != "ETHUSDC" {
			t.Errorf("事件的交易对应是 ETHUSDC（不是合约 ID）: %q", e.Symbol)
		}
	}
	if len(ev) != 3 {
		t.Errorf("应只有 mark/trade/book 三个事件（资金费率先于标记价到达时不发，没订阅的合约要忽略）: %d %+v", len(ev), ev)
	}
	if m := byKind[KindMark]; m.MarkPrice != 1430.45 || m.FundingRate != -0.0001234 || m.NextFunding.UnixMilli() != 1700006400000 {
		t.Errorf("标记价事件应带上最近的资金费率: %+v", m)
	}
	if tr := byKind[KindTrade]; tr.Price != 1430.5 || tr.Qty != 3 || !tr.BuyerMaker || tr.Time.UnixMilli() != 1700000002000 {
		t.Errorf("成交事件不对（side=sell 表示买方是挂单方）: %+v", tr)
	}
	if b := byKind[KindBook]; b.Bid != 1430.5 || b.Ask != 1430.6 || b.BidQty != 7 || b.AskQty != 12 {
		t.Errorf("买卖价事件不对: %+v", b)
	}
	if len(st) != 1 || !st[0] {
		t.Errorf("状态应只发布一次“已连接”: %v", st)
	}
}

// 订阅被 OKX 拒绝：不能悄悄无数据，要重连并且从不显示“已连接”。
func TestOKXFeedRejectedSubscriptionReconnects(t *testing.T) {
	var mu sync.Mutex
	conns := 0
	up := websocket.Upgrader{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer c.Close()
		mu.Lock()
		conns++
		mu.Unlock()
		if _, _, err := c.ReadMessage(); err != nil {
			return
		}
		_ = c.WriteMessage(websocket.TextMessage, []byte(`{"event":"error","code":"60018","msg":"Wrong URL or channel:bbo-tbt doesn't exist"}`))
		time.Sleep(50 * time.Millisecond)
	}))
	defer srv.Close()
	hub := NewHub()
	col := newOKXCollector(hub)
	var logs []string
	var lmu sync.Mutex
	feed := &OKXFeed{BaseURL: okxWSURL(srv), Symbols: []string{"ETHUSDC"}, Hub: hub, Logf: func(f string, a ...any) {
		lmu.Lock()
		logs = append(logs, strings.TrimSpace(f))
		lmu.Unlock()
	}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = feed.Run(ctx) }()
	waitFor(t, "被拒绝后应重连", func() bool { mu.Lock(); defer mu.Unlock(); return conns >= 2 })
	if _, st := col.snap(); len(st) != 0 {
		t.Errorf("订阅被拒绝时不应出现任何连接状态变化: %v", st)
	}
	lmu.Lock()
	defer lmu.Unlock()
	if len(logs) == 0 || !strings.Contains(strings.Join(logs, "|"), "OKX 行情连接结束") {
		t.Errorf("应留下连接结束的日志: %v", logs)
	}
}

// 回归：只有心跳回复、没有任何行情数据，必须被识别为卡死（不能因为 pong 一直在回就认为一切正常）。
func TestOKXFeedOnlyHeartbeatsIsDetectedAsSilent(t *testing.T) {
	var mu sync.Mutex
	conns := 0
	up := websocket.Upgrader{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer c.Close()
		mu.Lock()
		conns++
		mu.Unlock()
		_, _, _ = c.ReadMessage()
		_ = c.WriteMessage(websocket.TextMessage, []byte(`{"event":"subscribe","arg":{"channel":"trades","instId":"ETH-USDC-SWAP"}}`))
		for {
			_, m, err := c.ReadMessage()
			if err != nil {
				return
			}
			if string(m) == "ping" {
				_ = c.WriteMessage(websocket.TextMessage, []byte("pong"))
			}
		}
	}))
	defer srv.Close()
	hub := NewHub()
	col := newOKXCollector(hub)
	feed := &OKXFeed{BaseURL: okxWSURL(srv), Symbols: []string{"ETHUSDC"}, Hub: hub, ReadTimeout: 200 * time.Millisecond, PingEvery: 30 * time.Millisecond}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = feed.Run(ctx) }()
	waitFor(t, "只有心跳时应因读超时重连", func() bool { mu.Lock(); defer mu.Unlock(); return conns >= 2 })
	if ev, st := col.snap(); len(ev) != 0 || len(st) != 0 {
		t.Errorf("没有行情数据时不应有任何事件或“已连接”状态: ev=%d st=%v", len(ev), st)
	}
}
