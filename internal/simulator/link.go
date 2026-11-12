package simulator

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"math/rand"
	"net/http"
	"sync"
	"time"

	"github.com/coder/websocket"

	"central-server/pkg/protocol"
)

func jsonMarshal(v any) ([]byte, error) { return json.Marshal(v) }

// Link — соединение одной теплицы с сервером: store-and-forward и переподключение.
//
// Сообщения с seq лежат в outbox, пока сервер не подтвердит их ack. После обрыва всё
// неподтверждённое досылается заново; сервер отбрасывает повторы по seq.
type Link struct {
	uid       string
	wsURL     string
	token     string
	log       *slog.Logger
	onCommand func(protocol.CommandPayload)
	OnConnect func() // вызывается после каждого успешного подключения
	maxBuffer int

	mu           sync.Mutex
	outbox       []protocol.Envelope
	nextSeq      int64
	offlineUntil time.Time // до этого момента соединение не устанавливается (имитация обрыва)
	conn         *websocket.Conn
	connected    bool
	notify       chan struct{}
}

func NewLink(uid, wsURL, token string, log *slog.Logger, onCommand func(protocol.CommandPayload)) *Link {
	return &Link{
		uid: uid, wsURL: wsURL, token: token, log: log, onCommand: onCommand,
		maxBuffer: 20000, nextSeq: 1, notify: make(chan struct{}, 1),
	}
}

// Enqueue ставит сообщение в очередь на отправку и присваивает ему seq.
func (l *Link) Enqueue(typ string, payload any) {
	l.mu.Lock()
	env, err := protocol.NewEnvelope(typ, l.nextSeq, time.Now().UnixMilli(), payload)
	if err != nil {
		l.mu.Unlock()
		l.log.Error("сериализация сообщения", "uid", l.uid, "type", typ, "err", err)
		return
	}
	l.nextSeq++
	l.outbox = append(l.outbox, env)
	if over := len(l.outbox) - l.maxBuffer; over > 0 {
		l.outbox = append(l.outbox[:0:0], l.outbox[over:]...) // буфер не бесконечен: теряем самое старое
	}
	l.mu.Unlock()
	select {
	case l.notify <- struct{}{}:
	default:
	}
}

// handleAck убирает подтверждённые сообщения. first — это ответ сервера на hello.
func (l *Link) handleAck(upTo int64, first bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if first && upTo >= l.nextSeq {
		// Сервер помнит seq больше нашего: счётчик потерян (симулятор перезапущен).
		// Перенумеровываем очередь, иначе сервер примет новые сообщения за повторы.
		next := upTo + 1
		for i := range l.outbox {
			l.outbox[i].Seq = next
			next++
		}
		l.nextSeq = next
		return
	}
	i := 0
	for i < len(l.outbox) && l.outbox[i].Seq <= upTo {
		i++
	}
	l.outbox = l.outbox[i:]
}

// pending возвращает неподтверждённые сообщения с seq > after.
func (l *Link) pending(after int64) []protocol.Envelope {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []protocol.Envelope
	for _, env := range l.outbox {
		if env.Seq > after {
			out = append(out, env)
		}
	}
	return out
}

// Status возвращает состояние соединения и размер очереди.
func (l *Link) Status() (connected bool, buffered int, forcedOffline bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.connected, len(l.outbox), time.Now().Before(l.offlineUntil)
}

// ForceOffline рвёт соединение и не восстанавливает его d (d <= 0 — до вызова Online).
func (l *Link) ForceOffline(d time.Duration) {
	l.mu.Lock()
	if d <= 0 {
		d = 100 * 365 * 24 * time.Hour
	}
	l.offlineUntil = time.Now().Add(d)
	conn := l.conn
	l.mu.Unlock()
	if conn != nil {
		conn.CloseNow()
	}
}

// Online отменяет ForceOffline.
func (l *Link) Online() {
	l.mu.Lock()
	l.offlineUntil = time.Time{}
	l.mu.Unlock()
}

// Run держит соединение до отмены ctx: переподключение с экспоненциальной задержкой.
func (l *Link) Run(ctx context.Context) {
	const minBackoff, maxBackoff = time.Second, 30 * time.Second
	backoff := minBackoff
	for ctx.Err() == nil {
		l.mu.Lock()
		wait := time.Until(l.offlineUntil)
		l.mu.Unlock()
		if wait > 0 {
			sleep(ctx, min(wait, 300*time.Millisecond))
			continue
		}
		wasConnected, err := l.session(ctx)
		if ctx.Err() != nil {
			return
		}
		if wasConnected {
			backoff = minBackoff
		}
		l.log.Warn("соединение с сервером потеряно", "uid", l.uid, "err", err, "retry_in", backoff)
		sleep(ctx, backoff+time.Duration(rand.Int63n(int64(backoff/4)+1)))
		backoff = min(backoff*2, maxBackoff)
	}
}

