package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestAttachBotsMountsRoutesAndPageIsEmbedded(t *testing.T) {
	s := New(nil, nil)
	s.AttachBots(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Path", r.URL.Path)
		w.WriteHeader(http.StatusOK)
	}))
	for _, p := range []string{"/api/bots", "/api/bots/strategies", "/api/bots/bot-1/events"} {
		rec := httptest.NewRecorder()
		s.mux.ServeHTTP(rec, httptest.NewRequest("GET", p, nil))
		if rec.Code != http.StatusOK || rec.Header().Get("X-Path") != p {
			t.Errorf("%s 应转发给机器人处理器: %d %q", p, rec.Code, rec.Header().Get("X-Path"))
		}
	}
	b, err := webrootEmbed.ReadFile("webroot/bots.html")
	if err != nil || !strings.Contains(string(b), "/api/bots/strategies") {
		t.Fatalf("bots.html 应已内嵌: %v", err)
	}
	if idx, _ := webrootEmbed.ReadFile("webroot/index.html"); !strings.Contains(string(idx), "/bots.html") {
		t.Errorf("首页应有指向虚拟机器人页面的链接")
	}
	// 页面和 API 都应受登录保护：没有账户管理器时无法判断，只确认 API 路径判定。
	if !isAPIPath("/api/bots/x") || isPublicPath("/api/bots") {
		t.Errorf("/api/bots 应被视为需要登录的 API 路径")
	}
}
