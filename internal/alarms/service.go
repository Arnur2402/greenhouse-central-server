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
		return s.close(ctx, uid, p.Code, ts)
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
	a, opened, err := s.store.OpenAlarm(ctx, uid, code, severity, message, ts)
	if err != nil {
		return err
	}
	if opened {
		s.log.Warn("авария открыта", "uid", uid, "code", code, "severity", severity, "message", message)
		s.publish(*a)
	}
	return nil
}

func (s *Service) close(ctx context.Context, uid, code string, ts int64) error {
	closed, err := s.store.CloseAlarms(ctx, uid, code, ts)
	if err != nil {
		return err
	}
	for _, a := range closed {
		s.log.Info("авария закрыта", "uid", uid, "code", code)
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

// DeviceOnline закрывает аварию DEVICE_OFFLINE.
func (s *Service) DeviceOnline(ctx context.Context, uid string) {
	if err := s.close(ctx, uid, protocol.AlarmDeviceOffline, storage.NowMS()); err != nil {
		s.log.Error("DEVICE_OFFLINE", "uid", uid, "err", err)
	}
}

// Ack отмечает аварию подтверждённой пользователем.
func (s *Service) Ack(ctx context.Context, id, userID int64) (*storage.Alarm, error) {
	a, err := s.store.AckAlarm(ctx, id, userID, storage.NowMS())
	if err != nil {
		return nil, err
	}
	s.publish(*a)
	return a, nil
}
