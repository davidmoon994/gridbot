package marketdata

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestParseBinanceMessages(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want Event
	}{
		{"组合流 aggTrade", `{"stream":"ethusdc@aggTrade","data":{"e":"aggTrade","E":1700000000100,"s":"ETHUSDC","a":5933014,"p":"2000.50","q":"0.250","f":100,"l":105,"T":1700000000050,"m":true}}`,
			Event{Kind: KindTrade, Symbol: "ETHUSDC", Time: time.UnixMilli(1700000000050).UTC(), Price: 2000.5, Qty: 0.25, BuyerMaker: true}},
		{"bookTicker", `{"stream":"ethusdc@bookTicker","data":{"e":"bookTicker","u":400900217,"E":1700000000200,"T":1700000000190,"s":"ETHUSDC","b":"2000.40","B":"3.1","a":"2000.50","A":"4.2"}}`,
			Event{Kind: KindBook, Symbol: "ETHUSDC", Time: time.UnixMilli(1700000000190).UTC(), Bid: 2000.4, BidQty: 3.1, Ask: 2000.5, AskQty: 4.2}},
		{"markPrice（单流格式）", `{"e":"markPriceUpdate","E":1700000001000,"s":"ETHUSDC","p":"2000.45","i":"2000.40","P":"2000.50","r":"0.00010000","T":1700006400000}`,
			Event{Kind: KindMark, Symbol: "ETHUSDC", Time: time.UnixMilli(1700000001000).UTC(), MarkPrice: 2000.45, FundingRate: 0.0001, NextFunding: time.UnixMilli(1700006400000).UTC()}},
	}
	for _, c := range cases {
		got, ok, err := ParseBinanceMessage([]byte(c.in))
		if err != nil || !ok {
			t.Fatalf("%s: ok=%v err=%v", c.name, ok, err)
		}
		if got != c.want {
			t.Errorf("%s:\n got %+v\nwant %+v", c.name, got, c.want)
		}
	}
	if _, ok, err := ParseBinanceMessage([]byte(`{"e":"somethingElse"}`)); ok || err != nil {
		t.Errorf("未知事件应被忽略: ok=%v err=%v", ok, err)
	}
	if _, _, err := ParseBinanceMessage([]byte(`not json`)); err == nil {
		t.Errorf("非法 JSON 应返回错误")
	}
}

// 币安 2026-03-06 起把 U 本位合约 WebSocket 拆成 /public 和 /market：
// bookTicker 走 /public，aggTrade 和 markPrice 走 /market，一个连接不能混用。
func TestFeedChannelURLs(t *testing.T) {
	f := &BinanceFeed{Symbols: []string{"ETHUSDC", "SOLUSDT"}}
	chs := f.channels()
	if len(chs) != feedChannelCount {
		t.Fatalf("入口数量 = %d, want %d", len(chs), feedChannelCount)
	}
	got := map[string]string{}
	for _, c := range chs {
		got[c.name] = f.channelURL(c)
	}
	want := map[string]string{
		"public": "wss://fstream.binance.com/public/stream?streams=ethusdc@bookTicker/solusdt@bookTicker",
		"market": "wss://fstream.binance.com/market/stream?streams=ethusdc@aggTrade/ethusdc@markPrice@1s/solusdt@aggTrade/solusdt@markPrice@1s",
	}
	for k, w := range want {
		if got[k] != w {
			t.Errorf("%s url =\n %s\nwant\n %s", k, got[k], w)
		}
	}
	// 自定义基础地址（测试网、本地模拟服务器）末尾的斜杠不应产生双斜杠
	f2 := &BinanceFeed{BaseURL: "wss://demo-fstream.binance.com/", Symbols: []string{"ETHUSDC"}}
	if u := f2.channelURL(f2.channels()[0]); u != "wss://demo-fstream.binance.com/public/stream?streams=ethusdc@bookTicker" {
		t.Errorf("自定义基础地址 url = %s", u)
	}
}

const (
	testBookMsg  = `{"stream":"ethusdc@bookTicker","data":{"e":"bookTicker","u":1,"E":1700000000200,"T":1700000000190,"s":"ETHUSDC","b":"2000.40","B":"3.1","a":"2000.50","A":"4.2"}}`
	testTradeMsg = `{"stream":"ethusdc@aggTrade","data":{"e":"aggTrade","E":1700000000100,"s":"ETHUSDC","p":"2000.50","q":"0.25","T":1700000000050,"m":false}}`
	testMarkMsg  = `{"stream":"ethusdc@markPrice@1s","data":{"e":"markPriceUpdate","E":1700000001000,"s":"ETHUSDC","p":"2000.45","P":"2000.50","r":"0.0001","T":1700006400000}}`
)

// feedRecorder 收集 Hub 上的事件，供测试断言。
type feedRecorder struct {
	mu     sync.Mutex
	counts map[Kind]int
	status []bool
}

func newFeedRecorder(hub *Hub) *feedRecorder {
	r := &feedRecorder{counts: map[Kind]int{}}
	hub.Subscribe("", func(ev Event) {
		r.mu.Lock()
		defer r.mu.Unlock()
		if ev.Kind == KindStatus {
			r.status = append(r.status, ev.Connected)
			return
		}
		r.counts[ev.Kind]++
	})
	return r
}

