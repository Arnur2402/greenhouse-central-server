// Package alarms ведёт аварии: открытие, подтверждение пользователем, закрытие.
package alarms

import (
	"context"
	"fmt"
	"log/slog"
	"strings"

	"central-server/internal/storage"
	"central-server/pkg/protocol"
)

const maxMessageLen = 500

// Publisher рассылает события браузерам (реализует livehub.Hub).
type Publisher interface {
	Publish(deviceUID, typ string, data any)
}

type Service struct {
	store *storage.Store
	log   *slog.Logger
	pub   Publisher
}

func New(store *storage.Store, log *slog.Logger, pub Publisher) *Service {
	return &Service{store: store, log: log, pub: pub}
}

func (s *Service) publish(a storage.Alarm) {
	if s.pub != nil {
		s.pub.Publish(a.DeviceUID, "alarm", a)
	}
}

// HandleDevice обрабатывает сообщение alarm от теплицы: active=true открывает аварию, false — закрывает.
func (s *Service) HandleDevice(ctx context.Context, uid string, env protocol.Envelope) error {
	var p protocol.AlarmPayload
	if err := env.Decode(&p); err != nil {
		return err
	}
	if !protocol.ValidAlarmCode(p.Code) || p.Code == protocol.AlarmDeviceOffline {
		return fmt.Errorf("%w: код аварии %q", protocol.ErrInvalid, p.Code)
	}
	ts := env.TS
	if ts <= 0 {
		ts = storage.NowMS()
	}
	if !p.Active {
		return s.clear(ctx, uid, p.Code, ts)
	}
	if len(p.Message) > maxMessageLen {
		p.Message = strings.ToValidUTF8(p.Message[:maxMessageLen], "") // не раздуваем БД
	}
	if !protocol.ValidSeverity(p.Severity) {
		return fmt.Errorf("%w: severity %q", protocol.ErrInvalid, p.Severity)
	}
	return s.open(ctx, uid, p.Code, p.Severity, p.Message, ts)
}

func (s *Service) open(ctx context.Context, uid, code, severity, message string, ts int64) error {
	a, changed, err := s.store.OpenAlarm(ctx, uid, code, severity, message, ts)
	if err != nil {
		return err
	}
	if changed {
		s.log.Warn("авария активна", "uid", uid, "code", code, "severity", severity, "message", message)
		s.publish(*a)
	}
	return nil
}

// clear отмечает, что причина устранена. Авария, требующая подтверждения, остаётся открытой до него.
func (s *Service) clear(ctx context.Context, uid, code string, ts int64) error {
	list, err := s.store.ClearAlarms(ctx, uid, code, ts)
	if err != nil {
		return err
	}
	for _, a := range list {
		if a.ClosedAt != nil {
			s.log.Info("авария закрыта", "uid", uid, "code", code)
		} else {
			s.log.Info("причина аварии устранена, ждём подтверждения пользователя", "uid", uid, "code", code)
		}
		s.publish(a)
	}
	return nil
}

// DeviceOffline открывает серверную аварию DEVICE_OFFLINE.
func (s *Service) DeviceOffline(ctx context.Context, uid string) {
	err := s.open(ctx, uid, protocol.AlarmDeviceOffline, protocol.SeverityWarning,
		"нет связи с теплицей", storage.NowMS())
	if err != nil {
		s.log.Error("DEVICE_OFFLINE", "uid", uid, "err", err)
	}
}

// DeviceOnline снимает аварию DEVICE_OFFLINE (предупреждение — закрывается само, факт остаётся в журнале).
func (s *Service) DeviceOnline(ctx context.Context, uid string) {
	if err := s.clear(ctx, uid, protocol.AlarmDeviceOffline, storage.NowMS()); err != nil {
		s.log.Error("DEVICE_OFFLINE", "uid", uid, "err", err)
	}
}

// Ack отмечает аварию подтверждённой пользователем; устранённая авария при этом закрывается.
// changed == false — авария уже была подтверждена раньше.
func (s *Service) Ack(ctx context.Context, id, userID int64) (alarm *storage.Alarm, changed bool, err error) {
	a, changed, err := s.store.AckAlarm(ctx, id, userID, storage.NowMS())
	if err != nil {
		return nil, false, err
	}
	if changed {
		s.publish(*a)
	}
	return a, changed, nil
}
