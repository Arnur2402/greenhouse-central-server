// Package commands — команды пользователей теплицам: проверка, отправка, статус.
//
// Жизненный цикл: SENT → APPLIED | REJECTED | TIMEOUT. Команда офлайн-теплице получает
// PENDING_OFFLINE и после её возвращения — EXPIRED: позже она не доставляется.
package commands

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"central-server/internal/auth"
	"central-server/internal/storage"
	"central-server/pkg/protocol"
)

// Sender отправляет сообщения теплице (реализует devicehub.Hub).
type Sender interface {
	IsConnected(uid string) bool
	Send(ctx context.Context, uid, typ string, payload any) error
}

// Publisher рассылает события браузерам (реализует livehub.Hub).
type Publisher interface {
	Publish(deviceUID, typ string, data any)
}

// ValidationError — команда не прошла проверку сервера (HTTP 400).
type ValidationError struct{ Msg string }

func (e *ValidationError) Error() string { return e.Msg }

// ErrForbidden — роль пользователя не позволяет такую команду (HTTP 403).
var ErrForbidden = errors.New("недостаточно прав для этой команды")

// Request — команда каналу (Channel + Value) или смена режима (Mode).
type Request struct {
	Channel string `json:"channel"`
	Mode    string `json:"mode"`
	Value   *int64 `json:"value"`
}

type Service struct {
	store   *storage.Store
	log     *slog.Logger
	sender  Sender
	pub     Publisher
	timeout time.Duration
}

func New(store *storage.Store, log *slog.Logger, sender Sender, pub Publisher, timeout time.Duration) *Service {
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	return &Service{store: store, log: log, sender: sender, pub: pub, timeout: timeout}
}

func (s *Service) publish(c storage.Command) {
	if s.pub != nil {
		s.pub.Publish(c.DeviceUID, "command_update", c)
	}
}

// validate проверяет команду до отправки. Окончательную проверку делает сама теплица.
func validate(user *storage.User, req Request) (value int64, err error) {
	switch {
	case req.Channel != "" && req.Mode != "":
		return 0, &ValidationError{"укажите либо channel и value, либо mode"}
	case req.Channel != "":
		if req.Value == nil {
			return 0, &ValidationError{"для команды каналу нужен value"}
		}
		if err := protocol.ValidateChannelValue(req.Channel, *req.Value); err != nil {
			return 0, &ValidationError{err.Error()}
		}
		return *req.Value, nil
	case req.Mode != "":
		if !protocol.ValidMode(req.Mode) {
			return 0, &ValidationError{"неизвестный режим " + req.Mode}
		}
		if req.Mode == protocol.ModeAlarm {
			return 0, &ValidationError{"режим ALARM включает только сама теплица"}
		}
		// SERVICE — калибровка и тест оборудования, только ENGINEER;
		// EXPERIMENT запускает преподаватель (шаблон опыта), студенту доступны IDLE, MANUAL, AUTO
		switch {
		case req.Mode == protocol.ModeService && user.Role != auth.RoleEngineer,
			req.Mode == protocol.ModeExperiment && user.Role == auth.RoleStudent:
			return 0, ErrForbidden
		}
		return 0, nil
	}
	return 0, &ValidationError{"укажите channel и value или mode"}
}

// Create проверяет команду, сохраняет её и отправляет теплице, если та на связи.
func (s *Service) Create(ctx context.Context, user *storage.User, uid string, req Request) (*storage.Command, error) {
	value, err := validate(user, req)
	if err != nil {
		return nil, err
	}
	// пределы, которые преподаватель задал для студентов этой теплицы (спецификация, разделы 1, 17, 27)
	if user.Role == auth.RoleStudent && req.Channel != "" {
		limits, err := s.store.ChannelLimits(ctx, uid)
		if err != nil {
			return nil, err
		}
		if l, ok := limits[req.Channel]; ok && (value < l.Min || value > l.Max) {
			return nil, fmt.Errorf("%w: преподаватель разрешил для %s значения %d…%d", ErrForbidden, req.Channel, l.Min, l.Max)
		}
	}
	status := storage.CmdPendingOffline
	if s.sender.IsConnected(uid) {
		status = storage.CmdSent
	}
	cmd, err := s.store.CreateCommand(ctx, uid, user.ID, req.Channel, req.Mode, value, status)
	if err != nil {
		return nil, err
	}
	// SENT публикуется до отправки: ответ теплицы (APPLIED/REJECTED) всегда приходит браузеру позже
	s.publish(*cmd)
	if status == storage.CmdSent {
		err := s.sender.Send(ctx, uid, protocol.TypeCommand, protocol.CommandPayload{
			CommandID: strconv.FormatInt(cmd.ID, 10), Channel: cmd.Channel, Mode: cmd.Mode, Value: value,
		})
		if err != nil {
			s.log.Warn("команда не отправлена", "uid", uid, "id", cmd.ID, "err", err)
			if cmd, err = s.store.UpdateCommand(ctx, cmd.ID, storage.CmdPendingOffline, "теплица недоступна", nil); err != nil {
				return nil, err
			}
			s.publish(*cmd)
		} else if cmd.Channel != "" {
			// requested меняется только после успешной отправки: недоставленное намерение
			// не должно выглядеть как состояние канала
			if err := s.store.SetChannelRequested(ctx, uid, cmd.Channel, value, storage.NowMS()); err != nil {
				return nil, err
			}
			s.publishState(ctx, uid)
		}
	}
	s.log.Info("команда", "uid", uid, "id", cmd.ID, "user", user.Login,
		"channel", cmd.Channel, "mode", cmd.Mode, "value", cmd.Value, "status", cmd.Status)
	return cmd, nil
}

