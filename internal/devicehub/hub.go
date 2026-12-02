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
	"sync/atomic"
	"time"

	"github.com/coder/websocket"

	"central-server/internal/auth"
	"central-server/internal/storage"
	"central-server/pkg/protocol"
)

// ErrOffline — у теплицы нет открытого соединения.
var ErrOffline = errors.New("теплица не подключена")

const (
	readLimit      = 256 << 10            // максимальный размер кадра от теплицы
	persistEvery   = 5 * time.Second      // как часто сохранять last_seen, если приходят только ping
	maxClockSkew   = 5 * time.Minute      // время устройства из будущего дальше этого — не доверяем
	minDeviceTS    = int64(1577836800000) // 2020-01-01: более раннее время — сбитые часы устройства
	replaceTimeout = 5 * time.Second      // ожидание завершения старого соединения той же теплицы
	writeTimeout   = 5 * time.Second
)

// Publisher рассылает события браузерам (реализует livehub.Hub).
type Publisher interface {
	Publish(deviceUID, typ string, data any)
}

// Hooks — обработчики, которые подключает internal/app. Любой может быть nil.
type Hooks struct {
	// Message обрабатывает сообщение с seq (telemetry, state, alarm, event, command_result).
	// Ошибка protocol.ErrInvalid означает «подтвердить и отбросить»,
	// любая другая — «не подтверждать, устройство пришлёт ещё раз».
	Message func(ctx context.Context, uid string, env protocol.Envelope) error
	// Ready вызывается, когда после подключения теплица сообщила текущее состояние (первый state).
	// Спецификация, раздел 16: до повторного чтения режима и safety-статуса новые команды не разрешаются.
	Ready func(ctx context.Context, uid string)
	// Online / Offline вызываются при смене статуса.
	Online  func(ctx context.Context, uid string)
	Offline func(ctx context.Context, uid string)
}

// device — состояние теплицы в памяти. Источник правды для статуса и seq во время работы;
// в БД сохраняется при каждом изменении.
type device struct {
	uid       string
	online    atomic.Bool
	lastSeen  atomic.Int64 // Unix мс, последнее сообщение
	persisted atomic.Int64 // last_seen, который уже записан в БД

	msgMu   sync.Mutex // сообщения одной теплицы обрабатываются строго по очереди
	lastSeq int64      // под msgMu

	statusMu sync.Mutex // переходы ONLINE ↔ OFFLINE (запись в БД + хуки) не перемешиваются
}

type Hub struct {
	store   *storage.Store
	log     *slog.Logger
	pub     Publisher
	timeout time.Duration
	hooks   Hooks

	mu       sync.Mutex
	devices  map[string]*device
	sessions map[string]*session
	wg       sync.WaitGroup
}

type session struct {
	uid  string
	conn *websocket.Conn
	wmu  sync.Mutex
	done chan struct{} // закрывается, когда обработчик соединения завершился
	// ready — теплица после подключения прислала state: команды разрешены
	ready atomic.Bool
}

func (s *session) send(ctx context.Context, typ string, payload any) error {
	env, err := protocol.NewEnvelope(typ, 0, storage.NowMS(), payload)
	if err != nil {
		return err
	}
	b, err := json.Marshal(env)
	if err != nil {
		return err
	}
	s.wmu.Lock()
	defer s.wmu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, writeTimeout)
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
		devices: map[string]*device{}, sessions: map[string]*session{},
	}
}

// Load загружает состояние теплиц из БД. Теплицам, которые были ONLINE до перезапуска сервера,
// даётся один таймаут на переподключение: простой сервера — не вина теплицы.
func (h *Hub) Load(ctx context.Context) error {
	list, err := h.store.ListDevices(ctx)
	if err != nil {
		return err
	}
	now := storage.NowMS()
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, d := range list {
		if h.devices[d.UID] != nil {
			continue // теплица уже успела подключиться — её состояние актуальнее
		}
		dev := &device{uid: d.UID, lastSeq: d.LastSeq}
		dev.online.Store(d.Status == storage.StatusOnline)
		dev.lastSeen.Store(d.LastSeenMS)
		dev.persisted.Store(d.LastSeenMS)
		if dev.online.Load() {
			dev.lastSeen.Store(now)
		}
		h.devices[d.UID] = dev
	}
	return nil
}

// device возвращает состояние теплицы, создавая его по записи из БД.
func (h *Hub) device(d *storage.Device) *device {
	h.mu.Lock()
	defer h.mu.Unlock()
	dev := h.devices[d.UID]
	if dev == nil {
		dev = &device{uid: d.UID, lastSeq: d.LastSeq}
		dev.online.Store(d.Status == storage.StatusOnline)
		dev.lastSeen.Store(d.LastSeenMS)
		dev.persisted.Store(d.LastSeenMS)
		h.devices[d.UID] = dev
	}
	return dev
}

