package bots

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"gridbot/exchange"
	"gridbot/store"
)

// 机器人可以选择的交易所。每个交易所可以绑定任意多个账号。
var supportedExchanges = map[string]string{
	"binance_futures": "币安合约",
	"okx":             "OKX 合约",
}

// AccountView 是给控制台看的账号信息，不含任何凭证。
type AccountView struct {
	ID           string    `json:"id"`
	Name         string    `json:"name"`
	ExchangeType string    `json:"exchange_type"`
	ExchangeName string    `json:"exchange_name"`
	KeyHint      string    `json:"key_hint"` // API Key 只显示首尾几位，方便辨认
	BotCount     int       `json:"bot_count"`
	CreatedAt    time.Time `json:"created_at"`
}

// AccountOverview 是账号级只读总览。各部分错误独立返回，避免余额接口短暂失败时隐藏持仓/挂单。
type AccountOverview struct {
	AccountID string              `json:"account_id"`
	Balances  []exchange.Balance  `json:"balances"`
	Positions []exchange.Position `json:"positions"`
	Orders    []exchange.Order    `json:"orders"`
	Errors    map[string]string   `json:"errors,omitempty"`
	UpdatedAt time.Time           `json:"updated_at"`
}

func (s *Service) GetAccountOverview(ctx context.Context, id string) (*AccountOverview, error) {
	ex, acct, err := s.accountExchange(id)
	if err != nil {
		return nil, err
	}
	if acct.ExchangeType != "binance_futures" && acct.ExchangeType != "okx" {
		return nil, fmt.Errorf("暂不支持读取该类型账号的 U 本位总览")
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	out := &AccountOverview{AccountID: id, Balances: []exchange.Balance{}, Positions: []exchange.Position{}, Orders: []exchange.Order{}, Errors: map[string]string{}, UpdatedAt: s.now()}
	if rows, e := ex.GetBalances(ctx); e != nil {
		out.Errors["balances"] = e.Error()
	} else {
		out.Balances = rows
	}
	if rows, e := ex.GetPositions(ctx, ""); e != nil {
		out.Errors["positions"] = e.Error()
	} else {
		out.Positions = rows
	}
	if rows, e := ex.GetOpenOrders(ctx, ""); e != nil {
		out.Errors["orders"] = e.Error()
	} else {
		out.Orders = rows
	}
	if len(out.Errors) == 0 {
		out.Errors = nil
	}
	return out, nil
}

func keyHint(k string) string {
	if len(k) <= 8 {
		return "****"
	}
	return k[:4] + "…" + k[len(k)-4:]
}

// BindRequest 是绑定账号时用户填的内容。
type BindRequest struct {
	Name         string `json:"name"`
	ExchangeType string `json:"exchange_type"`
	APIKey       string `json:"api_key"`
	APISecret    string `json:"api_secret"`
	Passphrase   string `json:"passphrase"` // 仅 OKX
}

// accountExchange 按账号 ID 现场构造交易所适配器。账号被删除后返回说明原因的错误。
func (s *Service) accountExchange(id string) (exchange.Exchange, *store.TradingAccount, error) {
	a, err := s.d.Store.GetAccount(id)
	if err != nil {
		return nil, nil, err
	}
	if a == nil {
		return nil, nil, errors.New("运行账号不存在（可能已被解绑），请重新选择账号")
	}
	if s.d.BuildAccount == nil {
		return nil, nil, errors.New("尚未配置真实账号通道")
	}
	ex, err := s.d.BuildAccount(*a)
	if err != nil {
		return nil, nil, err
	}
	return ex, a, nil
}

// BindAccount 校验并保存一个真实账号：能连通、API 权限够、账号确实是双向持仓才会保存。
// 这样问题在绑定时就暴露，而不是等到机器人启动才发现。
func (s *Service) BindAccount(ctx context.Context, req BindRequest) (*AccountView, error) {
	req.Name = strings.TrimSpace(req.Name)
	req.APIKey, req.APISecret = strings.TrimSpace(req.APIKey), strings.TrimSpace(req.APISecret)
	req.Passphrase = strings.TrimSpace(req.Passphrase)
	if _, ok := supportedExchanges[req.ExchangeType]; !ok {
		return nil, fmt.Errorf("不支持的交易所 %q（支持 binance_futures / okx）", req.ExchangeType)
	}
	if req.Name == "" || utf8.RuneCountInString(req.Name) > 40 {
		return nil, errors.New("账号名称不能为空，且不超过 40 个字")
	}
	if req.APIKey == "" || req.APISecret == "" {
		return nil, errors.New("API Key 和 API Secret 都要填")
	}
	if req.ExchangeType == "okx" && req.Passphrase == "" {
		return nil, errors.New("OKX 账号还需要填 API 的 Passphrase")
	}
	existing, err := s.d.Store.ListAccounts()
	if err != nil {
		return nil, err
	}
	for _, e := range existing {
		if e.Name == req.Name {
			return nil, fmt.Errorf("已经有一个叫「%s」的账号，请换个名称，方便在机器人里区分", req.Name)
		}
	}
	acct := store.TradingAccount{
		ID: fmt.Sprintf("acc-%d", s.now().UnixMilli()), Name: req.Name, ExchangeType: req.ExchangeType,
		APIKey: req.APIKey, APISecret: req.APISecret, Passphrase: req.Passphrase, HedgeMode: true, CreatedAt: s.now(),
	}
	if s.d.BuildAccount == nil {
		return nil, errors.New("尚未配置真实账号通道")
	}
	ex, err := s.d.BuildAccount(acct)
	if err != nil {
		return nil, err
	}
	vctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	if _, err := ex.GetBalances(vctx); err != nil {
		return nil, fmt.Errorf("API 校验失败（请检查 Key/Secret/Passphrase 是否正确、是否开通了合约交易权限、服务器 IP 是否在 API 白名单内）: %w", err)
	}
	if err := checkHedgeMode(vctx, ex); err != nil {
		return nil, err
	}
	if err := s.d.Store.SaveAccount(acct); err != nil {
		return nil, err
	}
	return &AccountView{ID: acct.ID, Name: acct.Name, ExchangeType: acct.ExchangeType, ExchangeName: supportedExchanges[acct.ExchangeType],
		KeyHint: keyHint(acct.APIKey), CreatedAt: acct.CreatedAt}, nil
}

// botsUsingAccount 返回正在使用某个账号的机器人名称。
func (s *Service) botsUsingAccount() (map[string][]string, error) {
	recs, err := s.d.Store.ListBots()
	if err != nil {
		return nil, err
	}
	out := map[string][]string{}
	for i := range recs {
		if sp, err := s.loadSpec(&recs[i]); err == nil && sp.AccountID != "" {
			out[sp.AccountID] = append(out[sp.AccountID], recs[i].Name)
		}
	}
	return out, nil
}

// ListAccounts 列出所有已绑定账号（不含凭证）。
func (s *Service) ListAccounts() ([]AccountView, error) {
	accts, err := s.d.Store.ListAccounts()
	if err != nil {
		return nil, err
	}
	used, err := s.botsUsingAccount()
	if err != nil {
		return nil, err
	}
	out := make([]AccountView, 0, len(accts))
	for _, a := range accts {
		out = append(out, AccountView{ID: a.ID, Name: a.Name, ExchangeType: a.ExchangeType, ExchangeName: supportedExchanges[a.ExchangeType],
			KeyHint: keyHint(a.APIKey), BotCount: len(used[a.ID]), CreatedAt: a.CreatedAt})
	}
	return out, nil
}

// DeleteAccount 解绑账号。还有机器人在用它时拒绝，避免机器人变成“找不到账号”的孤儿
// （尤其是交易所里还留着它的持仓和止盈单时）。
func (s *Service) DeleteAccount(id string) error {
	used, err := s.botsUsingAccount()
	if err != nil {
		return err
	}
	if names := used[id]; len(names) > 0 {
		return fmt.Errorf("还有 %d 个机器人在使用这个账号（%s），请先删除它们再解绑", len(names), strings.Join(names, "、"))
	}
	return s.d.Store.DeleteAccount(id)
}

func (s *Service) registerAccountRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/accounts/{id}/overview", func(w http.ResponseWriter, r *http.Request) {
		view, err := s.GetAccountOverview(r.Context(), r.PathValue("id"))
		if err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, view)
	})
	mux.HandleFunc("GET /api/accounts", func(w http.ResponseWriter, r *http.Request) {
		list, err := s.ListAccounts()
		if err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, list)
	})
	mux.HandleFunc("POST /api/accounts", func(w http.ResponseWriter, r *http.Request) {
		var req BindRequest
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&req); err != nil {
			writeErr(w, http.StatusBadRequest, "请求格式错误: "+err.Error())
			return
		}
		v, err := s.BindAccount(r.Context(), req)
		if err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, v)
	})
	mux.HandleFunc("DELETE /api/accounts/{id}", func(w http.ResponseWriter, r *http.Request) {
		if err := s.DeleteAccount(r.PathValue("id")); err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	})
}

// exchangeName 返回账号所在交易所的显示名；没有账号时是默认交易所。
func (s *Service) exchangeName(accountID string) string {
	if accountID == "" {
		return supportedExchanges[defaultExchange]
	}
	if a, _ := s.d.Store.GetAccount(accountID); a != nil {
		return supportedExchanges[a.ExchangeType]
	}
	return ""
}
