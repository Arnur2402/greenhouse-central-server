// Package telemetry принимает от теплиц телеметрию, состояние каналов и события,
// пишет их в БД и рассылает браузерам.
package telemetry

import (
	"context"
	"fmt"
	"log/slog"
	"sync/atomic"
	"time"

	"central-server/internal/storage"
	"central-server/pkg/protocol"
)

// Publisher рассылает события браузерам (реализует livehub.Hub).
type Publisher interface {
	Publish(deviceUID, typ string, data any)
}

type Service struct {
	store *storage.Store
	log   *slog.Logger
	pub   Publisher

	retention atomic.Int64 // срок хранения телеметрии, суток; 0 — бессрочно
	kick      chan struct{}
}

// New создаёт сервис; retentionDays — срок хранения телеметрии, суток (0 — бессрочно).
func New(store *storage.Store, log *slog.Logger, pub Publisher, retentionDays int) *Service {
	s := &Service{store: store, log: log, pub: pub, kick: make(chan struct{}, 1)}
	s.retention.Store(int64(max(retentionDays, 0)))
	return s
}

func (s *Service) publish(uid, typ string, data any) {
	if s.pub != nil {
		s.pub.Publish(uid, typ, data)
	}
}

// messageTS возвращает время сообщения; если устройство его не указало — время сервера.
func messageTS(env protocol.Envelope) int64 {
	if env.TS > 0 {
		return env.TS
	}
	return storage.NowMS()
}

// HandleTelemetry сохраняет кадр телеметрии в физических величинах.
func (s *Service) HandleTelemetry(ctx context.Context, uid string, env protocol.Envelope) error {
	var p protocol.TelemetryPayload
	if err := env.Decode(&p); err != nil {
		return err
	}
	values := p.Physical()
	if len(values) == 0 {
		return fmt.Errorf("%w: в кадре нет ни одного известного поля", protocol.ErrInvalid)
	}
	ts := messageTS(env)
	inserted, err := s.store.InsertTelemetry(ctx, uid, ts, env.Seq, values)
	if err != nil {
		return err
	}
	if inserted {
		s.publish(uid, "telemetry", storage.NewTelemetryRow(ts, env.Seq, values))
	}
	return nil
}

// Ограничения на строки и данные от устройства: БД не должна раздуваться от одного сообщения.
const (
	maxKindLen  = 64
	maxEventLen = 8 << 10
)

// HandleState сохраняет режим теплицы и состояние каналов requested/confirmed.
func (s *Service) HandleState(ctx context.Context, uid string, env protocol.Envelope) error {
	var p protocol.StatePayload
	if err := env.Decode(&p); err != nil {
		return err
	}
	if !protocol.ValidMode(p.Mode) {
		return fmt.Errorf("%w: неизвестный режим %q", protocol.ErrInvalid, p.Mode)
	}
	channels := map[string]protocol.ChannelState{}
	for id, st := range p.Channels {
		c, ok := protocol.Channel(id)
		if !ok {
			continue // неизвестный канал пропускаем
		}
		if st.Requested < c.Min || st.Requested > c.Max || st.Confirmed < c.Min || st.Confirmed > c.Max {
			s.log.Warn("значение канала вне диапазона, канал пропущен", "uid", uid, "channel", id,
				"requested", st.Requested, "confirmed", st.Confirmed)
			continue
		}
		channels[id] = st
	}
	// режим и все каналы — одной транзакцией
	if err := s.store.SetState(ctx, uid, p.Mode, channels, storage.NowMS()); err != nil {
		return err
	}
	s.publish(uid, "state", map[string]any{"ts": messageTS(env), "mode": p.Mode, "channels": channels})
	return nil
}

// HandleEvent сохраняет событие журнала теплицы.
func (s *Service) HandleEvent(ctx context.Context, uid string, env protocol.Envelope) error {
	var p protocol.EventPayload
	if err := env.Decode(&p); err != nil {
		return err
	}
	if p.Kind == "" || len(p.Kind) > maxKindLen {
		return fmt.Errorf("%w: kind события пустой или длиннее %d байт", protocol.ErrInvalid, maxKindLen)
	}
	if len(p.Data) > maxEventLen {
		return fmt.Errorf("%w: data события больше %d байт", protocol.ErrInvalid, maxEventLen)
	}
	ts := messageTS(env)
	inserted, err := s.store.InsertEvent(ctx, uid, ts, env.Seq, p.Kind, p.Data)
	if err != nil {
		return err
	}
	if inserted {
		data := p.Data
		if len(data) == 0 {
			data = []byte(`{}`)
		}
		s.publish(uid, "event", storage.Event{DeviceUID: uid, TS: ts, Seq: env.Seq, Kind: p.Kind, Data: data})
	}
	return nil
}

// SetRetentionDays задаёт срок хранения телеметрии (0 — хранить бессрочно) и сразу запускает очистку.
func (s *Service) SetRetentionDays(days int) {
	s.retention.Store(int64(max(days, 0)))
	select {
	case s.kick <- struct{}{}:
	default:
	}
}

// RetentionDays — текущий срок хранения телеметрии, суток; 0 — бессрочно.
func (s *Service) RetentionDays() int { return int(s.retention.Load()) }

// RunRetention раз в час (и сразу после смены срока) удаляет телеметрию старше срока хранения.
// Работает до отмены ctx.
func (s *Service) RunRetention(ctx context.Context) {
	t := time.NewTicker(time.Hour)
	defer t.Stop()
	for {
		if days := s.RetentionDays(); days > 0 {
			before := time.Now().AddDate(0, 0, -days).UnixMilli()
			if n, err := s.store.DeleteTelemetryBefore(ctx, before); err != nil {
				if ctx.Err() == nil {
					s.log.Error("retention", "err", err)
				}
			} else if n > 0 {
				s.log.Info("retention: удалена старая телеметрия", "rows", n, "older_than_days", days)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-s.kick:
		}
	}
}
