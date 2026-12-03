package marketdata

import (
	"context"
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

func TestFeedURL(t *testing.T) {
	f := &BinanceFeed{Symbols: []string{"ETHUSDC", "SOLUSDT"}}
	got := f.url()
	want := "wss://fstream.binance.com/stream?streams=ethusdc@aggTrade/ethusdc@bookTicker/ethusdc@markPrice@1s/solusdt@aggTrade/solusdt@bookTicker/solusdt@markPrice@1s"
	if got != want {
		t.Fatalf("url = %s", got)
	}
}

// 用本地 WebSocket 服务器模拟币安：验证订阅地址、事件分发、断线重连与状态事件。
func TestFeedReconnectsAndPublishes(t *testing.T) {
	var mu sync.Mutex
	conns := 0
	var gotQuery string
	up := websocket.Upgrader{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		mu.Lock()
		conns++
		n := conns
		gotQuery = r.URL.RawQuery
		mu.Unlock()
		msg := `{"stream":"ethusdc@aggTrade","data":{"e":"aggTrade","E":1700000000100,"s":"ETHUSDC","p":"2000.50","q":"0.25","T":1700000000050,"m":false}}`
		_ = c.WriteMessage(websocket.TextMessage, []byte(msg))
		if n == 1 { // 第一次连接：发完一条就断开，模拟掉线
			time.Sleep(50 * time.Millisecond)
			_ = c.Close()
			return
		}
		<-r.Context().Done()
	}))
	defer srv.Close()

	hub := NewHub()
	var mu2 sync.Mutex
	var kinds []string
	hub.Subscribe("", func(ev Event) {
		mu2.Lock()
		kinds = append(kinds, string(ev.Kind)+map[bool]string{true: "+", false: "-"}[ev.Connected])
		mu2.Unlock()
	})
	feed := &BinanceFeed{BaseURL: "ws" + strings.TrimPrefix(srv.URL, "http"), Symbols: []string{"ETHUSDC"}, Hub: hub}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = feed.Run(ctx); close(done) }()

	deadline := time.After(8 * time.Second)
	for {
		mu2.Lock()
		n := len(kinds)
		mu2.Unlock()
		if n >= 5 { // status+ trade status- status+ trade
			break
		}
		select {
		case <-deadline:
			mu2.Lock()
			t.Fatalf("超时，只收到 %v", kinds)
			mu2.Unlock()
		case <-time.After(20 * time.Millisecond):
		}
	}
	cancel()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatalf("取消后 Run 应退出")
	}
	mu2.Lock()
	defer mu2.Unlock()
	want := []string{"status+", "trade-", "status-", "status+", "trade-"}
	for i, w := range want {
		if kinds[i] != w {
			t.Fatalf("事件序列 = %v, want 前 5 个为 %v", kinds, want)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if conns < 2 || !strings.Contains(gotQuery, "streams=ethusdc@aggTrade/ethusdc@bookTicker/ethusdc@markPrice@1s") {
		t.Fatalf("应重连至少一次且订阅正确的流: conns=%d query=%s", conns, gotQuery)
	}
}
