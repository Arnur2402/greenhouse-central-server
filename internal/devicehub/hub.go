// Package devicehub держит WebSocket-подключения теплиц: авторизация по токену,
// hello, ping/pong, seq/ack, статус ONLINE/OFFLINE и отправка команд.
package devicehub

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/coder/websocket"

	"central-server/internal/auth"
	"central-server/internal/storage"
	"central-server/pkg/protocol"
)

// ErrOffline — у теплицы нет открытого соединения.
var ErrOffline = errors.New("теплица не подключена")

// Publisher рассылает события браузерам (реализует livehub.Hub).
type Publisher interface {
	Publish(deviceUID, typ string, data any)
}

// Hooks — обработчики, которые подключает internal/app. Любой может быть nil.
type Hooks struct {
	// Message обрабатывает сообщение с seq (telemetry, state, alarm, event, command_result).
	// Обработка должна быть идемпотентной. Ошибка protocol.ErrInvalid означает «подтвердить и отбросить»,
	// любая другая — «не подтверждать, устройство пришлёт ещё раз».
	Message func(ctx context.Context, uid string, env protocol.Envelope) error
	// Connected вызывается после hello.
	Connected func(ctx context.Context, uid string)
	// Online / Offline вызываются при смене статуса.
	Online  func(ctx context.Context, uid string)
	Offline func(ctx context.Context, uid string)
}

type Hub struct {
	store   *storage.Store
	log     *slog.Logger
	pub     Publisher
	timeout time.Duration
	hooks   Hooks

	mu       sync.Mutex
	sessions map[string]*session
	online   map[string]bool
	wg       sync.WaitGroup
}

type session struct {
	uid     string
	conn    *websocket.Conn
	wmu     sync.Mutex
	lastSeq int64
}

func (s *session) send(ctx context.Context, typ string, payload any) error {
	env, err := protocol.NewEnvelope(typ, 0, storage.NowMS(), payload)
	if err != nil {
		return err
	}
	return s.sendEnvelope(ctx, env)
}

func (s *session) sendEnvelope(ctx context.Context, env protocol.Envelope) error {
	b, err := json.Marshal(env)
	if err != nil {
		return err
	}
	s.wmu.Lock()
	defer s.wmu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	return s.conn.Write(ctx, websocket.MessageText, b)
}

// New создаёт хаб. timeout — тишина от устройства, после которой оно считается OFFLINE.
func New(store *storage.Store, log *slog.Logger, pub Publisher, timeout time.Duration, hooks Hooks) *Hub {
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	return &Hub{
		store: store, log: log, pub: pub, timeout: timeout, hooks: hooks,
		sessions: map[string]*session{}, online: map[string]bool{},
	}
}

// ServeHTTP — endpoint GET /ws/device.
func (h *Hub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	token := auth.BearerToken(r)
	if token == "" {
		http.Error(w, `{"error":"требуется токен устройства"}`, http.StatusUnauthorized)
		return
	}
	dev, err := h.store.DeviceByTokenHash(r.Context(), auth.HashDeviceToken(token))
	if errors.Is(err, storage.ErrNotFound) {
		http.Error(w, `{"error":"неизвестный токен устройства"}`, http.StatusUnauthorized)
		return
	}
	if err != nil {
		h.log.Error("device auth", "err", err)
		http.Error(w, `{"error":"внутренняя ошибка сервера"}`, http.StatusInternalServerError)
		return
	}
	conn, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	conn.SetReadLimit(1 << 20)
	s := &session{uid: dev.UID, conn: conn, lastSeq: dev.LastSeq}

	h.wg.Add(1)
	defer h.wg.Done()
	h.mu.Lock()
	old := h.sessions[s.uid]
	h.sessions[s.uid] = s
	h.mu.Unlock()
	if old != nil {
		old.conn.CloseNow() // новое подключение той же теплицы заменяет старое
	}
	defer func() {
		h.mu.Lock()
		if h.sessions[s.uid] == s {
			delete(h.sessions, s.uid)
		}
		h.mu.Unlock()
		conn.CloseNow()
	}()

	h.log.Info("теплица подключилась", "uid", s.uid, "remote", r.RemoteAddr)
	err = h.readLoop(r.Context(), s)
	h.log.Info("теплица отключилась", "uid", s.uid, "reason", err)
}

func (h *Hub) readLoop(ctx context.Context, s *session) error {
	for {
		// соединение, молчащее дольше таймаута, закрывает watchdog; здесь — страховка
		rctx, cancel := context.WithTimeout(ctx, 2*h.timeout+5*time.Second)
		_, data, err := s.conn.Read(rctx)
		cancel()
		if err != nil {
			return err
		}
		var env protocol.Envelope
		if err := json.Unmarshal(data, &env); err != nil {
			h.log.Warn("некорректный кадр от теплицы", "uid", s.uid, "err", err)
			continue
		}
		if err := h.touch(ctx, s.uid); err != nil {
			return err
		}
		if err := h.handle(ctx, s, env); err != nil {
			return err
		}
	}
}

