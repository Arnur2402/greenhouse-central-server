package app

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"central-server/internal/storage"
	"central-server/pkg/protocol"
)

// device регистрирует теплицу и возвращает её токен.
func (e *testEnv) device(uid string) string {
	e.t.Helper()
	var resp struct {
		Token string `json:"device_token"`
	}
	e.want(201, "POST", "/api/devices", e.admin, map[string]string{"uid": uid, "name": "Теплица " + uid}, &resp)
	if len(resp.Token) < 32 {
		e.t.Fatalf("токен = %q", resp.Token)
	}
	return resp.Token
}

func (e *testEnv) wsURL(path string) string {
	return "ws" + strings.TrimPrefix(e.srv.URL, "http") + path
}

// devConn — тестовое подключение теплицы.
type devConn struct {
	t    *testing.T
	conn *websocket.Conn
}

func (e *testEnv) dialDevice(token string) *devConn {
	e.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, e.wsURL("/ws/device"), &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": {"Bearer " + token}},
	})
	if err != nil {
		e.t.Fatalf("подключение теплицы: %v", err)
	}
	e.t.Cleanup(func() { conn.CloseNow() })
	return &devConn{t: e.t, conn: conn}
}

func (d *devConn) send(typ string, seq int64, payload any) {
	d.t.Helper()
	env, err := protocol.NewEnvelope(typ, seq, storage.NowMS(), payload)
	if err != nil {
		d.t.Fatal(err)
	}
	b, _ := json.Marshal(env)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := d.conn.Write(ctx, websocket.MessageText, b); err != nil {
		d.t.Fatalf("отправка %s: %v", typ, err)
	}
}

// next возвращает следующее сообщение сервера, кроме его ping.
func (d *devConn) next() protocol.Envelope {
	d.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for {
		_, data, err := d.conn.Read(ctx)
		if err != nil {
			d.t.Fatalf("чтение: %v", err)
		}
		var env protocol.Envelope
		if err := json.Unmarshal(data, &env); err != nil {
			d.t.Fatal(err)
		}
		if env.Type != protocol.TypePing { // heartbeat сервера пропускаем
			return env
		}
	}
}

// read ждёт следующее сообщение сервера указанного типа.
func (d *devConn) read(typ string) protocol.Envelope {
	d.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for {
		_, data, err := d.conn.Read(ctx)
		if err != nil {
			d.t.Fatalf("ожидание %s: %v", typ, err)
		}
		var env protocol.Envelope
		if err := json.Unmarshal(data, &env); err != nil {
			d.t.Fatal(err)
		}
		if env.Type == typ {
			return env
		}
	}
}

// ack ждёт ack и возвращает up_to_seq.
func (d *devConn) ack() int64 {
	d.t.Helper()
	var p protocol.AckPayload
	if err := d.read(protocol.TypeAck).Decode(&p); err != nil {
		d.t.Fatal(err)
	}
	return p.UpToSeq
}

func (d *devConn) hello(uid string) int64 {
	d.t.Helper()
	d.send(protocol.TypeHello, 0, protocol.HelloPayload{
		UID: uid, SWVersion: "pi-0.1.0", FWVersion: "fw-0.2.0", ProtocolVersion: protocol.Version,
	})
	return d.ack()
}

func (d *devConn) close() { d.conn.Close(websocket.StatusNormalClosure, "") }

// eventually ждёт выполнения условия до 5 с.
func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("не дождались: %s", what)
}

func (e *testEnv) deviceStatus(uid string) string {
	d, err := e.app.Store.GetDevice(context.Background(), uid)
	if err != nil {
		e.t.Fatal(err)
	}
	return d.Status
}

func TestDeviceRegistration(t *testing.T) {
	e := newTestEnv(t)
	_, teacher := e.user("teacher", "TEACHER")

	e.want(403, "POST", "/api/devices", teacher, map[string]string{"uid": "GH-01"}, nil)
	e.want(400, "POST", "/api/devices", e.admin, map[string]string{"uid": "плохой uid"}, nil)
	token := e.device("GH-01")
	e.want(409, "POST", "/api/devices", e.admin, map[string]string{"uid": "GH-01"}, nil)

	var dev struct {
		Name string `json:"name"`
	}
	e.want(200, "PATCH", "/api/devices/GH-01", e.admin, map[string]string{"name": "Томаты"}, &dev)
	if dev.Name != "Томаты" {
		t.Fatalf("name = %q", dev.Name)
	}
	e.want(404, "PATCH", "/api/devices/GH-99", e.admin, map[string]string{"name": "x"}, nil)

	// в БД хранится только хэш токена
	var n int
	if err := e.app.Store.RawDB().QueryRow(`SELECT COUNT(*) FROM devices WHERE token_hash = ?`, token).Scan(&n); err != nil || n != 0 {
		t.Fatalf("токен лежит в БД открытым текстом: n=%d err=%v", n, err)
	}

	// смена токена: старый перестаёт работать
	var rot struct {
		Token string `json:"device_token"`
	}
	e.want(200, "POST", "/api/devices/GH-01/token", e.admin, nil, &rot)
	ctx := context.Background()
	if _, _, err := websocket.Dial(ctx, e.wsURL("/ws/device"), &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": {"Bearer " + token}},
	}); err == nil {
		t.Fatal("старый токен должен отклоняться")
	}
	e.dialDevice(rot.Token).hello("GH-01")
}

func TestDeviceOnlineOffline(t *testing.T) {
	e := newTestEnv(t)
	token := e.device("GH-01")

	// без токена и с чужим токеном — 401
	for _, hdr := range []http.Header{nil, {"Authorization": {"Bearer wrong"}}} {
		_, resp, err := websocket.Dial(context.Background(), e.wsURL("/ws/device"), &websocket.DialOptions{HTTPHeader: hdr})
		if err == nil || resp == nil || resp.StatusCode != 401 {
			t.Fatalf("ожидался 401: resp=%v err=%v", resp, err)
		}
	}
	if e.deviceStatus("GH-01") != storage.StatusOffline {
		t.Fatal("новая теплица должна быть OFFLINE")
	}

	d := e.dialDevice(token)
	if up := d.hello("GH-01"); up != 0 {
		t.Fatalf("up_to_seq = %d", up)
	}
	if e.deviceStatus("GH-01") != storage.StatusOnline {
		t.Fatal("после hello теплица должна быть ONLINE")
	}
	dev, _ := e.app.Store.GetDevice(context.Background(), "GH-01")
	if dev.SWVersion != "pi-0.1.0" || dev.FWVersion != "fw-0.2.0" || dev.ProtocolVersion != protocol.Version {
		t.Fatalf("версии не сохранены: %+v", dev)
	}

	d.send(protocol.TypePing, 0, nil)
	d.read(protocol.TypePong)

	// ping поддерживает ONLINE дольше таймаута (700 мс)
	for i := 0; i < 6; i++ {
		time.Sleep(200 * time.Millisecond)
		d.send(protocol.TypePing, 0, nil)
	}
	if e.deviceStatus("GH-01") != storage.StatusOnline {
		t.Fatal("теплица с ping должна оставаться ONLINE")
	}

	// тишина → OFFLINE
	eventually(t, "OFFLINE после тишины", func() bool { return e.deviceStatus("GH-01") == storage.StatusOffline })

	// переподключение → снова ONLINE
	d2 := e.dialDevice(token)
	d2.hello("GH-01")
	if e.deviceStatus("GH-01") != storage.StatusOnline {
		t.Fatal("после переподключения теплица должна быть ONLINE")
	}
}
