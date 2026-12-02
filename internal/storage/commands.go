package storage

import (
	"context"
	"database/sql"
	"encoding/json"
)

// Статусы команды.
const (
	CmdSent           = "SENT"            // отправлена теплице, ответа ещё нет
	CmdApplied        = "APPLIED"         // теплица применила
	CmdRejected       = "REJECTED"        // теплица отклонила
	CmdPendingOffline = "PENDING_OFFLINE" // теплица была офлайн, команда не отправлена
	CmdExpired        = "EXPIRED"         // теплица вернулась, но старую команду не доставляем
	CmdTimeout        = "TIMEOUT"         // теплица не ответила вовремя
)

type Command struct {
	ID             int64  `json:"id"`
	DeviceUID      string `json:"device_uid"`
	UserID         *int64 `json:"user_id"`
	Channel        string `json:"channel,omitempty"`
	Mode           string `json:"mode,omitempty"`
	Value          int64  `json:"value"`
	Status         string `json:"status"`
	Reason         string `json:"reason,omitempty"`
	ConfirmedValue *int64 `json:"confirmed_value"`
	CreatedAt      int64  `json:"created_at"`
	UpdatedAt      int64  `json:"updated_at"`
}

const commandCols = `id, device_uid, user_id, channel, mode, value, status, reason, confirmed_value, created_at, updated_at`

func scanCommand(sc scanner) (Command, error) {
	var c Command
	var userID, confirmed sql.NullInt64
	err := sc.Scan(&c.ID, &c.DeviceUID, &userID, &c.Channel, &c.Mode, &c.Value,
		&c.Status, &c.Reason, &confirmed, &c.CreatedAt, &c.UpdatedAt)
	if userID.Valid {
		c.UserID = &userID.Int64
	}
	if confirmed.Valid {
		c.ConfirmedValue = &confirmed.Int64
	}
	return c, err
}

func (s *Store) CreateCommand(ctx context.Context, uid string, userID int64, channel, mode string, value int64, status string) (*Command, error) {
	now := NowMS()
	res, err := s.db.ExecContext(ctx,
		`INSERT INTO commands (device_uid, user_id, channel, mode, value, status, created_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?)`, uid, userID, channel, mode, value, status, now, now)
	if err != nil {
		return nil, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return nil, err
	}
	return s.GetCommand(ctx, id)
}

func (s *Store) GetCommand(ctx context.Context, id int64) (*Command, error) {
	c, err := scanCommand(s.db.QueryRowContext(ctx, `SELECT `+commandCols+` FROM commands WHERE id = ?`, id))
	if err != nil {
		return nil, notFound(err)
	}
	return &c, nil
}

// UpdateCommand меняет статус команды и возвращает её новое состояние.
func (s *Store) UpdateCommand(ctx context.Context, id int64, status, reason string, confirmed *int64) (*Command, error) {
	err := affected(s.db.ExecContext(ctx,
		`UPDATE commands SET status = ?, reason = ?, confirmed_value = ?, updated_at = ? WHERE id = ?`,
		status, reason, confirmed, NowMS(), id))
	if err != nil {
		return nil, err
	}
	return s.GetCommand(ctx, id)
}

// ListCommands возвращает последние команды теплицы, новые первыми.
func (s *Store) ListCommands(ctx context.Context, uid string, limit int) ([]Command, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+commandCols+` FROM commands WHERE device_uid = ? ORDER BY id DESC LIMIT ?`, uid, limit)
	return collect(rows, err, scanCommand)
}

// ExpirePendingCommands переводит PENDING_OFFLINE-команды теплицы в EXPIRED.
func (s *Store) ExpirePendingCommands(ctx context.Context, uid string) ([]Command, error) {
	rows, err := s.db.QueryContext(ctx,
		`UPDATE commands SET status = ?, reason = ?, updated_at = ?
		 WHERE device_uid = ? AND status = ? RETURNING `+commandCols,
		CmdExpired, "теплица была офлайн; устаревшая команда не доставляется", NowMS(), uid, CmdPendingOffline)
	return collect(rows, err, scanCommand)
}

// TimeoutSentCommands переводит в TIMEOUT команды, отправленные раньше beforeMS и оставшиеся без ответа.
func (s *Store) TimeoutSentCommands(ctx context.Context, beforeMS int64) ([]Command, error) {
	rows, err := s.db.QueryContext(ctx,
		`UPDATE commands SET status = ?, reason = ?, updated_at = ?
		 WHERE status = ? AND created_at < ? RETURNING `+commandCols,
		CmdTimeout, "теплица не ответила вовремя", NowMS(), CmdSent, beforeMS)
	return collect(rows, err, scanCommand)
}

// ---- журнал действий ----

type AuditEntry struct {
	ID      int64           `json:"id"`
	TS      int64           `json:"ts"`
	UserID  *int64          `json:"user_id"`
	Login   string          `json:"login,omitempty"`
	Action  string          `json:"action"`
	Details json.RawMessage `json:"details"`
}

// AddAudit записывает действие пользователя. userID == 0 — действие системы.
func (s *Store) AddAudit(ctx context.Context, userID int64, action string, details any) error {
	b, err := json.Marshal(details)
	if err != nil {
		return err
	}
	var uid any
	if userID != 0 {
		uid = userID
	}
	_, err = s.db.ExecContext(ctx,
		`INSERT INTO audit (ts, user_id, action, details_json) VALUES (?, ?, ?, ?)`, NowMS(), uid, action, string(b))
	return err
}

// ListAudit возвращает журнал действий, новые первыми.
func (s *Store) ListAudit(ctx context.Context, limit int) ([]AuditEntry, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT a.id, a.ts, a.user_id, COALESCE(u.login, ''), a.action, a.details_json
		 FROM audit a LEFT JOIN users u ON u.id = a.user_id ORDER BY a.id DESC LIMIT ?`, limit)
	return collect(rows, err, func(sc scanner) (AuditEntry, error) {
		var e AuditEntry
		var userID sql.NullInt64
		var details string
		err := sc.Scan(&e.ID, &e.TS, &userID, &e.Login, &e.Action, &details)
		if userID.Valid {
			e.UserID = &userID.Int64
		}
		e.Details = json.RawMessage(details)
		return e, err
	})
}

// ListCommandsBetween возвращает команды теплицы, созданные за период, новые первыми.
func (s *Store) ListCommandsBetween(ctx context.Context, uid string, from, to int64, limit int) ([]Command, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+commandCols+` FROM commands WHERE device_uid = ? AND created_at >= ? AND created_at <= ?
		 ORDER BY created_at DESC, id DESC LIMIT ?`, uid, from, to, limit)
	return collect(rows, err, scanCommand)
}
