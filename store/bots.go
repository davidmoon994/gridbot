package store

import (
	"database/sql"
	"errors"
	"time"
)

// BotRecord 是 bots 表的一行。
type BotRecord struct {
	ID            string    `json:"id"`
	Name          string    `json:"name"`
	StrategyType  string    `json:"strategy_type"`
	Symbol        string    `json:"symbol"`
	SpecJSON      string    `json:"spec_json"`
	StrategyState string    `json:"-"`
	VaultState    string    `json:"-"`
	Enabled       bool      `json:"enabled"`
	CreatedAt     time.Time `json:"created_at"`
	UpdatedAt     time.Time `json:"updated_at"`
}

// SaveBot 新增或更新机器人的静态配置（不动状态列）。
func (s *Store) SaveBot(r BotRecord) error {
	now := time.Now()
	if r.CreatedAt.IsZero() {
		r.CreatedAt = now
	}
	_, err := s.db.Exec(`
		INSERT INTO bots (id, name, strategy_type, symbol, spec_json, enabled, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET name=excluded.name, strategy_type=excluded.strategy_type,
			symbol=excluded.symbol, spec_json=excluded.spec_json, enabled=excluded.enabled, updated_at=excluded.updated_at`,
		r.ID, r.Name, r.StrategyType, r.Symbol, r.SpecJSON, boolToInt(r.Enabled), r.CreatedAt, now)
	return err
}

// SaveBotState 保存策略状态和虚拟账户状态（重启恢复用）。
func (s *Store) SaveBotState(id, strategyState, vaultState string) error {
	_, err := s.db.Exec(`UPDATE bots SET strategy_state=?, vault_state=?, updated_at=? WHERE id=?`,
		strategyState, vaultState, time.Now(), id)
	return err
}

// SetBotEnabled 标记机器人是否应在进程重启后自动恢复运行。
func (s *Store) SetBotEnabled(id string, enabled bool) error {
	_, err := s.db.Exec(`UPDATE bots SET enabled=?, updated_at=? WHERE id=?`, boolToInt(enabled), time.Now(), id)
	return err
}

func scanBot(sc interface{ Scan(...any) error }) (*BotRecord, error) {
	var r BotRecord
	var en int
	if err := sc.Scan(&r.ID, &r.Name, &r.StrategyType, &r.Symbol, &r.SpecJSON, &r.StrategyState, &r.VaultState, &en, &r.CreatedAt, &r.UpdatedAt); err != nil {
		return nil, err
	}
	r.Enabled = en != 0
	return &r, nil
}

const botCols = `id, name, strategy_type, symbol, spec_json, strategy_state, vault_state, enabled, created_at, updated_at`

// GetBot 读取一个机器人；不存在时返回 (nil, nil)。
func (s *Store) GetBot(id string) (*BotRecord, error) {
	r, err := scanBot(s.db.QueryRow(`SELECT `+botCols+` FROM bots WHERE id=?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return r, err
}

// ListBots 按创建时间返回全部机器人。
func (s *Store) ListBots() ([]BotRecord, error) {
	rows, err := s.db.Query(`SELECT ` + botCols + ` FROM bots ORDER BY created_at, id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []BotRecord
	for rows.Next() {
		r, err := scanBot(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *r)
	}
	return out, rows.Err()
}

// DeleteBot 删除机器人及其全部事件和净值记录。
func (s *Store) DeleteBot(id string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, q := range []string{`DELETE FROM bot_events WHERE bot_id=?`, `DELETE FROM bot_equity WHERE bot_id=?`, `DELETE FROM bots WHERE id=?`} {
		if _, err := tx.Exec(q, id); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// LogBotEvent 记录一条机器人事件。
func (s *Store) LogBotEvent(id, eventType, message string, t time.Time) error {
	_, err := s.db.Exec(`INSERT INTO bot_events (bot_id, event_type, message, created_at) VALUES (?, ?, ?, ?)`, id, eventType, message, t)
	return err
}

// BotEvent 是一条事件记录。
type BotEvent struct {
	ID        int64     `json:"id"`
	Type      string    `json:"type"`
	Message   string    `json:"message"`
	CreatedAt time.Time `json:"created_at"`
}

// RecentBotEvents 返回最近的事件（新的在前）。
func (s *Store) RecentBotEvents(id string, limit int) ([]BotEvent, error) {
	if limit <= 0 || limit > 1000 {
		limit = 100
	}
	rows, err := s.db.Query(`SELECT id, event_type, message, created_at FROM bot_events WHERE bot_id=? ORDER BY id DESC LIMIT ?`, id, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []BotEvent
	for rows.Next() {
		var e BotEvent
		if err := rows.Scan(&e.ID, &e.Type, &e.Message, &e.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// EquityPoint 是一次净值采样。
type EquityPoint struct {
	Time           time.Time `json:"t"`
	Equity         float64   `json:"equity"`
	CapacityEquity float64   `json:"capacity_equity"`
	Unrealized     float64   `json:"unrealized"`
	UsedMargin     float64   `json:"used_margin"`
	RealizedNet    float64   `json:"realized_net"`
	Fees           float64   `json:"fees"`
	Funding        float64   `json:"funding"`
	Banked         float64   `json:"banked"`
	Trips          int       `json:"trips"`
}

// RecordBotEquity 追加一次净值采样。
func (s *Store) RecordBotEquity(id string, p EquityPoint) error {
	_, err := s.db.Exec(`INSERT INTO bot_equity (bot_id, created_at, equity, capacity_equity, unrealized, used_margin, realized_net, fees, funding, banked, trips)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		id, p.Time, p.Equity, p.CapacityEquity, p.Unrealized, p.UsedMargin, p.RealizedNet, p.Fees, p.Funding, p.Banked, p.Trips)
	return err
}

// BotEquity 返回最近 limit 个采样点（按时间升序，便于直接画曲线和算最大回撤）。
func (s *Store) BotEquity(id string, limit int) ([]EquityPoint, error) {
	if limit <= 0 || limit > 20000 {
		limit = 2000
	}
	rows, err := s.db.Query(`SELECT created_at, equity, capacity_equity, unrealized, used_margin, realized_net, fees, funding, banked, trips
		FROM (SELECT * FROM bot_equity WHERE bot_id=? ORDER BY id DESC LIMIT ?) ORDER BY id ASC`, id, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []EquityPoint
	for rows.Next() {
		var p EquityPoint
		if err := rows.Scan(&p.Time, &p.Equity, &p.CapacityEquity, &p.Unrealized, &p.UsedMargin, &p.RealizedNet, &p.Fees, &p.Funding, &p.Banked, &p.Trips); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}