func sleep(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}

func (l *Link) write(ctx context.Context, conn *websocket.Conn, env protocol.Envelope) error {
	b, err := json.Marshal(env)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	return conn.Write(ctx, websocket.MessageText, b)
}

// session — одно подключение: hello → ожидание ack → досылка очереди → работа до обрыва.
func (l *Link) session(ctx context.Context) (wasConnected bool, err error) {
	dctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	conn, _, err := websocket.Dial(dctx, l.wsURL, &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": {"Bearer " + l.token}},
	})
	cancel()
	if err != nil {
		return false, err
	}
	defer conn.CloseNow()
	conn.SetReadLimit(1 << 20)

	ctx, cancel = context.WithCancel(ctx)
	defer cancel()
	l.mu.Lock()
	l.conn = conn
	l.mu.Unlock()
	defer func() {
		l.mu.Lock()
		l.conn, l.connected = nil, false
		l.mu.Unlock()
	}()

	hello, _ := protocol.NewEnvelope(protocol.TypeHello, 0, time.Now().UnixMilli(), protocol.HelloPayload{
		UID: l.uid, SWVersion: "sim-" + SWVersion, FWVersion: "sim-fw-" + SWVersion, ProtocolVersion: protocol.Version,
	})
	if err := l.write(ctx, conn, hello); err != nil {
		return false, err
	}

	acked := make(chan struct{})
	readErr := make(chan error, 1)
	go func() { readErr <- l.readLoop(ctx, conn, acked) }()

	select {
	case <-acked:
	case err := <-readErr:
		return false, err
	case <-time.After(10 * time.Second):
		return false, errors.New("сервер не ответил на hello")
	case <-ctx.Done():
		return false, ctx.Err()
	}
	l.mu.Lock()
	l.connected = true
	buffered := len(l.outbox)
	l.mu.Unlock()
	l.log.Info("теплица подключена к серверу", "uid", l.uid, "to_resend", buffered)
	if l.OnConnect != nil {
		l.OnConnect() // после hello теплица сообщает текущее состояние
	}

	ping := time.NewTicker(10 * time.Second)
	defer ping.Stop()
	var sent int64
	for {
		for _, env := range l.pending(sent) {
			if err := l.write(ctx, conn, env); err != nil {
				return true, err
			}
			sent = env.Seq
		}
		select {
		case <-ctx.Done():
			conn.Close(websocket.StatusNormalClosure, "")
			return true, ctx.Err()
		case err := <-readErr:
			return true, err
		case <-l.notify:
		case <-ping.C:
			p, _ := protocol.NewEnvelope(protocol.TypePing, 0, time.Now().UnixMilli(), nil)
			if err := l.write(ctx, conn, p); err != nil {
				return true, err
			}
		}
	}
}

func (l *Link) readLoop(ctx context.Context, conn *websocket.Conn, acked chan struct{}) error {
	first := true
	for {
		_, data, err := conn.Read(ctx)
		if err != nil {
			return err
		}
		var env protocol.Envelope
		if err := json.Unmarshal(data, &env); err != nil {
			l.log.Warn("некорректный кадр от сервера", "uid", l.uid, "err", err)
			continue
		}
		switch env.Type {
		case protocol.TypeAck:
			var p protocol.AckPayload
			if err := env.Decode(&p); err != nil {
				continue
			}
			l.handleAck(p.UpToSeq, first)
			if first {
				first = false
				close(acked)
			}
		case protocol.TypeCommand:
			var p protocol.CommandPayload
			if err := env.Decode(&p); err != nil {
				l.log.Warn("некорректная команда", "uid", l.uid, "err", err)
				continue
			}
			l.log.Info("команда от сервера", "uid", l.uid, "id", p.CommandID, "channel", p.Channel, "mode", p.Mode, "value", p.Value)
			if l.onCommand != nil {
				l.onCommand(p)
			}
		case protocol.TypePing:
			pong, _ := protocol.NewEnvelope(protocol.TypePong, 0, time.Now().UnixMilli(), nil)
			if err := l.write(ctx, conn, pong); err != nil {
				return err
			}
		}
	}
}
