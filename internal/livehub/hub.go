// Package livehub — WebSocket для браузеров: живые данные по теплицам, доступным пользователю.
package livehub

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"sync"
	"time"

	"github.com/coder/websocket"

	"central-server/internal/auth"
	"central-server/internal/storage"
)

// Message — сообщение браузеру.
type Message struct {
	Type      string `json:"type"` // device_status, telemetry, state, alarm, command_update, event, hello
	DeviceUID string `json:"device_uid,omitempty"`
	TS        int64  `json:"ts"` // время сервера, Unix мс
	Data      any    `json:"data"`
}

type Hub struct {
	auth    *auth.Service
	store   *storage.Store
	log     *slog.Logger
	origins []string // разрешённые origin (как в CORS_ORIGINS)

	mu      sync.Mutex
	clients map[*client]struct{}
	wg      sync.WaitGroup
}

type client struct {
	userID       int64
	tokenVersion int64
	conn         *websocket.Conn
	send         chan []byte

	// доступ; меняется под Hub.mu
	all  bool
	uids map[string]bool
}

func New(authSvc *auth.Service, store *storage.Store, log *slog.Logger, origins []string) *Hub {
	return &Hub{auth: authSvc, store: store, log: log, origins: origins, clients: map[*client]struct{}{}}
}

// access определяет, какие теплицы видит пользователь.
func (h *Hub) access(ctx context.Context, u *storage.User) (all bool, uids map[string]bool, err error) {
	if auth.SeesAll(u) {
		return true, nil, nil
	}
	list, err := h.store.DevicesForUser(ctx, u.ID)
	if err != nil {
		return false, nil, err
	}
	uids = make(map[string]bool, len(list))
	for _, uid := range list {
		uids[uid] = true
	}
	return false, uids, nil
}

// Publish рассылает событие теплицы всем соединениям, которым она доступна.
func (h *Hub) Publish(deviceUID, typ string, data any) {
	b, err := json.Marshal(Message{Type: typ, DeviceUID: deviceUID, TS: storage.NowMS(), Data: data})
	if err != nil {
		h.log.Error("live: сериализация", "type", typ, "err", err)
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	for c := range h.clients {
		if !c.all && !c.uids[deviceUID] {
			continue
		}
		select {
		case c.send <- b:
		default:
			// браузер не успевает читать — закрываем, он переподключится и возьмёт состояние по REST
			c.conn.CloseNow()
		}
	}
}

// RefreshAccess пересчитывает доступ всех открытых соединений
// (после смены назначения теплицы, роли или удаления пользователя).
func (h *Hub) RefreshAccess() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	h.mu.Lock()
	clients := make([]*client, 0, len(h.clients))
	for c := range h.clients {
		clients = append(clients, c)
	}
	h.mu.Unlock()
	for _, c := range clients {
		u, err := h.store.GetUser(ctx, c.userID)
		if errors.Is(err, storage.ErrNotFound) || (err == nil && u.TokenVersion != c.tokenVersion) {
			c.conn.CloseNow() // пользователь удалён или его токены отозваны
			continue
		}
		if err != nil {
			h.log.Error("live: обновление доступа", "err", err)
			continue
		}
		all, uids, err := h.access(ctx, u)
		if err != nil {
			h.log.Error("live: обновление доступа", "err", err)
			continue
		}
		h.mu.Lock()
		c.all, c.uids = all, uids
		h.mu.Unlock()
	}
}

func (h *Hub) acceptOptions() *websocket.AcceptOptions {
	opts := &websocket.AcceptOptions{}
	for _, o := range h.origins {
		if o == "*" {
			opts.InsecureSkipVerify = true
			continue
		}
		if u, err := url.Parse(o); err == nil && u.Host != "" {
			opts.OriginPatterns = append(opts.OriginPatterns, u.Host)
		}
	}
	return opts
}

// ServeHTTP — endpoint GET /ws/live?token=<jwt>.
func (h *Hub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	u, sess, err := h.auth.Authenticate(r, true)
	if errors.Is(err, auth.ErrUnauthorized) {
		http.Error(w, `{"error":"требуется авторизация"}`, http.StatusUnauthorized)
		return
	}
	if err != nil {
		h.log.Error("live auth", "err", err)
		http.Error(w, `{"error":"внутренняя ошибка сервера"}`, http.StatusInternalServerError)
		return
	}
	all, uids, err := h.access(r.Context(), u)
	if err != nil {
		h.log.Error("live access", "err", err)
		http.Error(w, `{"error":"внутренняя ошибка сервера"}`, http.StatusInternalServerError)
		return
	}
	conn, err := websocket.Accept(w, r, h.acceptOptions())
	if err != nil {
		return
	}
	defer conn.CloseNow()
	c := &client{userID: u.ID, tokenVersion: u.TokenVersion, conn: conn, send: make(chan []byte, 256), all: all, uids: uids}
	// токен истёк — соединение закрывается, браузер должен войти заново
	expiry := time.AfterFunc(time.Until(sess.ExpiresAt), func() {
		conn.Close(websocket.StatusPolicyViolation, "token expired")
	})
	defer expiry.Stop()

	h.wg.Add(1)
	defer h.wg.Done()
	h.mu.Lock()
	h.clients[c] = struct{}{}
	h.mu.Unlock()
	defer func() {
		h.mu.Lock()
		delete(h.clients, c)
		h.mu.Unlock()
	}()

	// от браузера ничего не ждём; CloseRead отслеживает закрытие соединения
	ctx := conn.CloseRead(r.Context())
	list := make([]string, 0, len(uids))
	for uid := range uids {
		list = append(list, uid)
	}
	hello, _ := json.Marshal(Message{Type: "hello", TS: storage.NowMS(), Data: map[string]any{
		"user": u, "all_greenhouses": all, "greenhouses": list,
	}})
	write := func(b []byte) error {
		wctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		return conn.Write(wctx, websocket.MessageText, b)
	}
	if err := write(hello); err != nil {
		return
	}
	ping := time.NewTicker(25 * time.Second)
	defer ping.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case b := <-c.send:
			if err := write(b); err != nil {
				return
			}
		case <-ping.C:
			pctx, cancel := context.WithTimeout(ctx, 10*time.Second)
			err := conn.Ping(pctx)
			cancel()
			if err != nil {
				return
			}
		}
	}
}

// Close закрывает все соединения и ждёт завершения обработчиков.
func (h *Hub) Close() {
	h.mu.Lock()
	for c := range h.clients {
		c.conn.CloseNow()
	}
	h.mu.Unlock()
	done := make(chan struct{})
	go func() { h.wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
	}
}