func (r *feedRecorder) snapshot() (map[Kind]int, []bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	c := map[Kind]int{}
	for k, v := range r.counts {
		c[k] = v
	}
	return c, append([]bool(nil), r.status...)
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.After(8 * time.Second)
	for !cond() {
		select {
		case <-deadline:
			t.Fatalf("超时：%s", what)
		case <-time.After(20 * time.Millisecond):
		}
	}
}

// 用本地 WebSocket 服务器模拟币安：验证两个入口的订阅地址、事件分发、
// 单条连接掉线后重连，以及状态事件只在“整体是否全部在线”变化时发布。
func TestFeedReconnectsAndPublishes(t *testing.T) {
	var mu sync.Mutex
	conns := map[string]int{}
	queries := map[string]string{}
	up := websocket.Upgrader{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		mu.Lock()
		conns[r.URL.Path]++
		n := conns[r.URL.Path]
		queries[r.URL.Path] = r.URL.RawQuery
		mu.Unlock()
		switch r.URL.Path {
		case "/public/stream":
			_ = c.WriteMessage(websocket.TextMessage, []byte(testBookMsg))
		case "/market/stream":
			_ = c.WriteMessage(websocket.TextMessage, []byte(testTradeMsg))
			_ = c.WriteMessage(websocket.TextMessage, []byte(testMarkMsg))
			if n == 1 { // /market 第一次连接：发完就断开，模拟掉线
				time.Sleep(50 * time.Millisecond)
				_ = c.Close()
				return
			}
		}
		<-r.Context().Done()
	}))
	defer srv.Close()

	hub := NewHub()
	rec := newFeedRecorder(hub)
	feed := &BinanceFeed{BaseURL: "ws" + strings.TrimPrefix(srv.URL, "http"), Symbols: []string{"ETHUSDC"}, Hub: hub}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = feed.Run(ctx); close(done) }()

	// 期望：两路都上线(true) → /market 掉线(false) → /market 重连后恢复(true)
	waitFor(t, "状态序列 true,false,true 且三种行情事件都收到", func() bool {
		c, st := rec.snapshot()
		return len(st) >= 3 && c[KindTrade] >= 2 && c[KindMark] >= 2 && c[KindBook] >= 1
	})
	cancel()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatalf("取消后 Run 应退出")
	}
	_, st := rec.snapshot()
	if st[0] != true || st[1] != false || st[2] != true {
		t.Fatalf("状态序列 = %v, want 前三个为 [true false true]", st)
	}
	mu.Lock()
	defer mu.Unlock()
	if conns["/public/stream"] != 1 {
		t.Errorf("/public 不应因 /market 掉线而重连: %d 次连接", conns["/public/stream"])
	}
	if conns["/market/stream"] < 2 {
		t.Errorf("/market 掉线后应重连: %d 次连接", conns["/market/stream"])
	}
	if q := queries["/public/stream"]; q != "streams=ethusdc@bookTicker" {
		t.Errorf("/public 订阅 = %s，只应包含 bookTicker", q)
	}
	if q := queries["/market/stream"]; q != "streams=ethusdc@aggTrade/ethusdc@markPrice@1s" {
		t.Errorf("/market 订阅 = %s，应包含 aggTrade 和 markPrice@1s", q)
	}
}

// 回归：2026-04-23 后旧入口只推 /public 的数据，/market 连得上但一条数据都没有。
// 此时不能悄悄只剩买卖价一路数据，/market 要因读超时被判定为卡死、不断重连并发布断线状态。
func TestFeedSilentMarketChannelIsDetected(t *testing.T) {
	var mu sync.Mutex
	marketConns := 0
	up := websocket.Upgrader{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		if r.URL.Path == "/public/stream" {
			for i := 0; i < 50 && r.Context().Err() == nil; i++ {
				_ = c.WriteMessage(websocket.TextMessage, []byte(testBookMsg))
				time.Sleep(20 * time.Millisecond)
			}
			return
		}
		mu.Lock()
		marketConns++
		mu.Unlock()
		<-r.Context().Done() // /market：接受连接，但永远不推数据
	}))
	defer srv.Close()

	hub := NewHub()
	rec := newFeedRecorder(hub)
	var logs []string
	var lmu sync.Mutex
	feed := &BinanceFeed{
		BaseURL: "ws" + strings.TrimPrefix(srv.URL, "http"), Symbols: []string{"ETHUSDC"}, Hub: hub,
		ReadTimeout: 150 * time.Millisecond,
		Logf: func(f string, a ...any) {
			lmu.Lock()
			logs = append(logs, fmt.Sprintf(f, a...))
			lmu.Unlock()
		},
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = feed.Run(ctx) }()

	waitFor(t, "/market 静默应触发至少一次重连", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return marketConns >= 2
	})
	c, st := rec.snapshot()
	if c[KindBook] == 0 || c[KindTrade] != 0 || c[KindMark] != 0 {
		t.Errorf("事件计数 = %v，应只有买卖价", c)
	}
	if len(st) != 0 {
		t.Errorf("/market 一条数据都没收到，整体状态不应变化（不应出现“已连接”）: %v", st)
	}
	lmu.Lock()
	defer lmu.Unlock()
	found := false
	for _, l := range logs {
		if strings.Contains(l, "行情连接结束[market]") {
			found = true
		}
	}
	if !found {
		t.Errorf("应在日志里留下 /market 连接结束的记录: %v", logs)
	}
}
