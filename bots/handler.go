package bots

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
)

type apiError struct {
	Error string `json:"error"`
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, msg string) { writeJSON(w, code, apiError{Error: msg}) }

func readJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	if err := json.NewDecoder(r.Body).Decode(v); err != nil {
		writeErr(w, http.StatusBadRequest, "请求格式错误: "+err.Error())
		return false
	}
	return true
}

func intQuery(r *http.Request, key string, def int) int {
	if v, err := strconv.Atoi(r.URL.Query().Get(key)); err == nil && v > 0 {
		return v
	}
	return def
}

// Handler 返回 /api/bots 系列接口的处理器。鉴权由外层的 authGate 统一负责。
func (s *Service) Handler() http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("GET /api/bots/strategies", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, Catalog())
	})

	mux.HandleFunc("GET /api/bots/account-rules", func(w http.ResponseWriter, r *http.Request) {
		sym := strings.ToUpper(strings.TrimSpace(r.URL.Query().Get("symbol")))
		if sym == "" {
			writeErr(w, http.StatusBadRequest, "缺少 symbol")
			return
		}
		accountID := r.URL.Query().Get("account_id") // 空 = 控制台当前生效账号；否则读这个已绑定账号的费率
		if accountID == "" && s.d.AccountRules == nil {
			writeJSON(w, http.StatusOK, map[string]any{"available": false, "error": "未配置可读取账户规则的币安账户"})
			return
		}
		rules, err := s.rulesFor(r.Context(), accountID, sym)
		if err != nil {
			writeJSON(w, http.StatusOK, map[string]any{"available": false, "error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"available": true, "maker_fee": rules.MakerFee, "taker_fee": rules.TakerFee,
			"maint_margin_rate": rules.MaintMarginRate, "max_leverage": rules.MaxLeverage})
	})

	s.registerAccountRoutes(mux) // 账号管理：绑定 / 列表 / 解绑

	mux.HandleFunc("GET /api/bots/compare", func(w http.ResponseWriter, r *http.Request) {
		var ids []string
		for _, id := range strings.Split(r.URL.Query().Get("ids"), ",") {
			if id = strings.TrimSpace(id); id != "" {
				ids = append(ids, id)
			}
		}
		items, err := s.Compare(ids)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, items)
	})

	mux.HandleFunc("GET /api/bots", func(w http.ResponseWriter, r *http.Request) {
		l, err := s.List()
		if err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, l)
	})

	mux.HandleFunc("POST /api/bots", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Spec
			Start bool `json:"start"`
		}
		if !readJSON(w, r, &req) {
			return
		}
		id, err := s.Create(req.Spec)
		if err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		resp := map[string]any{"id": id}
		if req.Start {
			if err := s.Start(id); err != nil {
				resp["start_error"] = err.Error()
			} else {
				resp["started"] = true
			}
		}
		writeJSON(w, http.StatusCreated, resp)
	})

	mux.HandleFunc("GET /api/bots/{id}", func(w http.ResponseWriter, r *http.Request) {
		d, err := s.Get(r.Context(), r.PathValue("id"))
		if err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		if d == nil {
			writeErr(w, http.StatusNotFound, "机器人不存在")
			return
		}
		writeJSON(w, http.StatusOK, d)
	})

	mux.HandleFunc("POST /api/bots/{id}/start", func(w http.ResponseWriter, r *http.Request) {
		if err := s.Start(r.PathValue("id")); err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	})

	mux.HandleFunc("POST /api/bots/{id}/stop", func(w http.ResponseWriter, r *http.Request) {
		if err := s.Stop(r.PathValue("id")); err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	})

	mux.HandleFunc("POST /api/bots/{id}/resume", func(w http.ResponseWriter, r *http.Request) {
		if err := s.Resume(r.PathValue("id")); err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	})

	mux.HandleFunc("DELETE /api/bots/{id}", func(w http.ResponseWriter, r *http.Request) {
		del := s.Delete
		if r.URL.Query().Get("force") == "1" {
			del = s.DeleteForce
		}
		if err := del(r.PathValue("id")); err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	})

	mux.HandleFunc("GET /api/bots/{id}/events", func(w http.ResponseWriter, r *http.Request) {
		ev, err := s.Events(r.PathValue("id"), intQuery(r, "limit", 100))
		if err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, ev)
	})

	mux.HandleFunc("GET /api/bots/{id}/equity", func(w http.ResponseWriter, r *http.Request) {
		pts, err := s.Equity(r.PathValue("id"), intQuery(r, "limit", 1000))
		if err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, pts)
	})

	mux.HandleFunc("POST /api/bots/{id}/vault/adjust", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Delta float64 `json:"delta"`
		}
		if !readJSON(w, r, &req) {
			return
		}
		if req.Delta == 0 {
			writeErr(w, http.StatusBadRequest, "delta 不能为 0")
			return
		}
		if err := s.AdjustVault(r.PathValue("id"), req.Delta); err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	})

	return mux
}
