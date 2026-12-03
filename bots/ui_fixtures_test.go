package bots

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"gridbot/exchange"
	"gridbot/strategy"
)

// TestExportUIFixtures 把真实接口的返回导出成 JSON 夹具，供前端冒烟测试（Node）使用。
// 默认跳过；设置 GRIDBOT_UI_FIXTURES=目录 才运行。
func TestExportUIFixtures(t *testing.T) {
	dir := os.Getenv("GRIDBOT_UI_FIXTURES")
	if dir == "" {
		t.Skip("未设置 GRIDBOT_UI_FIXTURES")
	}
	r := newRig(t)
	a := r.createStart(rotatingSpec("ETH 新策略 <A>")) // 名称里带尖括号，顺便验证页面做了转义
	sb := rotatingSpec("ETH 新策略 B")
	sb.Sim.FillModel = "touch"
	b := r.createStart(sb)
	r.price(2000)
	r.step(a)
	r.step(b)
	// 一路下跌再回升：产生持仓、止盈、净值采样
	p := 2000.0
	for i := 0; i < 90; i++ {
		r.clock = r.clock.Add(31 * time.Second)
		if i < 50 {
			p -= 0.9
		} else {
			p += 0.7
		}
		r.price(p)
		r.step(a)
		r.step(b)
	}

	out := map[string]json.RawMessage{}
	get := func(url string) {
		rec := httptest.NewRecorder()
		r.svc.Handler().ServeHTTP(rec, httptest.NewRequest("GET", url, nil))
		if rec.Code != 200 {
			t.Fatalf("%s: %d %s", url, rec.Code, rec.Body.String())
		}
		out[url] = json.RawMessage(rec.Body.Bytes())
	}
	get("/api/bots/strategies")
	get("/api/bots/" + a)
	get("/api/bots/" + a + "/events?limit=60")
	get("/api/bots/" + a + "/equity?limit=800")
	get("/api/bots/compare?ids=" + a + "," + b)

	// 列表：两个真实机器人 + 一个手工构造的旧策略机器人（旧策略需要后台循环，这里只验证页面渲染）
	list, _ := r.svc.List()
	legacy := Summary{ID: "legacy1", Name: "ETH 旧策略", StrategyType: StrategyLegacy, Symbol: "ETHUSDC", Running: true, Asset: "USDC",
		Principal: 1000, Equity: 1003.2, ReturnPct: 0.32, MarginShare: 0.05, Trips: 12}
	list = append(list, legacy)
	lb, _ := json.Marshal(list)
	out["/api/bots"] = lb
	det := Detail{Summary: legacy, Spec: Spec{Name: "ETH 旧策略", StrategyType: StrategyLegacy, Symbol: "ETHUSDC"},
		OpenOrders: []exchange.Order{}, Positions: []exchange.Position{}, Legacy: &strategy.Snapshot{Symbol: "ETHUSDC", Mode: strategy.ModeNeutral, Center: 2000, Spacing: 10, SpacingPct: 0.5, CurrentPrice: 2001, RealizedPnL: 1.5, TotalPositionQuote: 150}}
	db, _ := json.Marshal(det)
	out["/api/bots/legacy1"] = db
	for _, u := range []string{"/api/bots/legacy1/events?limit=60", "/api/bots/legacy1/equity?limit=800"} {
		out[u] = json.RawMessage(`[]`)
	}
	out["meta"] = json.RawMessage(`{"a":"` + a + `","b":"` + b + `"}`)
	buf, _ := json.Marshal(out)
	if err := os.WriteFile(filepath.Join(dir, "fixtures.json"), buf, 0o644); err != nil {
		t.Fatal(err)
	}
	d, _ := r.svc.Get(context.Background(), a)
	t.Logf("夹具已导出：机器人 A 有 %d 笔仓位、%d 张挂单、%d 个净值采样", len(d.Rotating.Lots), len(d.OpenOrders), len(d.Summary.Name))
}
