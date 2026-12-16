package exchange

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"gridbot/marketdata"
)

// 用假的 OKX 服务器验证：持仓模式、资金费率、手续费率三个能力的请求路径、签名头和解析。
func TestOKXHedgeFundingAndFeeRules(t *testing.T) {
	var mu sync.Mutex
	paths := map[string]string{}
	posMode := "long_short_mode"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		paths[r.URL.Path] = r.URL.RawQuery
		if r.Header.Get("OK-ACCESS-KEY") != "key" || r.Header.Get("OK-ACCESS-SIGN") == "" {
			t.Errorf("%s 缺少签名头", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v5/account/config":
			_, _ = w.Write([]byte(`{"code":"0","msg":"","data":[{"posMode":"` + posMode + `"}]}`))
		case "/api/v5/public/funding-rate":
			if r.URL.Query().Get("instId") == "NOFUND-USDC-SWAP" {
				_, _ = w.Write([]byte(`{"code":"0","msg":"","data":[]}`))
				return
			}
			_, _ = w.Write([]byte(`{"code":"0","msg":"","data":[{"instId":"ETH-USDC-SWAP","fundingRate":"-0.0001234"}]}`))
		case "/api/v5/account/trade-fee":
			_, _ = w.Write([]byte(`{"code":"0","msg":"","data":[{"maker":"-0.0002","taker":"-0.0005"}]}`))
		default:
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()

	o := NewOKXExchange("key", "secret", "pass", false)
	o.baseURL = srv.URL
	ctx := context.Background()

	if ok, err := o.IsHedgeMode(ctx); err != nil || !ok {
		t.Fatalf("long_short_mode 应为双向持仓: ok=%v err=%v", ok, err)
	}
	posMode = "net_mode"
	if ok, err := o.IsHedgeMode(ctx); err != nil || ok {
		t.Fatalf("net_mode 应为单向持仓: ok=%v err=%v", ok, err)
	}

	r, err := o.GetFundingRate(ctx, "ETHUSDC")
	if err != nil || r != -0.0001234 {
		t.Fatalf("资金费率 = %v err=%v", r, err)
	}
	if q := paths["/api/v5/public/funding-rate"]; q != "instId=ETH-USDC-SWAP" {
		t.Errorf("资金费率应查询 ETH-USDC-SWAP: %s", q)
	}
	if _, err := o.GetFundingRate(ctx, "NOFUND"+"USDC"); err == nil || !strings.Contains(err.Error(), "没有返回") {
		t.Fatalf("没有数据时应报错: %v", err)
	}

	rules, err := o.GetAccountRules(ctx, "ETHUSDC")
	if err != nil || rules.MakerFee != 0.0002 || rules.TakerFee != 0.0005 {
		t.Fatalf("费率应把 OKX 的负数换成正数成本: %+v err=%v", rules, err)
	}
	if q := paths["/api/v5/account/trade-fee"]; !strings.Contains(q, "instType=SWAP") || !strings.Contains(q, "instFamily=ETH-USDC") {
		t.Errorf("费率查询参数不对: %s", q)
	}
	if _, err := NewOKXSpotExchange("k", "s", "p", false).GetFundingRate(ctx, "ETHUSDC"); err == nil {
		t.Errorf("现货没有资金费率，应报错")
	}
}

// 行情源（marketdata）和交易适配器必须对同一个交易对订阅/下单同一个合约。
func TestOKXInstIDMatchesMarketData(t *testing.T) {
	o := NewOKXExchange("k", "s", "p", false)
	for _, sym := range []string{"ETHUSDC", "SOLUSDT", "btcusd", "BNBBUSD", "ODD"} {
		if a, b := o.instId(sym), marketdata.OKXInstID(sym); a != b {
			t.Errorf("%s: 适配器=%s 行情源=%s", sym, a, b)
		}
	}
}