// ServeHTTP — endpoint GET /ws/device.
func (h *Hub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	token := auth.BearerToken(r)
	if token == "" {
		http.Error(w, `{"error":"требуется токен устройства"}`, http.StatusUnauthorized)
		return
	}
	d, err := h.store.DeviceByTokenHash(r.Context(), auth.HashDeviceToken(token))
	if errors.Is(err, storage.ErrNotFound) {
		h.log.Warn("подключение с неизвестным токеном устройства", "remote", r.RemoteAddr)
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
	conn.SetReadLimit(readLimit)
	s := &session{uid: d.UID, conn: conn, done: make(chan struct{})}

	h.wg.Add(1)
	defer h.wg.Done()
	defer close(s.done)
	h.mu.Lock()
	old := h.sessions[s.uid]
	h.sessions[s.uid] = s
	h.mu.Unlock()
	if old != nil {
		// новое подключение той же теплицы заменяет старое; ждём, пока старое допишет своё,
		// чтобы сообщения не обрабатывались двумя соединениями сразу
		old.conn.CloseNow()
		select {
		case <-old.done:
		case <-time.After(replaceTimeout):
		}
	}
	defer func() {
		h.mu.Lock()
		if h.sessions[s.uid] == s {
			delete(h.sessions, s.uid)
		}
		h.mu.Unlock()
		conn.CloseNow()
	}()

	dev := h.device(d)
	hbCtx, stopHeartbeat := context.WithCancel(r.Context())
	defer stopHeartbeat()
	go h.heartbeat(hbCtx, s)
	h.log.Info("теплица подключилась", "uid", s.uid, "remote", r.RemoteAddr)
	err = h.readLoop(r.Context(), s, dev)
	h.log.Info("теплица отключилась", "uid", s.uid, "reason", err)
}

func (h *Hub) readLoop(ctx context.Context, s *session, dev *device) error {
	for {
		// молчащее соединение закрывает watchdog; здесь — страховка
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
		if err := h.touch(ctx, dev); err != nil {
			return err
		}
		if err := h.handle(ctx, s, dev, env); err != nil {
			return err
		}
	}
}

// normalizeTS заменяет недостоверное время устройства временем сервера:
// время из далёкого будущего «залипло» бы как последнее значение, а время до 2020 года —
// признак сброшенных часов.
func (h *Hub) normalizeTS(uid string, env *protocol.Envelope) {
	now := storage.NowMS()
	if env.TS > now+maxClockSkew.Milliseconds() || env.TS < minDeviceTS {
		if env.TS != 0 {
			h.log.Debug("время устройства недостоверно, взято время сервера", "uid", uid, "ts", env.TS)
		}
		env.TS = now
	}
}

func (h *Hub) handle(ctx context.Context, s *session, dev *device, env protocol.Envelope) error {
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
		if p.ProtocolVersion != protocol.Version {
			h.log.Warn("версия протокола устройства отличается от версии сервера",
				"uid", s.uid, "device", p.ProtocolVersion, "server", protocol.Version)
		}
		if err := h.store.UpdateDeviceHello(ctx, s.uid, truncate(p.SWVersion, 64), truncate(p.FWVersion, 64), p.ProtocolVersion); err != nil {
			return err
		}
		// сообщаем устройству, что уже сохранено: оно не будет досылать лишнее
		dev.msgMu.Lock()
		up := dev.lastSeq
		dev.msgMu.Unlock()
		return s.send(ctx, protocol.TypeAck, protocol.AckPayload{UpToSeq: up})

	case protocol.TypePing:
		return s.send(ctx, protocol.TypePong, nil)

	case protocol.TypePong:
		return nil
	}

	if !protocol.Durable(env.Type) || env.Seq <= 0 {
		h.log.Warn("сообщение отброшено", "uid", s.uid, "type", env.Type, "seq", env.Seq)
		return nil
	}
	h.normalizeTS(s.uid, &env)

	dev.msgMu.Lock()
	if env.Seq > dev.lastSeq { // иначе это повтор уже сохранённого сообщения — только подтверждаем
		accepted := true
		if h.hooks.Message != nil {
			err := h.hooks.Message(ctx, s.uid, env)
			if errors.Is(err, protocol.ErrInvalid) {
				accepted = false
				h.log.Warn("некорректное сообщение отброшено", "uid", s.uid, "type", env.Type, "seq", env.Seq, "err", err)
			} else if err != nil {
				dev.msgMu.Unlock()
				return err // без ack: устройство пришлёт сообщение снова после переподключения
			}
		}
		now := storage.NowMS()
		if err := h.store.MarkSeen(ctx, s.uid, env.Seq, now); err != nil {
			dev.msgMu.Unlock()
			return err
		}
		dev.lastSeq = env.Seq
		dev.persisted.Store(now)
		if env.Type == protocol.TypeState && accepted && !s.ready.Load() {
			s.ready.Store(true)
			if h.hooks.Ready != nil {
				h.hooks.Ready(ctx, s.uid)
			}
		}
	}
	up := dev.lastSeq
	dev.msgMu.Unlock()
	return s.send(ctx, protocol.TypeAck, protocol.AckPayload{UpToSeq: up})
}

