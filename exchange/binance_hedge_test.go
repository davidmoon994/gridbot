package exchange

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// 验证持仓模式检查走的是签名接口、资金费率走的是公开接口，并且能正确解析结果。
func TestBinanceHedgeModeAndFundingRate(t *testing.T) {
	var mu sync.Mutex
	var signedPaths, publicPaths []string
	dual := true
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		signed := r.URL.Query().Get("signature") != ""
		switch r.URL.Path {
		case "/fapi/v1/time":
			_, _ = w.Write([]byte(`{"serverTime":1700000000000}`))
		case "/fapi/v1/positionSide/dual":
			signedPaths = append(signedPaths, r.Method+" "+r.URL.Path)
			if !signed || r.Header.Get("X-MBX-APIKEY") == "" {
				t.Errorf("持仓模式查询必须带签名和 Key")
			}
			if dual {
				_, _ = w.Write([]byte(`{"dualSidePosition":true}`))
			} else {
				_, _ = w.Write([]byte(`{"dualSidePosition":false}`))
			}
		case "/fapi/v1/premiumIndex":
			publicPaths = append(publicPaths, r.Method+" "+r.URL.Path)
			if signed {
				t.Errorf("资金费率是公开接口，不应带签名")
			}
			if r.URL.Query().Get("symbol") == "NOFUNDING" {
				_, _ = w.Write([]byte(`{"symbol":"NOFUNDING"}`))
				return
			}
			_, _ = w.Write([]byte(`{"symbol":"ETHUSDC","markPrice":"1430.45","lastFundingRate":"-0.00114700"}`))
		default:
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()

	b := NewBinanceFuturesExchange("key", "secret", false)
	b.baseURL = srv.URL
	ctx := context.Background()

	ok, err := b.IsHedgeMode(ctx)
	if err != nil || !ok {
		t.Fatalf("双向持仓账户应返回 true: ok=%v err=%v", ok, err)
	}
	dual = false
	ok, err = b.IsHedgeMode(ctx)
	if err != nil || ok {
		t.Fatalf("单向持仓账户应返回 false: ok=%v err=%v", ok, err)
	}

	r, err := b.GetFundingRate(ctx, "ETHUSDC")
	if err != nil || r != -0.001147 {
		t.Fatalf("资金费率 = %v err=%v, want -0.001147", r, err)
	}
	if _, err := b.GetFundingRate(ctx, "NOFUNDING"); err == nil || !strings.Contains(err.Error(), "没有返回") {
		t.Fatalf("交易所没返回资金费率时应报错: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(signedPaths) != 2 || len(publicPaths) != 2 {
		t.Fatalf("请求次数不对: signed=%v public=%v", signedPaths, publicPaths)
	}
}
