package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"

	"central-server/pkg/protocol"
)

// TelemetryRow — один кадр телеметрии в физических величинах.
type TelemetryRow struct {
	TS     int64                             `json:"ts"`
	Seq    int64                             `json:"seq"`
	Values map[string]protocol.PhysicalValue `json:"values"`
	// Derived — вычисляемые величины (VPD); в БД не хранятся.
	Derived map[string]protocol.PhysicalValue `json:"derived,omitempty"`
}

// NewTelemetryRow собирает кадр и вычисляет производные величины.
func NewTelemetryRow(ts, seq int64, values map[string]protocol.PhysicalValue) TelemetryRow {
	return TelemetryRow{TS: ts, Seq: seq, Values: values, Derived: protocol.Derive(values)}
}

var telemetryFieldCols = func() string {
	names := make([]string, len(protocol.Fields))
	for i, f := range protocol.Fields {
		names[i] = f.Name
	}
	return strings.Join(names, ", ")
}()

// InsertTelemetry сохраняет кадр. Повтор того же (uid, seq) игнорируется; inserted == false.
func (s *Store) InsertTelemetry(ctx context.Context, uid string, ts, seq int64, values map[string]protocol.PhysicalValue) (inserted bool, err error) {
	args := []any{uid, ts, seq}
	quality := map[string]protocol.Quality{}
	for _, f := range protocol.Fields {
		pv, ok := values[f.Name]
		if !ok {
			args = append(args, nil)
			continue
		}
		quality[f.Name] = pv.Quality
		switch v := pv.Value.(type) {
		case float64:
			args = append(args, v)
		case bool:
			if v {
				args = append(args, 1.0)
			} else {
				args = append(args, 0.0)
			}
		default:
			args = append(args, nil)
		}
	}
	qjson, err := json.Marshal(quality)
	if err != nil {
		return false, err
	}
	args = append(args, string(qjson))
	res, err := s.db.ExecContext(ctx,
		`INSERT OR IGNORE INTO telemetry (device_uid, ts, seq, `+telemetryFieldCols+`, quality_json)
		 VALUES (`+placeholders(len(args))+`)`, args...)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

func scanTelemetry(sc scanner) (TelemetryRow, error) {
	row := TelemetryRow{Values: map[string]protocol.PhysicalValue{}}
	vals := make([]sql.NullFloat64, len(protocol.Fields))
	var qjson string
	dest := []any{&row.TS, &row.Seq}
	for i := range vals {
		dest = append(dest, &vals[i])
	}
	dest = append(dest, &qjson)
	if err := sc.Scan(dest...); err != nil {
		return row, err
	}
	quality := map[string]protocol.Quality{}
	if err := json.Unmarshal([]byte(qjson), &quality); err != nil {
		return row, err
	}
	for i, f := range protocol.Fields {
		q, ok := quality[f.Name]
		if !ok {
			continue // поля не было в кадре
		}
		pv := protocol.PhysicalValue{Quality: q}
		if q == protocol.QualityValid && vals[i].Valid {
			if f.Kind == protocol.KindBool {
				pv.Value = vals[i].Float64 != 0
			} else {
				pv.Value = vals[i].Float64
			}
		}
		row.Values[f.Name] = pv
	}
	row.Derived = protocol.Derive(row.Values)
	return row, nil
}

// LatestTelemetryAll возвращает последний кадр каждой теплицы: uid → кадр.
// Один запрос вместо запроса на каждую теплицу; использует индекс (device_uid, ts).
func (s *Store) LatestTelemetryAll(ctx context.Context) (map[string]TelemetryRow, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT device_uid, ts, seq, `+telemetryFieldCols+`, quality_json FROM telemetry
		 WHERE id IN (SELECT (SELECT t.id FROM telemetry t WHERE t.device_uid = d.uid ORDER BY t.ts DESC LIMIT 1)
		              FROM devices d)`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]TelemetryRow{}
	for rows.Next() {
		var uid string
		row, err := scanTelemetry(prefixScanner{rows, &uid})
		if err != nil {
			return nil, err
		}
		out[uid] = row
	}
	return out, rows.Err()
}

// prefixScanner читает первую колонку в prefix, остальные отдаёт дальше.
type prefixScanner struct {
	sc     scanner
	prefix any
}

func (p prefixScanner) Scan(dest ...any) error {
	return p.sc.Scan(append([]any{p.prefix}, dest...)...)
}

// LatestTelemetry возвращает последний кадр теплицы или nil.
func (s *Store) LatestTelemetry(ctx context.Context, uid string) (*TelemetryRow, error) {
	row, err := scanTelemetry(s.db.QueryRowContext(ctx,
		`SELECT ts, seq, `+telemetryFieldCols+`, quality_json FROM telemetry
		 WHERE device_uid = ? ORDER BY ts DESC LIMIT 1`, uid))
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &row, nil
}

func (s *Store) CountTelemetry(ctx context.Context, uid string, from, to int64) (int64, error) {
	var n int64
	err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM telemetry WHERE device_uid = ? AND ts >= ? AND ts <= ?`, uid, from, to).Scan(&n)
	return n, err
}