// heartbeat периодически шлёт теплице ping. Спецификация, раздел 15: по пропаже heartbeat от backend
// теплица отменяет ручные команды и возвращается к локальной безопасной политике. Ответ pong заодно
// подтверждает, что соединение живо.
func (h *Hub) heartbeat(ctx context.Context, s *session) {
	interval := min(h.timeout/3, 10*time.Second)
	interval = max(interval, 100*time.Millisecond)
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.done:
			return
		case <-t.C:
			if err := s.send(ctx, protocol.TypePing, nil); err != nil {
				return
			}
		}
	}
}

// touch отмечает активность устройства и при необходимости переводит его в ONLINE.
func (h *Hub) touch(ctx context.Context, dev *device) error {
	now := storage.NowMS()
	dev.lastSeen.Store(now)
	if dev.online.Load() {
		// ping и hello не пишут в БД каждый раз; сообщения с seq сохраняют время сами
		if now-dev.persisted.Load() >= persistEvery.Milliseconds() {
			dev.persisted.Store(now)
			return h.store.TouchDevice(ctx, dev.uid, now)
		}
		return nil
	}
	dev.statusMu.Lock()
	defer dev.statusMu.Unlock()
	if dev.online.Load() {
		return nil
	}
	if err := h.store.SetDeviceOnline(ctx, dev.uid, true, now); err != nil {
		return err
	}
	dev.persisted.Store(now)
	dev.online.Store(true)
	h.log.Info("теплица ONLINE", "uid", dev.uid)
	if h.hooks.Online != nil {
		h.hooks.Online(ctx, dev.uid)
	}
	h.publishStatus(dev.uid, storage.StatusOnline, now)
	return nil
}

func (h *Hub) publishStatus(uid, status string, lastSeen int64) {
	if h.pub != nil {
		h.pub.Publish(uid, "device_status", map[string]any{"status": status, "last_seen": lastSeen})
	}
}

// Run — watchdog: переводит молчащие устройства в OFFLINE. Работает до отмены ctx.
func (h *Hub) Run(ctx context.Context) {
	if err := h.Load(ctx); err != nil && ctx.Err() == nil {
		h.log.Error("загрузка состояния теплиц", "err", err)
	}
	interval := min(h.timeout/4, time.Second)
	interval = max(interval, 20*time.Millisecond)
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
	deadline := storage.NowMS() - h.timeout.Milliseconds()
	h.mu.Lock()
	var stale []*device
	for _, dev := range h.devices {
		if dev.online.Load() && dev.lastSeen.Load() < deadline {
			stale = append(stale, dev)
		}
	}
	h.mu.Unlock()
	for _, dev := range stale {
		h.markOffline(ctx, dev, deadline)
	}
}

func (h *Hub) markOffline(ctx context.Context, dev *device, deadline int64) {
	dev.statusMu.Lock()
	defer dev.statusMu.Unlock()
	if !dev.online.Load() || dev.lastSeen.Load() >= deadline {
		return // пока ждали блокировку, теплица успела отозваться
	}
	lastSeen := dev.lastSeen.Load()
	if err := h.store.SetDeviceOnline(ctx, dev.uid, false, lastSeen); err != nil {
		if ctx.Err() == nil {
			h.log.Error("watchdog", "uid", dev.uid, "err", err)
		}
		return
	}
	dev.online.Store(false)
	h.Disconnect(dev.uid) // молчащее соединение бесполезно
	h.log.Warn("теплица OFFLINE", "uid", dev.uid, "timeout", h.timeout)
	if h.hooks.Offline != nil {
		h.hooks.Offline(ctx, dev.uid)
	}
	h.publishStatus(dev.uid, storage.StatusOffline, lastSeen)
}

// IsConnected сообщает, можно ли отправлять теплице команды: соединение открыто, статус ONLINE
// и после подключения теплица уже сообщила своё текущее состояние.
func (h *Hub) IsConnected(uid string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	dev := h.devices[uid]
	s := h.sessions[uid]
	return s != nil && s.ready.Load() && dev != nil && dev.online.Load()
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

// truncate обрезает строку до n байт, не разрывая символ UTF-8.
func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && n < len(s) && s[n]&0xC0 == 0x80 {
		n--
	}
	return s[:n]
}
