package exchange

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

// 虚拟机器人用"不带 Key 的币安适配器"当只读行情通道。这个测试用本地假服务器验证：
// 1) 只发 GET、只访问公开的行情/规则路径，不带 API Key 头，不带签名参数；
// 2) 交易对规则、买卖价、K 线能被正确解析。
func TestBinanceKeylessAdapterIsReadOnlyAndParsesPublicData(t *testing.T) {
	var mu sync.Mutex
	var reqs []string
	violations := []string{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		reqs = append(reqs, r.Method+" "+r.URL.Path)
		if r.Method != http.MethodGet {
			violations = append(violations, "非 GET 请求: "+r.Method+" "+r.URL.Path)
		}
		if r.Header.Get("X-MBX-APIKEY") != "" {
			violations = append(violations, "带了 API Key 头: "+r.URL.Path)
		}
		if r.URL.Query().Get("signature") != "" {
			violations = append(violations, "带了签名参数: "+r.URL.Path)
		}
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/fapi/v1/exchangeInfo":
			_, _ = w.Write([]byte(`{"symbols":[
				{"symbol":"BTCUSDT","pricePrecision":2,"quantityPrecision":3,"filters":[]},
				{"symbol":"ETHUSDC","pricePrecision":2,"quantityPrecision":3,"filters":[
					{"filterType":"PRICE_FILTER","tickSize":"0.01","minPrice":"0.01","maxPrice":"100000"},
					{"filterType":"LOT_SIZE","stepSize":"0.001","minQty":"0.001","maxQty":"10000"},
					{"filterType":"MIN_NOTIONAL","notional":"20"}]}]}`))
		case "/fapi/v1/ticker/bookTicker":
			_, _ = w.Write([]byte(`{"symbol":"ETHUSDC","bidPrice":"2000.10","bidQty":"3.5","askPrice":"2000.20","askQty":"2.1","time":1700000000123}`))
		case "/fapi/v1/klines":
			_, _ = w.Write([]byte(`[[1700000000000,"2000.0","2005.5","1998.1","2003.2","123.4",1700000179999,"246000",100,"60","120000","0"],
				[1700000180000,"2003.2","2004.0","2001.0","2002.0","98.7",1700000359999,"197000",90,"50","100000","0"]]`))
		default:
			violations = append(violations, "访问了意料之外的路径: "+r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	b := NewBinanceFuturesExchange("", "", false)
	b.baseURL = srv.URL // 测试里指向本地假服务器
	ctx := context.Background()

	info, err := b.GetSymbolInfo(ctx, "ETHUSDC")
	if err != nil {
		t.Fatal(err)
	}
	if info.TickSize != 0.01 || info.StepSize != 0.001 || info.MinQuantity != 0.001 || info.MinNotional != 20 || info.PricePrecision != 2 || info.QuantityPrecision != 3 {
		t.Fatalf("交易对规则解析不符: %+v", info)
	}
	if _, err := b.GetSymbolInfo(ctx, "NOPE"); err == nil {
		t.Fatalf("不存在的交易对应报错")
	}
	tk, err := b.GetTicker(ctx, "ETHUSDC")
	if err != nil || tk.Bid != 2000.10 || tk.Ask != 2000.20 || tk.Price != (2000.10+2000.20)/2 || !tk.Timestamp.Equal(time.UnixMilli(1700000000123)) {
		t.Fatalf("买卖价解析不符: %+v %v", tk, err)
	}
	ks, err := b.GetKlines(ctx, "ETHUSDC", "3m", 2)
	if err != nil || len(ks) != 2 || ks[0].High != 2005.5 || ks[1].Close != 2002.0 || ks[0].Volume != 123.4 {
		t.Fatalf("K 线解析不符: %+v %v", ks, err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(violations) != 0 {
		t.Fatalf("只读通道违反了只读约束: %v", violations)
	}
	if len(reqs) != 4 {
		t.Fatalf("应只发出 4 个公开请求: %v", reqs)
	}
}

// 读取账户费率需要 API Key：验证请求带了 Key 和签名、只发 GET，并正确解析；没有 Key 时直接报错且不发请求。
func TestBinanceAccountRulesUsesSignedReadOnlyRequests(t *testing.T) {
	var mu sync.Mutex
	var reqs []string
	problems := []string{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.URL.Path == "/fapi/v1/time" { // 签名请求前适配器会先同步服务器时间（公开接口）
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(fmt.Sprintf(`{"serverTime":%d}`, time.Now().UnixMilli())))
			return
		}
		reqs = append(reqs, r.Method+" "+r.URL.Path)
		if r.Method != http.MethodGet {
			problems = append(problems, "非 GET: "+r.Method)
		}
		if r.Header.Get("X-MBX-APIKEY") != "test-key" || r.URL.Query().Get("signature") == "" || r.URL.Query().Get("timestamp") == "" {
			problems = append(problems, "缺少 Key/签名/时间戳: "+r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/fapi/v1/commissionRate":
			_, _ = w.Write([]byte(`{"symbol":"ETHUSDC","makerCommissionRate":"0.000180","takerCommissionRate":"0.000360"}`))
		case "/fapi/v1/leverageBracket":
			_, _ = w.Write([]byte(`[{"symbol":"ETHUSDC","notionalCoef":1.0,"brackets":[{"bracket":1,"initialLeverage":75,"notionalCap":10000,"notionalFloor":0,"maintMarginRatio":0.004,"cum":0.0},{"bracket":2,"initialLeverage":50,"notionalCap":50000,"notionalFloor":10000,"maintMarginRatio":0.005,"cum":10.0}]}]`))
		default:
			problems = append(problems, "意料之外的路径: "+r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	b := NewBinanceFuturesExchange("test-key", "test-secret", false)
	b.baseURL = srv.URL
	rules, err := b.GetAccountRules(context.Background(), "ETHUSDC")
	if err != nil {
		t.Fatal(err)
	}
	if rules.MakerFee != 0.00018 || rules.TakerFee != 0.00036 || rules.MaintMarginRate != 0.004 || rules.MaxLeverage != 75 {
		t.Fatalf("账户规则解析不符: %+v", rules)
	}
	mu.Lock()
	if len(problems) != 0 || len(reqs) != 2 {
		t.Fatalf("请求不合规: %v %v", problems, reqs)
	}
	mu.Unlock()

	keyless := NewBinanceFuturesExchange("", "", false)
	keyless.baseURL = srv.URL
	if _, err := keyless.GetAccountRules(context.Background(), "ETHUSDC"); err == nil {
		t.Fatalf("没有 API Key 应直接报错")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(reqs) != 2 {
		t.Fatalf("没有 Key 时不应发出任何请求: %v", reqs)
	}
}