// publishState рассылает текущее состояние каналов (после изменения requested).
func (s *Service) publishState(ctx context.Context, uid string) {
	if s.pub == nil {
		return
	}
	dev, err := s.store.GetDevice(ctx, uid)
	if err != nil {
		return
	}
	states, err := s.store.ChannelStates(ctx, uid)
	if err != nil {
		return
	}
	channels := map[string]protocol.ChannelState{}
	for id, st := range states {
		channels[id] = protocol.ChannelState{Requested: st.Requested, Confirmed: st.Confirmed}
	}
	s.pub.Publish(uid, "state", map[string]any{"ts": storage.NowMS(), "mode": dev.Mode, "channels": channels})
}

// HandleResult обрабатывает command_result от теплицы.
func (s *Service) HandleResult(ctx context.Context, uid string, env protocol.Envelope) error {
	var p protocol.CommandResultPayload
	if err := env.Decode(&p); err != nil {
		return err
	}
	id, err := strconv.ParseInt(p.CommandID, 10, 64)
	if err != nil {
		return fmt.Errorf("%w: command_id %q", protocol.ErrInvalid, p.CommandID)
	}
	var status string
	switch p.Status {
	case protocol.ResultApplied:
		status = storage.CmdApplied
	case protocol.ResultRejected:
		status = storage.CmdRejected
	default:
		return fmt.Errorf("%w: статус результата %q", protocol.ErrInvalid, p.Status)
	}
	cmd, err := s.store.GetCommand(ctx, id)
	if errors.Is(err, storage.ErrNotFound) || (err == nil && cmd.DeviceUID != uid) {
		return fmt.Errorf("%w: команда %d не принадлежит теплице %s", protocol.ErrInvalid, id, uid)
	}
	if err != nil {
		return err
	}
	if cmd.Status != storage.CmdSent && cmd.Status != storage.CmdTimeout {
		return nil // результат уже учтён
	}
	if len(p.Reason) > 500 {
		p.Reason = strings.ToValidUTF8(p.Reason[:500], "")
	}
	if p.ConfirmedValue != nil && cmd.Channel != "" {
		if err := protocol.ValidateChannelValue(cmd.Channel, *p.ConfirmedValue); err != nil {
			p.ConfirmedValue = nil // значение вне диапазона канала не сохраняем как подтверждённое
		}
	}
	updated, err := s.store.UpdateCommand(ctx, id, status, p.Reason, p.ConfirmedValue)
	if err != nil {
		return err
	}
	s.log.Info("результат команды", "uid", uid, "id", id, "status", status, "reason", p.Reason)
	s.publish(*updated)
	return nil
}

// ExpirePending вызывается при подключении теплицы: команды, отданные пока она была офлайн,
// не доставляются — теплица автономна, старые команды опасны.
func (s *Service) ExpirePending(ctx context.Context, uid string) {
	expired, err := s.store.ExpirePendingCommands(ctx, uid)
	if err != nil {
		s.log.Error("истечение команд", "uid", uid, "err", err)
		return
	}
	for _, c := range expired {
		s.publish(c)
	}
}

// Run переводит оставшиеся без ответа команды в TIMEOUT. Работает до отмены ctx.
func (s *Service) Run(ctx context.Context) {
	interval := min(s.timeout/4, time.Second)
	interval = max(interval, 20*time.Millisecond)
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			timed, err := s.store.TimeoutSentCommands(ctx, storage.NowMS()-s.timeout.Milliseconds())
			if err != nil {
				if ctx.Err() == nil {
					s.log.Error("таймаут команд", "err", err)
				}
				continue
			}
			for _, c := range timed {
				s.log.Warn("теплица не ответила на команду", "uid", c.DeviceUID, "id", c.ID)
				s.publish(c)
			}
		}
	}
}
