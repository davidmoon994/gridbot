package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestAttachBotsMountsRoutesAndPageIsEmbedded(t *testing.T) {
	s := New(nil)
	s.AttachBots(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Path", r.URL.Path)
		w.WriteHeader(http.StatusOK)
	}))
	// 机器人处理器负责的所有接口前缀都必须被转发（漏掉任何一个，页面上对应功能就会 404）
	for _, c := range []struct{ method, path string }{
		{"GET", "/api/bots"}, {"POST", "/api/bots"}, {"GET", "/api/bots/strategies"}, {"GET", "/api/bots/bot-1/events"},
		{"GET", "/api/bots/account-rules"}, {"DELETE", "/api/bots/bot-1"},
		{"GET", "/api/accounts"}, {"POST", "/api/accounts"}, {"DELETE", "/api/accounts/acc-1"},
	} {
		rec := httptest.NewRecorder()
		s.mux.ServeHTTP(rec, httptest.NewRequest(c.method, c.path, nil))
		if rec.Code != http.StatusOK || rec.Header().Get("X-Path") != c.path {
			t.Errorf("%s %s 应转发给机器人处理器: %d %q", c.method, c.path, rec.Code, rec.Header().Get("X-Path"))
		}
	}
	// 首页就是机器人页面，并且已经内嵌
	b, err := webrootEmbed.ReadFile("webroot/index.html")
	if err != nil || !strings.Contains(string(b), "/api/bots/strategies") || !strings.Contains(string(b), "/api/accounts") {
		t.Fatalf("首页应是机器人页面并已内嵌: %v", err)
	}
	// 旧的移动网格页（实盘/测试网）已经下线：页面里不应再有它的入口和接口
	for _, gone := range []string{"/api/grids", "/api/exchanges", "测试网"} {
		if strings.Contains(string(b), gone) {
			t.Errorf("首页不应再包含旧页面的内容 %q", gone)
		}
	}
	if _, err := webrootEmbed.ReadFile("webroot/bots.html"); err == nil {
		t.Errorf("bots.html 已并入首页，不应再单独存在")
	}
	// 旧地址自动跳转到首页
	rec := httptest.NewRecorder()
	s.mux.ServeHTTP(rec, httptest.NewRequest("GET", "/bots.html", nil))
	if rec.Code != http.StatusMovedPermanently || rec.Header().Get("Location") != "/" {
		t.Errorf("/bots.html 应永久跳转到首页: %d %q", rec.Code, rec.Header().Get("Location"))
	}
	// 旧接口都已删除
	for _, p := range []string{"/api/grids", "/api/exchanges", "/api/status", "/api/ticker/ETHUSDC"} {
		rec := httptest.NewRecorder()
		s.mux.ServeHTTP(rec, httptest.NewRequest("GET", p, nil))
		if rec.Code == http.StatusOK && !strings.Contains(rec.Body.String(), "<") {
			t.Errorf("旧接口 %s 应已删除", p)
		}
	}
	// 页面和 API 都应受登录保护
	if !isAPIPath("/api/bots/x") || isPublicPath("/api/bots") || isPublicPath("/api/accounts") {
		t.Errorf("/api/bots 和 /api/accounts 应被视为需要登录的 API 路径")
	}
}
