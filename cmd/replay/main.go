// replay 用录制的行情文件（market_record_dir 目录下的 .jsonl.gz）离线回放虚拟机器人，
// 用同一套虚拟撮合批量比较不同参数。完全确定性：同样的文件和参数，结果逐位相同。
//
// 用法：
//
//	go run ./cmd/replay -file data/rec/ETHUSDC-20261201-000000.jsonl.gz -spec a.json,b.json
//	go run ./cmd/replay -file ... -spec a.json -fetch-info      # 从币安公共接口读取交易对规则
//
// spec 文件是机器人配置的 JSON（和控制台创建机器人时提交的内容相同，不含 start 字段），例如：
//
//	{"name":"ETH 步长5U","strategy_type":"rotating_grid","symbol":"ETHUSDC",
//	 "params":{"step_abs":5,"amount_quote":32,"profit_target":10},
//	 "vault":{"principal":1000,"leverage":10},"sim":{"fill_model":"trade_through"}}
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	"gridbot/bots"
	"gridbot/exchange"
	"gridbot/marketdata"
)

func main() {
	file := flag.String("file", "", "录制的行情文件（.jsonl 或 .jsonl.gz）")
	specs := flag.String("spec", "", "机器人配置 JSON 文件，逗号分隔可同时比较多个")
	tick := flag.Float64("tick", 0.01, "最小变动价位")
	step := flag.Float64("step", 0.001, "数量步长")
	minQty := flag.Float64("min-qty", 0.001, "最小下单量")
	minNotional := flag.Float64("min-notional", 5, "最小名义价值")
	maxLev := flag.Float64("max-lev", 50, "最大杠杆")
	fetch := flag.Bool("fetch-info", false, "从币安公共接口读取交易对规则（覆盖上面几个参数）")
	cycle := flag.Duration("cycle", 2*time.Second, "策略周期（按行情事件时间计）")
	asJSON := flag.Bool("json", false, "以 JSON 输出")
	flag.Parse()
	if *file == "" || *specs == "" {
		flag.Usage()
		os.Exit(2)
	}

	events, err := marketdata.ReadFile(*file)
	if err != nil {
		fmt.Fprintln(os.Stderr, "读取行情文件失败:", err)
		os.Exit(1)
	}
	fmt.Fprintf(os.Stderr, "读取 %d 个事件\n", len(events))

	var results []*bots.ReplayResult
	for _, path := range strings.Split(*specs, ",") {
		path = strings.TrimSpace(path)
		b, err := os.ReadFile(path)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		var spec bots.Spec
		if err := json.Unmarshal(b, &spec); err != nil {
			fmt.Fprintf(os.Stderr, "%s: 解析失败: %v\n", path, err)
			os.Exit(1)
		}
		info := exchange.SymbolInfo{PricePrecision: 2, QuantityPrecision: 3, MinNotional: *minNotional, MinQuantity: *minQty, TickSize: *tick, StepSize: *step, MaxLeverage: *maxLev}
		if *fetch {
			in, err := exchange.NewBinanceFuturesExchange("", "", false).GetSymbolInfo(context.Background(), strings.ToUpper(spec.Symbol))
			if err != nil {
				fmt.Fprintln(os.Stderr, "读取交易对规则失败:", err)
				os.Exit(1)
			}
			info = *in
		}
		r, err := bots.RunReplay(events, spec, bots.ReplayOptions{Info: info, TickEvery: *cycle})
		if err != nil {
			fmt.Fprintf(os.Stderr, "%s: %v\n", path, err)
			os.Exit(1)
		}
		results = append(results, r)
	}

	if *asJSON {
		_ = json.NewEncoder(os.Stdout).Encode(results)
		return
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "名称\t时长\t本金\t净值\t收益率\t最大回撤\t手续费\t资金费\t止盈趟数\t落袋\t换向\t重锚\t峰值保证金\t触价未成交\t停机\t强平")
	for _, r := range results {
		stop := "否"
		if r.Stopped {
			stop = "是"
			if r.StoppedAt != nil {
				stop = "是@" + r.StoppedAt.UTC().Format("01-02 15:04")
			}
		}
		liq := "否"
		if r.Liquidated {
			liq = "是"
		}
		fmt.Fprintf(w, "%s\t%s\t%.2f\t%.2f\t%+.2f%%\t-%.1f%%\t%.2f\t%+.3f\t%d\t%d\t%d\t%d\t%.0f%%\t%d\t%s\t%s\n",
			r.Name, r.Duration.Round(time.Minute), r.Principal, r.Equity, r.ReturnPct, r.MaxDDPct, r.Fees, r.Funding,
			r.Trips, r.Locks, r.Flips, r.Reanchors, r.PeakMargin*100, r.TouchedNotFilled, stop, liq)
		if r.AutoCanceled != 0 {
			fmt.Fprintf(w, "  ！%s: 有 %d 张只减仓单因持仓不足被自动撤销，策略台账可能有问题\n", r.Name, r.AutoCanceled)
		}
	}
	w.Flush()
}
