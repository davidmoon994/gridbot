package store

import (
	"database/sql"
	"errors"
	"time"
)

// TradingAccount 是机器人可以选择的一个真实交易所账号（币安合约或 OKX 的实盘 API）。
// 同一个交易所可以绑定任意多个账号（主账号、子账号……），每个机器人只绑定其中一个。
type TradingAccount struct {
	ID           string    `json:"id"`
	Name         string    `json:"name"`
	ExchangeType string    `json:"exchange_type"` // "binance_futures" | "okx"
	APIKey       string    `json:"-"`
	APISecret    string    `json:"-"`
	Passphrase   string    `json:"-"` // 仅 OKX 需要
	HedgeMode    bool      `json:"hedge_mode"`
	CreatedAt    time.Time `json:"created_at"`
}

// SaveAccount 新增一个账号。ID 已存在时返回错误（不会覆盖别的账号的凭证）。
func (s *Store) SaveAccount(a TradingAccount) error {
	if a.ID == "" || a.Name == "" || a.APIKey == "" || a.APISecret == "" {
		return errors.New("账号的 ID、名称、API Key、API Secret 都不能为空")
	}
	if a.CreatedAt.IsZero() {
		a.CreatedAt = time.Now()
	}
	_, err := s.db.Exec(`INSERT INTO trading_accounts (id, name, exchange_type, api_key, api_secret, passphrase, hedge_mode, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		a.ID, a.Name, a.ExchangeType, a.APIKey, a.APISecret, a.Passphrase, boolToInt(a.HedgeMode), a.CreatedAt)
	return err
}

// GetAccount 按 ID 读取账号（含凭证）；不存在时返回 (nil, nil)。
func (s *Store) GetAccount(id string) (*TradingAccount, error) {
	row := s.db.QueryRow(`SELECT id, name, exchange_type, api_key, api_secret, passphrase, hedge_mode, created_at
		FROM trading_accounts WHERE id = ?`, id)
	a, err := scanAccount(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return a, err
}

// ListAccounts 按创建时间列出所有账号（含凭证，只在服务端内部使用，JSON 序列化时凭证字段会被隐藏）。
func (s *Store) ListAccounts() ([]TradingAccount, error) {
	rows, err := s.db.Query(`SELECT id, name, exchange_type, api_key, api_secret, passphrase, hedge_mode, created_at
		FROM trading_accounts ORDER BY created_at, id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []TradingAccount
	for rows.Next() {
		a, err := scanAccount(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *a)
	}
	return out, rows.Err()
}

// DeleteAccount 删除账号。调用方要先确认没有机器人在用它。
func (s *Store) DeleteAccount(id string) error {
	_, err := s.db.Exec(`DELETE FROM trading_accounts WHERE id = ?`, id)
	return err
}

func scanAccount(sc interface{ Scan(...any) error }) (*TradingAccount, error) {
	var a TradingAccount
	var hedge int
	if err := sc.Scan(&a.ID, &a.Name, &a.ExchangeType, &a.APIKey, &a.APISecret, &a.Passphrase, &hedge, &a.CreatedAt); err != nil {
		return nil, err
	}
	a.HedgeMode = hedge != 0
	return &a, nil
}
