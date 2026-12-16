// Package server 提供 REST API 和内嵌 Web 控制台。
//
// 所有路由（除了登录/初始化相关的少数几个）都必须携带有效会话 Cookie 才能访问，
// 由 authGate 中间件统一把关：没有管理账户时强制跳到 /setup.html，
// 有账户但未登录时强制跳到 /login.html，API 请求则直接返回 401。
package server

import (
	"embed"
	"encoding/json"
	"io/fs"
	"net/http"
	"strings"
	"time"

	"gridbot/auth"
)

//go:embed webroot
var webrootEmbed embed.FS

const sessionCookieName = "gridbot_session"

// Server 封装 HTTP 服务
type Server struct {
	authMgr *auth.Manager
	mux     *http.ServeMux
}

// New 创建 Server 并注册所有路由
func New(authMgr *auth.Manager) *Server {
	s := &Server{authMgr: authMgr, mux: http.NewServeMux()}
	s.routes()
	return s
}

// Handler 返回可直接用于 http.ListenAndServe 的 handler，外层套一层认证网关
func (s *Server) Handler() http.Handler { return s.authGate(s.mux) }

// AttachBots 挂载虚拟机器人接口（/api/bots 系列）。它和其他接口一样受 authGate 保护。
// 必须在开始提供服务（Handler 被使用）之前调用。
//
// 机器人处理器负责两组接口：机器人（/api/bots）和交易所账号（/api/accounts）。
// 两组前缀都必须挂上，漏掉任何一个，对应的接口就会 404。
func (s *Server) AttachBots(h http.Handler) {
	for _, p := range []string{"/api/bots", "/api/bots/", "/api/accounts", "/api/accounts/"} {
		s.mux.Handle(p, h)
	}
}

// isPublicPath 判断某个请求路径是否无需登录即可访问：
// 登录页/初始化页本身，以及登录/初始化/登录状态查询这几个认证相关的API。
func isPublicPath(path string) bool {
	if path == "/login.html" || path == "/setup.html" {
		return true
	}
	return strings.HasPrefix(path, "/api/auth/")
}

func isAPIPath(path string) bool {
	return strings.HasPrefix(path, "/api/")
}

func (s *Server) sessionToken(r *http.Request) string {
	c, err := r.Cookie(sessionCookieName)
	if err != nil {
		return ""
	}
	return c.Value
}

// authGate 是认证网关中间件：见文件头注释
func (s *Server) authGate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		if isPublicPath(path) {
			next.ServeHTTP(w, r)
			return
		}

		hasAccount, err := s.authMgr.HasAccount()
		if err != nil {
			writeError(w, http.StatusInternalServerError, "读取账户状态失败: "+err.Error())
			return
		}
		if !hasAccount {
			if isAPIPath(path) {
				writeError(w, http.StatusUnauthorized, "尚未创建管理账户，请先访问 /setup.html 完成初始化")
				return
			}
			http.Redirect(w, r, "/setup.html", http.StatusFound)
			return
		}

		if !s.authMgr.ValidSession(s.sessionToken(r)) {
			if isAPIPath(path) {
				writeError(w, http.StatusUnauthorized, "未登录或会话已过期，请重新登录")
				return
			}
			http.Redirect(w, r, "/login.html", http.StatusFound)
			return
		}

		next.ServeHTTP(w, r)
	})
}

func (s *Server) routes() {
	sub, err := fs.Sub(webrootEmbed, "webroot")
	if err == nil {
		s.mux.Handle("/", http.FileServer(http.FS(sub)))
	}

	// ---- 认证相关（无需登录即可访问） ----
	s.mux.HandleFunc("GET /api/auth/status", s.handleAuthStatus)
	s.mux.HandleFunc("POST /api/auth/setup", s.handleAuthSetup)
	s.mux.HandleFunc("POST /api/auth/login", s.handleAuthLogin)
	s.mux.HandleFunc("POST /api/auth/logout", s.handleAuthLogout)
	s.mux.HandleFunc("POST /api/auth/change-password", s.handleChangePassword)

	// 旧地址 /bots.html 已并入首页，保留一个跳转，避免收藏夹里的老链接失效
	s.mux.HandleFunc("GET /bots.html", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/", http.StatusMovedPermanently)
	})
}

func writeJSON(w http.ResponseWriter, status int, v interface{}) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

// ---- 认证相关 handler ----

func (s *Server) handleAuthStatus(w http.ResponseWriter, r *http.Request) {
	hasAccount, err := s.authMgr.HasAccount()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	loggedIn := hasAccount && s.authMgr.ValidSession(s.sessionToken(r))
	writeJSON(w, http.StatusOK, map[string]bool{"has_account": hasAccount, "logged_in": loggedIn})
}

type authSetupRequest struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

func (s *Server) handleAuthSetup(w http.ResponseWriter, r *http.Request) {
	var req authSetupRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "请求体解析失败: "+err.Error())
		return
	}
	if err := s.authMgr.CreateAccount(req.Username, req.Password); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	token, err := s.authMgr.NewSession()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.setSessionCookie(w, token)
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleAuthLogin(w http.ResponseWriter, r *http.Request) {
	var req authSetupRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "请求体解析失败: "+err.Error())
		return
	}
	ok, err := s.authMgr.VerifyLogin(req.Username, req.Password)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if !ok {
		writeError(w, http.StatusUnauthorized, "用户名或密码错误")
		return
	}
	token, err := s.authMgr.NewSession()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.setSessionCookie(w, token)
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleAuthLogout(w http.ResponseWriter, r *http.Request) {
	s.authMgr.Logout(s.sessionToken(r))
	http.SetCookie(w, &http.Cookie{Name: sessionCookieName, Value: "", Path: "/", MaxAge: -1})
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

type changePasswordRequest struct {
	OldPassword string `json:"old_password"`
	NewPassword string `json:"new_password"`
}

func (s *Server) handleChangePassword(w http.ResponseWriter, r *http.Request) {
	var req changePasswordRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "请求体解析失败: "+err.Error())
		return
	}
	if err := s.authMgr.ChangePassword(req.OldPassword, req.NewPassword); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) setSessionCookie(w http.ResponseWriter, token string) {
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    token,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
		MaxAge:   int((7 * 24 * time.Hour).Seconds()),
	})
}

// ---- 交易所凭证绑定/解绑 handler ----

// maskedCredential 是返回给前端的脱敏视图，绝不回传完整的 api_secret/passphrase
type maskedCredential struct {
	ExchangeType string `json:"exchange_type"`
	APIKeyMasked string `json:"api_key_masked"`
	QuoteAsset   string `json:"quote_asset"`
	Testnet      bool   `json:"testnet"`
	HedgeMode    bool   `json:"hedge_mode"`
	Active       bool   `json:"active"`
}