func (h *Hub) handle(ctx context.Context, s *session, env protocol.Envelope) error {
	switch env.Type {
	case protocol.TypeHello:
		var p protocol.HelloPayload
		if err := env.Decode(&p); err != nil {
			h.log.Warn("некорректный hello", "uid", s.uid, "err", err)
			return nil
		}
		if p.UID != "" && p.UID != s.uid {
			h.log.Warn("uid в hello не совпадает с токеном", "token_uid", s.uid, "hello_uid", p.UID)
		}
		if err := h.store.UpdateDeviceHello(ctx, s.uid, p.SWVersion, p.FWVersion, p.ProtocolVersion); err != nil {
			return err
		}
		if h.hooks.Connected != nil {
			h.hooks.Connected(ctx, s.uid)
		}
		// сообщаем устройству, что уже сохранено: оно не будет досылать лишнее
		return s.send(ctx, protocol.TypeAck, protocol.AckPayload{UpToSeq: s.lastSeq})

	case protocol.TypePing:
		return s.send(ctx, protocol.TypePong, nil)

	case protocol.TypePong:
		return nil
	}

	if !protocol.Durable(env.Type) || env.Seq <= 0 {
		h.log.Warn("сообщение отброшено", "uid", s.uid, "type", env.Type, "seq", env.Seq)
		return nil
	}
	if h.hooks.Message == nil {
		return nil
	}
	if env.Seq > s.lastSeq { // иначе это повтор уже сохранённого сообщения — только подтверждаем
		err := h.hooks.Message(ctx, s.uid, env)
		if errors.Is(err, protocol.ErrInvalid) {
			h.log.Warn("некорректное сообщение отброшено", "uid", s.uid, "type", env.Type, "seq", env.Seq, "err", err)
		} else if err != nil {
			return err // без ack: устройство пришлёт сообщение снова после переподключения
		}
		if err := h.store.SetLastSeq(ctx, s.uid, env.Seq); err != nil {
			return err
		}
		s.lastSeq = env.Seq
	}
	return s.send(ctx, protocol.TypeAck, protocol.AckPayload{UpToSeq: s.lastSeq})
}

// touch отмечает активность устройства и при необходимости переводит его в ONLINE.
func (h *Hub) touch(ctx context.Context, uid string) error {
	now := storage.NowMS()
	if err := h.store.TouchDevice(ctx, uid, now); err != nil {
		return err
	}
	h.mu.Lock()
	was := h.online[uid]
	h.online[uid] = true
	h.mu.Unlock()
	if was {
		return nil
	}
	if err := h.store.SetDeviceStatus(ctx, uid, storage.StatusOnline); err != nil {
		return err
	}
	h.log.Info("теплица ONLINE", "uid", uid)
	if h.hooks.Online != nil {
		h.hooks.Online(ctx, uid)
	}
	h.publishStatus(uid, storage.StatusOnline, now)
	return nil
}

func (h *Hub) publishStatus(uid, status string, lastSeen int64) {
	if h.pub != nil {
		h.pub.Publish(uid, "device_status", map[string]any{"status": status, "last_seen": lastSeen})
	}
}

// Run — watchdog: переводит молчащие устройства в OFFLINE. Работает до отмены ctx.
func (h *Hub) Run(ctx context.Context) {
	interval := h.timeout / 4
	if interval > time.Second {
		interval = time.Second
	}
	if interval < 20*time.Millisecond {
		interval = 20 * time.Millisecond
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			h.checkStale(ctx)
		}
	}
}

func (h *Hub) checkStale(ctx context.Context) {
	uids, err := h.store.StaleOnlineDevices(ctx, storage.NowMS()-h.timeout.Milliseconds())
	if err != nil {
		if ctx.Err() == nil {
			h.log.Error("watchdog", "err", err)
		}
		return
	}
	for _, uid := range uids {
		if err := h.store.SetDeviceStatus(ctx, uid, storage.StatusOffline); err != nil {
			h.log.Error("watchdog", "uid", uid, "err", err)
			continue
		}
		h.mu.Lock()
		h.online[uid] = false
		h.mu.Unlock()
		h.Disconnect(uid) // молчащее соединение бесполезно
		h.log.Warn("теплица OFFLINE", "uid", uid, "timeout", h.timeout)
		if h.hooks.Offline != nil {
			h.hooks.Offline(ctx, uid)
		}
		dev, err := h.store.GetDevice(ctx, uid)
		if err == nil {
			h.publishStatus(uid, storage.StatusOffline, dev.LastSeenMS)
		}
	}
}

// IsConnected сообщает, есть ли у теплицы открытое соединение со статусом ONLINE.
func (h *Hub) IsConnected(uid string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.sessions[uid] != nil && h.online[uid]
}

// Send отправляет теплице сообщение сервера (command). ErrOffline — соединения нет.
func (h *Hub) Send(ctx context.Context, uid, typ string, payload any) error {
	h.mu.Lock()
	s := h.sessions[uid]
	h.mu.Unlock()
	if s == nil {
		return ErrOffline
	}
	return s.send(ctx, typ, payload)
}

// Disconnect закрывает соединение теплицы, если оно есть.
func (h *Hub) Disconnect(uid string) {
	h.mu.Lock()
	s := h.sessions[uid]
	h.mu.Unlock()
	if s != nil {
		s.conn.CloseNow()
	}
}

// Close закрывает все соединения и ждёт завершения обработчиков.
func (h *Hub) Close() {
	h.mu.Lock()
	for _, s := range h.sessions {
		s.conn.CloseNow()
	}
	h.mu.Unlock()
	done := make(chan struct{})
	go func() { h.wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
	}
}