// QueryTelemetry возвращает кадры за период по возрастанию времени.
// stepMS > 0 включает прореживание: из каждого интервала stepMS берётся один настоящий кадр
// (значения не усредняются, quality сохраняется).
func (s *Store) QueryTelemetry(ctx context.Context, uid string, from, to, stepMS int64, limit int) ([]TelemetryRow, error) {
	q := `SELECT ts, seq, ` + telemetryFieldCols + `, quality_json FROM telemetry
	      WHERE device_uid = ? AND ts >= ? AND ts <= ?`
	args := []any{uid, from, to}
	if stepMS > 0 {
		q += ` AND id IN (SELECT MIN(id) FROM telemetry
		                  WHERE device_uid = ? AND ts >= ? AND ts <= ? GROUP BY ts / ?)`
		args = append(args, uid, from, to, stepMS)
	}
	q += ` ORDER BY ts`
	if limit > 0 {
		q += ` LIMIT ?`
		args = append(args, limit)
	}
	rows, err := s.db.QueryContext(ctx, q, args...)
	return collect(rows, err, scanTelemetry)
}

// StreamTelemetry передаёт кадры за период в fn по одному, по возрастанию времени.
// Нужен для экспорта: период может быть большим, в память он не загружается.
func (s *Store) StreamTelemetry(ctx context.Context, uid string, from, to int64, fn func(TelemetryRow) error) error {
	rows, err := s.db.QueryContext(ctx,
		`SELECT ts, seq, `+telemetryFieldCols+`, quality_json FROM telemetry
		 WHERE device_uid = ? AND ts >= ? AND ts <= ? ORDER BY ts`, uid, from, to)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		row, err := scanTelemetry(rows)
		if err != nil {
			return err
		}
		if err := fn(row); err != nil {
			return err
		}
	}
	return rows.Err()
}

// retentionBatch — сколько строк удаляется за одну транзакцию: длинная блокировка записи
// задерживала бы приём телеметрии от теплиц.
const retentionBatch = 5000

// DeleteTelemetryBefore удаляет телеметрию старше beforeMS порциями и возвращает число удалённых строк.
func (s *Store) DeleteTelemetryBefore(ctx context.Context, beforeMS int64) (int64, error) {
	var total int64
	for {
		res, err := s.db.ExecContext(ctx,
			`DELETE FROM telemetry WHERE id IN (SELECT id FROM telemetry WHERE ts < ? LIMIT ?)`, beforeMS, retentionBatch)
		if err != nil {
			return total, err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return total, err
		}
		total += n
		if n < retentionBatch || ctx.Err() != nil {
			return total, ctx.Err()
		}
	}
}

// ---- события ----

type Event struct {
	ID        int64           `json:"id"`
	DeviceUID string          `json:"device_uid"`
	TS        int64           `json:"ts"`
	Seq       int64           `json:"seq"`
	Kind      string          `json:"kind"`
	Data      json.RawMessage `json:"data"`
}

// InsertEvent сохраняет событие. Повтор того же (uid, seq) игнорируется.
func (s *Store) InsertEvent(ctx context.Context, uid string, ts, seq int64, kind string, data json.RawMessage) (bool, error) {
	if len(data) == 0 {
		data = json.RawMessage(`{}`)
	}
	res, err := s.db.ExecContext(ctx,
		`INSERT OR IGNORE INTO events (device_uid, ts, seq, kind, data_json) VALUES (?, ?, ?, ?, ?)`,
		uid, ts, seq, kind, string(data))
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// ListEvents возвращает события за период, новые первыми.
func (s *Store) ListEvents(ctx context.Context, uid string, from, to int64, limit int) ([]Event, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, device_uid, ts, seq, kind, data_json FROM events
		 WHERE device_uid = ? AND ts >= ? AND ts <= ? ORDER BY ts DESC, id DESC LIMIT ?`,
		uid, from, to, limit)
	return collect(rows, err, func(sc scanner) (Event, error) {
		var e Event
		var data string
		err := sc.Scan(&e.ID, &e.DeviceUID, &e.TS, &e.Seq, &e.Kind, &data)
		e.Data = json.RawMessage(data)
		return e, err
	})
}
