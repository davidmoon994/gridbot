package bots

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func (r *rig) do(method, path string, body any) (*httptest.ResponseRecorder, map[string]any) {
	r.t.Helper()
	var rd *bytes.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	} else {
		rd = bytes.NewReader(nil)
	}
	req := httptest.NewRequest(method, path, rd)
	rec := httptest.NewRecorder()
	r.svc.Handler().ServeHTTP(rec, req)
	var m map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &m)
	return rec, m
}

func TestHTTPFlow(t *testing.T) {
	r := newRig(t)

	// 策略目录：两个策略，参数声明完整
	rec := httptest.NewRecorder()
	r.svc.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/api/bots/strategies", nil))
	var cat []StrategyInfo
	if err := json.Unmarshal(rec.Body.Bytes(), &cat); err != nil || len(cat) != 2 {
		t.Fatalf("策略目录: %v %s", err, rec.Body.String())
	}
	for _, c := range cat {
		if len(c.Params) < 5 {
			t.Errorf("%s 参数声明太少", c.Type)
		}
	}

	// 创建（不启动）
	spec := rotatingSpec("HTTP 机器人")
	rec, m := r.do("POST", "/api/bots", spec)
	if rec.Code != http.StatusCreated || m["id"] == nil {
		t.Fatalf("创建失败: %d %s", rec.Code, rec.Body.String())
	}
	id := m["id"].(string)

	// 非法参数 → 400
	bad := rotatingSpec("")
	if rec, _ := r.do("POST", "/api/bots", bad); rec.Code != http.StatusBadRequest {
		t.Fatalf("非法配置应返回 400: %d", rec.Code)
	}
	// 请求体不是 JSON → 400
	req := httptest.NewRequest("POST", "/api/bots", bytes.NewReader([]byte("not json")))
	rec2 := httptest.NewRecorder()
	r.svc.Handler().ServeHTTP(rec2, req)
	if rec2.Code != http.StatusBadRequest {
		t.Fatalf("坏请求体应返回 400: %d", rec2.Code)
	}

	// 启动
	if rec, _ := r.do("POST", "/api/bots/"+id+"/start", nil); rec.Code != http.StatusOK {
		t.Fatalf("启动失败: %d %s", rec.Code, rec.Body.String())
	}
	if rec, _ := r.do("POST", "/api/bots/"+id+"/start", nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("重复启动应返回 400: %d", rec.Code)
	}
	r.price(2000)
	r.step(id)

	// 列表与详情
	rec = httptest.NewRecorder()
	r.svc.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/api/bots", nil))
	var list []Summary
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil || len(list) != 1 || !list[0].Running || list[0].Principal != 1000 {
		t.Fatalf("列表: %v %s", err, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	r.svc.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/api/bots/"+id, nil))
	var det Detail
	if err := json.Unmarshal(rec.Body.Bytes(), &det); err != nil || det.Rotating == nil || len(det.OpenOrders) != 6 || det.Account.Equity != 1000 {
		t.Fatalf("详情: %v %s", err, rec.Body.String())
	}
	if rec, _ := r.do("GET", "/api/bots/nope", nil); rec.Code != http.StatusNotFound {
		t.Fatalf("不存在应返回 404: %d", rec.Code)
	}

	// 金库调整
	if rec, _ := r.do("POST", "/api/bots/"+id+"/vault/adjust", map[string]any{"delta": 200}); rec.Code != http.StatusOK {
		t.Fatalf("调整失败: %d %s", rec.Code, rec.Body.String())
	}
	if rec, _ := r.do("POST", "/api/bots/"+id+"/vault/adjust", map[string]any{"delta": 0}); rec.Code != http.StatusBadRequest {
		t.Fatalf("delta=0 应返回 400")
	}
	if rec, _ := r.do("POST", "/api/bots/"+id+"/vault/adjust", map[string]any{"delta": -99999}); rec.Code != http.StatusBadRequest {
		t.Fatalf("调整到非正本金应返回 400")
	}

	// 事件、净值、对比
	r.clock = r.clock.Add(time.Minute)
	r.price(2000)
	r.step(id)
	rec = httptest.NewRecorder()
	r.svc.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/api/bots/"+id+"/events?limit=5", nil))
	var evs []map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &evs); err != nil || len(evs) == 0 || len(evs) > 5 {
		t.Fatalf("事件: %v %s", err, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	r.svc.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/api/bots/"+id+"/equity", nil))
	var pts []map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &pts); err != nil || len(pts) == 0 {
		t.Fatalf("净值: %v %s", err, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	r.svc.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/api/bots/compare?ids="+id+",missing", nil))
	var cmp []CompareItem
	if err := json.Unmarshal(rec.Body.Bytes(), &cmp); err != nil || len(cmp) != 1 || cmp[0].Summary.Principal != 1200 {
		t.Fatalf("对比: %v %s", err, rec.Body.String())
	}

	// 停止、删除
	if rec, _ := r.do("POST", "/api/bots/"+id+"/stop", nil); rec.Code != http.StatusOK {
		t.Fatalf("停止失败: %d", rec.Code)
	}
	if rec, _ := r.do("DELETE", "/api/bots/"+id, nil); rec.Code != http.StatusOK {
		t.Fatalf("删除失败: %d", rec.Code)
	}
	if rec, _ := r.do("GET", "/api/bots/"+id, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("删除后应返回 404")
	}
}

func TestHTTPCreateAndStartInOneCall(t *testing.T) {
	r := newRig(t)
	body := map[string]any{"name": "一步到位", "strategy_type": "rotating_grid", "symbol": "ETHUSDC",
		"params": map[string]any{"start_direction": "long", "step_abs": 5, "amount_quote": 60},
		"vault":  map[string]any{"principal": 500}, "start": true}
	rec, m := r.do("POST", "/api/bots", body)
	if rec.Code != http.StatusCreated || m["started"] != true {
		t.Fatalf("应创建并启动: %d %s", rec.Code, rec.Body.String())
	}
	if !r.svc.IsRunning(m["id"].(string)) {
		t.Fatalf("应在运行")
	}
	// 启动失败时仍然创建成功，并带回失败原因
	body["params"] = map[string]any{"start_direction": "long", "step_abs": 5, "amount_quote": 1}
	body["name"] = "金额过小"
	rec, m = r.do("POST", "/api/bots", body)
	if rec.Code != http.StatusCreated || m["start_error"] == nil || m["started"] != nil {
		t.Fatalf("启动失败应带回 start_error: %d %s", rec.Code, rec.Body.String())
	}
}
