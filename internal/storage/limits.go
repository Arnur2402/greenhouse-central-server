package storage

import (
	"context"
	"database/sql"
	"strconv"
)

// Limit — допустимый диапазон команды каналу для студента.
type Limit struct {
	Min int64 `json:"min"`
	Max int64 `json:"max"`
}

// ChannelLimits возвращает заданные преподавателем пределы теплицы: канал → диапазон.
// Канала нет в ответе — пределов нет (действует полный диапазон канала).
func (s *Store) ChannelLimits(ctx context.Context, uid string) (map[string]Limit, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT channel, min_value, max_value FROM channel_limits WHERE device_uid = ?`, uid)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]Limit{}
	for rows.Next() {
		var ch string
		var l Limit
		if err := rows.Scan(&ch, &l.Min, &l.Max); err != nil {
			return nil, err
		}
		out[ch] = l
	}
	return out, rows.Err()
}

// SetChannelLimits заменяет пределы теплицы одной транзакцией: limits[канал] == nil снимает предел.
func (s *Store) SetChannelLimits(ctx context.Context, uid string, limits map[string]*Limit, userID, nowMS int64) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for ch, l := range limits {
		if l == nil {
			_, err = tx.ExecContext(ctx, `DELETE FROM channel_limits WHERE device_uid = ? AND channel = ?`, uid, ch)
		} else {
			_, err = tx.ExecContext(ctx,
				`INSERT INTO channel_limits (device_uid, channel, min_value, max_value, updated_at, updated_by)
				 VALUES (?, ?, ?, ?, ?, ?)
				 ON CONFLICT (device_uid, channel) DO UPDATE SET min_value = excluded.min_value,
				   max_value = excluded.max_value, updated_at = excluded.updated_at, updated_by = excluded.updated_by`,
				uid, ch, l.Min, l.Max, nowMS, userID)
		}
		if isConstraint(err) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
	}
	return tx.Commit()
}

// ---- настройки ----

// SettingRetentionDays — срок хранения телеметрии, суток.
const SettingRetentionDays = "retention_days"

// IntSetting возвращает целочисленную настройку; ok == false — не задана.
func (s *Store) IntSetting(ctx context.Context, key string) (v int64, ok bool, err error) {
	var raw string
	err = s.db.QueryRowContext(ctx, `SELECT value FROM settings WHERE key = ?`, key).Scan(&raw)
	if err == sql.ErrNoRows {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	v, err = strconv.ParseInt(raw, 10, 64)
	return v, err == nil, err
}

func (s *Store) SetIntSetting(ctx context.Context, key string, v int64) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO settings (key, value, updated_at) VALUES (?, ?, ?)
		 ON CONFLICT (key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at`,
		key, strconv.FormatInt(v, 10), NowMS())
	return err
}
