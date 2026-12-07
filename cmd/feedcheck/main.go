// feedcheck 连接币安 U 本位合约的公共行情，打印一段时间内收到的事件统计，
// 用来确认行情源在你的网络环境里可用（不需要 API Key，不会下任何订单）。
//
// 用法：go run ./cmd/feedcheck -symbols ETHUSDC,SOLUSDT -seconds 15
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"sync"
	"time"

	"gridbot/marketdata"
)

type stat struct {
	trades, books, marks int
	last, bid, ask, mark float64
	rate                 float64
	next                 time.Time
	lastEvent            time.Time
}

func main() {
	symbols := flag.String("symbols", "ETHUSDC,SOLUSDT", "要订阅的交易对，逗号分隔")
	seconds := flag.Int("seconds", 15, "运行多少秒")
	base := flag.String("url", "", "WebSocket 基础地址（默认 wss://fstream.binance.com；程序会自动拼上 /public 和 /market）")
	flag.Parse()

	hub := marketdata.NewHub()
	var mu sync.Mutex
	stats := map[string]*stat{}
	var statusEvents []string
	hub.Subscribe("", func(ev marketdata.Event) {
		mu.Lock()
		defer mu.Unlock()
		if ev.Kind == marketdata.KindStatus {
			statusEvents = append(statusEvents, fmt.Sprintf("%s connected=%v %s", ev.Time.Format("15:04:05"), ev.Connected, ev.Note))
			return
		}
		s := stats[ev.Symbol]
		if s == nil {
			s = &stat{}
			stats[ev.Symbol] = s
		}
		s.lastEvent = ev.Time
		switch ev.Kind {
		case marketdata.KindTrade:
			s.trades++
			s.last = ev.Price
		case marketdata.KindBook:
			s.books++
			s.bid, s.ask = ev.Bid, ev.Ask
		case marketdata.KindMark:
			s.marks++
			s.mark, s.rate, s.next = ev.MarkPrice, ev.FundingRate, ev.NextFunding
		}
	})

	syms := strings.Split(*symbols, ",")
	feed := &marketdata.BinanceFeed{BaseURL: *base, Symbols: syms, Hub: hub,
		Logf: func(f string, a ...any) { fmt.Printf("[feed] "+f+"\n", a...) }}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt)
	defer cancel()
	ctx, cancel2 := context.WithTimeout(ctx, time.Duration(*seconds)*time.Second)
	defer cancel2()
	_ = feed.Run(ctx)

	mu.Lock()
	defer mu.Unlock()
	fmt.Printf("\n运行 %d 秒后的统计：\n", *seconds)
	ok := true
	for _, sym := range syms {
		s := stats[strings.ToUpper(strings.TrimSpace(sym))]
		if s == nil || s.trades+s.books+s.marks == 0 {
			fmt.Printf("  %-10s 没有收到任何事件！\n", sym)
			ok = false
			continue
		}
		// 三路数据缺一不可：模拟盘靠成交流撮合挂单，靠标记价流结算资金费。
		// 币安 2026-04-23 起旧入口只推 /public（买卖价），成交和标记价会悄悄消失，所以必须分开检查。
		var missing []string
		if s.trades == 0 {
			missing = append(missing, "成交流(aggTrade)")
		}
		if s.books == 0 {
			missing = append(missing, "买卖价流(bookTicker)")
		}
		if s.marks == 0 {
			missing = append(missing, "标记价流(markPrice)")
		}
		if len(missing) > 0 {
			fmt.Printf("  %-10s 缺少：%s\n", sym, strings.Join(missing, "、"))
			ok = false
		}
		fmt.Printf("  %-10s 成交 %d 笔  买卖价 %d 次  标记价 %d 次 | 最新价 %.4f 买一 %.4f 卖一 %.4f 标记价 %.4f 资金费率 %.6f%% 下次结算 %s\n",
			sym, s.trades, s.books, s.marks, s.last, s.bid, s.ask, s.mark, s.rate*100, s.next.UTC().Format("01-02 15:04"))
	}
	for _, e := range statusEvents {
		fmt.Println("  状态:", e)
	}
	if ok {
		fmt.Println("行情源工作正常。")
	} else {
		fmt.Println("行情源有问题：请检查网络、代理、交易对名称；若只缺成交流或标记价流，多半是用了币安已下线的旧版 WebSocket 地址。")
		os.Exit(1)
	}
}
