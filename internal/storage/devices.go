package storage

import (
	"context"

	"central-server/pkg/protocol"
)

const (
	StatusOnline  = "ONLINE"
	StatusOffline = "OFFLINE"
)

type Device struct {
	UID             string `json:"uid"`
	Name            string `json:"name"`
	SWVersion       string `json:"sw_version"`
	FWVersion       string `json:"fw_version"`
	ProtocolVersion int    `json:"protocol_version"`
	Status          string `json:"status"`
	LastSeenMS      int64  `json:"last_seen"`
	LastSeq         int64  `json:"last_seq"`
	Mode            string `json:"mode"`
	CreatedAt       int64  `json:"created_at"`
}

const deviceCols = `uid, name, sw_version, fw_version, protocol_version, status, last_seen_ms, last_seq, mode, created_at`

func scanDevice(sc scanner) (Device, error) {
	var d Device
	err := sc.Scan(&d.UID, &d.Name, &d.SWVersion, &d.FWVersion, &d.ProtocolVersion,
		&d.Status, &d.LastSeenMS, &d.LastSeq, &d.Mode, &d.CreatedAt)
	return d, err
}

func (s *Store) CreateDevice(ctx context.Context, uid, name, tokenHash string) (*Device, error) {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO devices (uid, name, token_hash, created_at) VALUES (?, ?, ?, ?)`,
		uid, name, tokenHash, NowMS())
	if isConstraint(err) {
		return nil, ErrConflict
	}
	if err != nil {
		return nil, err
	}
	return s.GetDevice(ctx, uid)
}

func (s *Store) GetDevice(ctx context.Context, uid string) (*Device, error) {
	d, err := scanDevice(s.db.QueryRowContext(ctx, `SELECT `+deviceCols+` FROM devices WHERE uid = ?`, uid))
	if err != nil {
		return nil, notFound(err)
	}
	return &d, nil
}

func (s *Store) DeviceByTokenHash(ctx context.Context, hash string) (*Device, error) {
	d, err := scanDevice(s.db.QueryRowContext(ctx, `SELECT `+deviceCols+` FROM devices WHERE token_hash = ?`, hash))
	if err != nil {
		return nil, notFound(err)
	}
	return &d, nil
}

func (s *Store) ListDevices(ctx context.Context) ([]Device, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+deviceCols+` FROM devices ORDER BY uid`)
	return collect(rows, err, scanDevice)
}

func (s *Store) RenameDevice(ctx context.Context, uid, name string) error {
	return affected(s.db.ExecContext(ctx, `UPDATE devices SET name = ? WHERE uid = ?`, name, uid))
}

func (s *Store) SetDeviceToken(ctx context.Context, uid, tokenHash string) error {
	return affected(s.db.ExecContext(ctx, `UPDATE devices SET token_hash = ? WHERE uid = ?`, tokenHash, uid))
}

func (s *Store) UpdateDeviceHello(ctx context.Context, uid, sw, fw string, protocolVersion int) error {
	return affected(s.db.ExecContext(ctx,
		`UPDATE devices SET sw_version = ?, fw_version = ?, protocol_version = ? WHERE uid = ?`,
		sw, fw, protocolVersion, uid))
}

func (s *Store) TouchDevice(ctx context.Context, uid string, nowMS int64) error {
	return affected(s.db.ExecContext(ctx, `UPDATE devices SET last_seen_ms = ? WHERE uid = ?`, nowMS, uid))
}

func (s *Store) SetDeviceStatus(ctx context.Context, uid, status string) error {
	return affected(s.db.ExecContext(ctx, `UPDATE devices SET status = ? WHERE uid = ?`, status, uid))
}

func (s *Store) SetDeviceMode(ctx context.Context, uid, mode string) error {
	return affected(s.db.ExecContext(ctx, `UPDATE devices SET mode = ? WHERE uid = ?`, mode, uid))
}

// MarkSeen одной записью сохраняет последний обработанный seq и время активности устройства.
func (s *Store) MarkSeen(ctx context.Context, uid string, seq, seenMS int64) error {
	return affected(s.db.ExecContext(ctx,
		`UPDATE devices SET last_seq = ?, last_seen_ms = ? WHERE uid = ?`, seq, seenMS, uid))
}

// SetDeviceOnline меняет статус и время активности одной записью.
func (s *Store) SetDeviceOnline(ctx context.Context, uid string, online bool, seenMS int64) error {
	status := StatusOffline
	if online {
		status = StatusOnline
	}
	return affected(s.db.ExecContext(ctx,
		`UPDATE devices SET status = ?, last_seen_ms = MAX(last_seen_ms, ?) WHERE uid = ?`, status, seenMS, uid))
}

// ---- состояние каналов ----

type ChannelState struct {
	Requested int64 `json:"requested"`
	Confirmed int64 `json:"confirmed"`
	UpdatedAt int64 `json:"updated_at"`
}

// SetChannelState записывает оба значения (сообщение state от теплицы).
func (s *Store) SetChannelState(ctx context.Context, uid, channel string, requested, confirmed, nowMS int64) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO channel_state (device_uid, channel, requested, confirmed, updated_at) VALUES (?, ?, ?, ?, ?)
		 ON CONFLICT (device_uid, channel) DO UPDATE SET
		   requested = excluded.requested, confirmed = excluded.confirmed, updated_at = excluded.updated_at`,
		uid, channel, requested, confirmed, nowMS)
	return err
}

// SetState одной транзакцией записывает режим теплицы и состояние её каналов (сообщение state).
func (s *Store) SetState(ctx context.Context, uid, mode string, channels map[string]protocol.ChannelState, nowMS int64) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := affected(tx.ExecContext(ctx, `UPDATE devices SET mode = ? WHERE uid = ?`, mode, uid)); err != nil {
		return err
	}
	for ch, st := range channels {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO channel_state (device_uid, channel, requested, confirmed, updated_at) VALUES (?, ?, ?, ?, ?)
			 ON CONFLICT (device_uid, channel) DO UPDATE SET
			   requested = excluded.requested, confirmed = excluded.confirmed, updated_at = excluded.updated_at`,
			uid, ch, st.Requested, st.Confirmed, nowMS); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// SetChannelRequested записывает только запрошенное значение (команда отправлена теплице).
func (s *Store) SetChannelRequested(ctx context.Context, uid, channel string, requested, nowMS int64) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO channel_state (device_uid, channel, requested, confirmed, updated_at) VALUES (?, ?, ?, 0, ?)
		 ON CONFLICT (device_uid, channel) DO UPDATE SET
		   requested = excluded.requested, updated_at = excluded.updated_at`,
		uid, channel, requested, nowMS)
	return err
}

func (s *Store) ChannelStates(ctx context.Context, uid string) (map[string]ChannelState, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT channel, requested, confirmed, updated_at FROM channel_state WHERE device_uid = ?`, uid)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]ChannelState{}
	for rows.Next() {
		var ch string
		var st ChannelState
		if err := rows.Scan(&ch, &st.Requested, &st.Confirmed, &st.UpdatedAt); err != nil {
			return nil, err
		}
		out[ch] = st
	}
	return out, rows.Err()
}
