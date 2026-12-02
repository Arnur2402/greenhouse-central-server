package storage

import (
	"context"
	"database/sql"
)

// Alarm — авария теплицы.
//
// Жизненный цикл (спецификация, раздел 20): открыта → причина устранена (ClearedAt, сообщает теплица)
// и подтверждена пользователем (AckedAt) → закрыта (ClosedAt). Авария, которая требует подтверждения,
// закрывается только когда есть и то и другое; остальные закрываются, как только причина устранена.
type Alarm struct {
	ID         int64  `json:"id"`
	DeviceUID  string `json:"device_uid"`
	Code       string `json:"code"`
	Severity   string `json:"severity"`
	Message    string `json:"message"`
	OpenedAt   int64  `json:"opened_at"`
	ClearedAt  *int64 `json:"cleared_at"`
	AckedAt    *int64 `json:"acked_at"`
	AckedBy    *int64 `json:"acked_by"`
	ClosedAt   *int64 `json:"closed_at"`
	RequireAck bool   `json:"requires_ack"`
}

const alarmCols = `id, device_uid, code, severity, message, opened_at, cleared_at, acked_at, acked_by, closed_at`

func scanAlarm(sc scanner) (Alarm, error) {
	var a Alarm
	var clearedAt, ackedAt, ackedBy, closedAt sql.NullInt64
	err := sc.Scan(&a.ID, &a.DeviceUID, &a.Code, &a.Severity, &a.Message, &a.OpenedAt, &clearedAt, &ackedAt, &ackedBy, &closedAt)
	a.ClearedAt = nullable(clearedAt)
	a.AckedAt = nullable(ackedAt)
	a.AckedBy = nullable(ackedBy)
	a.ClosedAt = nullable(closedAt)
	a.RequireAck = AlarmRequiresAck(a.Code, a.Severity)
	return a, err
}

func nullable(v sql.NullInt64) *int64 {
	if !v.Valid {
		return nil
	}
	return &v.Int64
}

// AlarmRequiresAck — авария не снимается сама после устранения причины, нужно подтверждение пользователя.
// Спецификация, раздел 20: протечка, повторяющиеся brownout, критическая ошибка конфигурации,
// систематический watchdog-reset. Правило: любая CRITICAL-авария и протечка любой важности.
func AlarmRequiresAck(code, severity string) bool {
	return severity == "CRITICAL" || code == "LEAK"
}

// OpenAlarm открывает аварию, если у теплицы нет незакрытой аварии с этим кодом.
// Если такая есть (в том числе с устранённой, но не подтверждённой причиной), причина снова активна:
// cleared_at сбрасывается. changed == false — ничего не изменилось.
func (s *Store) OpenAlarm(ctx context.Context, uid, code, severity, message string, nowMS int64) (alarm *Alarm, changed bool, err error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, false, err
	}
	defer tx.Rollback()
	a, err := scanAlarm(tx.QueryRowContext(ctx,
		`SELECT `+alarmCols+` FROM alarms WHERE device_uid = ? AND code = ? AND closed_at IS NULL LIMIT 1`, uid, code))
	switch {
	case err == nil && a.ClearedAt == nil:
		return &a, false, tx.Commit()
	case err == nil:
		a, err = scanAlarm(tx.QueryRowContext(ctx,
			`UPDATE alarms SET cleared_at = NULL WHERE id = ? RETURNING `+alarmCols, a.ID))
	case err == sql.ErrNoRows:
		a, err = scanAlarm(tx.QueryRowContext(ctx,
			`INSERT INTO alarms (device_uid, code, severity, message, opened_at) VALUES (?, ?, ?, ?, ?)
			 RETURNING `+alarmCols, uid, code, severity, message, nowMS))
	}
	if err != nil {
		return nil, false, err
	}
	return &a, true, tx.Commit()
}

// ClearAlarms отмечает, что причина аварий теплицы с этим кодом устранена. Авария закрывается сразу,
// если подтверждение не требуется или уже получено; иначе остаётся открытой до подтверждения.
func (s *Store) ClearAlarms(ctx context.Context, uid, code string, nowMS int64) ([]Alarm, error) {
	rows, err := s.db.QueryContext(ctx,
		`UPDATE alarms SET cleared_at = COALESCE(cleared_at, ?),
		   closed_at = CASE WHEN acked_at IS NOT NULL OR NOT (severity = 'CRITICAL' OR code = 'LEAK') THEN ? END
		 WHERE device_uid = ? AND code = ? AND closed_at IS NULL
		 RETURNING `+alarmCols, nowMS, nowMS, uid, code)
	return collect(rows, err, scanAlarm)
}

func (s *Store) GetAlarm(ctx context.Context, id int64) (*Alarm, error) {
	a, err := scanAlarm(s.db.QueryRowContext(ctx, `SELECT `+alarmCols+` FROM alarms WHERE id = ?`, id))
	if err != nil {
		return nil, notFound(err)
	}
	return &a, nil
}

// AckAlarm отмечает аварию подтверждённой. Если причина уже устранена — авария закрывается.
// Повторное подтверждение ничего не меняет. changed == false — авария уже была подтверждена.
func (s *Store) AckAlarm(ctx context.Context, id, userID, nowMS int64) (alarm *Alarm, changed bool, err error) {
	res, err := s.db.ExecContext(ctx,
		`UPDATE alarms SET acked_at = ?, acked_by = ?,
		   closed_at = CASE WHEN cleared_at IS NOT NULL THEN COALESCE(closed_at, ?) ELSE closed_at END
		 WHERE id = ? AND acked_at IS NULL`, nowMS, userID, nowMS, id)
	if err != nil {
		return nil, false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return nil, false, err
	}
	a, err := s.GetAlarm(ctx, id)
	return a, n > 0, err
}

// AlarmFilter: ActiveOnly — только незакрытые; UIDs != nil — только эти теплицы.
type AlarmFilter struct {
	ActiveOnly bool
	UIDs       []string
	From, To   int64 // по opened_at; To == 0 — без ограничения
	Limit      int
}

// ListAlarms возвращает аварии, новые первыми.
func (s *Store) ListAlarms(ctx context.Context, f AlarmFilter) ([]Alarm, error) {
	if f.UIDs != nil && len(f.UIDs) == 0 {
		return []Alarm{}, nil
	}
	q := `SELECT ` + alarmCols + ` FROM alarms WHERE 1 = 1`
	var args []any
	if f.ActiveOnly {
		q += ` AND closed_at IS NULL`
	}
	if f.UIDs != nil {
		q += ` AND device_uid IN (` + placeholders(len(f.UIDs)) + `)`
		for _, u := range f.UIDs {
			args = append(args, u)
		}
	}
	if f.To > 0 {
		q += ` AND opened_at <= ? AND (closed_at IS NULL OR closed_at >= ?)`
		args = append(args, f.To, f.From)
	}
	q += ` ORDER BY opened_at DESC, id DESC`
	if f.Limit > 0 {
		q += ` LIMIT ?`
		args = append(args, f.Limit)
	}
	rows, err := s.db.QueryContext(ctx, q, args...)
	return collect(rows, err, scanAlarm)
}
