package app

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"central-server/internal/config"
	"central-server/pkg/protocol"
)

func TestPasswordChangeRevokesTokens(t *testing.T) {
	e := newTestEnv(t)
	id, teacher := e.user("teacher", "TEACHER")
	live := e.dialLive(teacher)

	e.want(200, "PATCH", "/api/users/"+itoa(id), e.admin, map[string]string{"password": "newpassword"}, nil)
	e.want(401, "GET", "/api/auth/me", teacher, nil, nil)
	if _, ok := live.next(2 * time.Second); ok {
		t.Fatal("live-соединение с отозванным токеном должно закрыться")
	}
	fresh := e.login("teacher", "newpassword")
	e.want(200, "GET", "/api/auth/me", fresh, nil, nil)

	// смена роли тоже отзывает токены; смена имени — нет
	e.want(200, "PATCH", "/api/users/"+itoa(id), e.admin, map[string]string{"full_name": "Иванова"}, nil)
	e.want(200, "GET", "/api/auth/me", fresh, nil, nil)
	e.want(200, "PATCH", "/api/users/"+itoa(id), e.admin, map[string]string{"role": "STUDENT"}, nil)
	e.want(401, "GET", "/api/auth/me", fresh, nil, nil)
}

func TestLoginRateLimit(t *testing.T) {
	e := newTestEnv(t)
	e.user("teacher", "TEACHER")
	bad := map[string]string{"login": "teacher", "password": "wrong-password"}
	for i := 0; i < 5; i++ {
		e.want(401, "POST", "/api/auth/login", "", bad, nil)
	}
	// после 5 неудач блокируется даже правильный пароль — подбор бессмыслен
	req, _ := http.NewRequest("POST", e.srv.URL+"/api/auth/login",
		strings.NewReader(`{"login":"teacher","password":"password1"}`))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 429 || resp.Header.Get("Retry-After") == "" {
		t.Fatalf("код %d, Retry-After %q", resp.StatusCode, resp.Header.Get("Retry-After"))
	}
	// другой пользователь с того же адреса входит
	e.login("admin", testAdminPassword)
}

func TestCommandRestrictions(t *testing.T) {
	e := newTestEnv(t)
	e.device("GH-01")
	studentID, student := e.user("student", "STUDENT")
	_, teacher := e.user("teacher", "TEACHER")
	assign(e, "GH-01", studentID)
	path := "/api/greenhouses/GH-01/commands"

	e.want(403, "POST", path, student, map[string]any{"mode": "EXPERIMENT"}, nil)
	e.want(403, "POST", path, student, map[string]any{"mode": "SERVICE"}, nil)
	e.want(403, "POST", path, teacher, map[string]any{"mode": "SERVICE"}, nil)
	e.want(202, "POST", path, teacher, map[string]any{"mode": "EXPERIMENT"}, nil)
	e.want(202, "POST", path, e.admin, map[string]any{"mode": "SERVICE"}, nil)

	// частота команд ограничена
	limited := false
	for i := 0; i < 40 && !limited; i++ {
		limited = e.call("POST", path, student, map[string]any{"channel": "LIGHT_W", "value": 100}, nil) == 429
	}
	if !limited {
		t.Fatal("поток команд должен упереться в ограничение 429")
	}

	// команда офлайн-теплице не меняет requested канала
	if req, _ := e.channel(e.admin, "GH-01", "LIGHT_W"); req != 0 {
		t.Fatalf("недоставленная команда изменила requested: %d", req)
	}
}

func TestDeviceDataSanitized(t *testing.T) {
	e := newTestEnv(t)
	tok := e.device("GH-01")
	d := e.dialDevice(tok)
	d.hello("GH-01")

	// время из будущего (сбитые часы) заменяется временем сервера
	future := time.Now().Add(24 * time.Hour).UnixMilli()
	frame := protocol.TelemetryPayload{
		"temp_in": protocol.Num("temp_in", 23.5, protocol.QualityValid),
		"rh_in":   {V: 25000, Q: protocol.QualityValid}, // 250 % — невозможно
	}
	env, _ := protocol.NewEnvelope(protocol.TypeTelemetry, 1, future, frame)
	b, _ := json.Marshal(env)
	d.conn.Write(context.Background(), websocket.MessageText, b)
	d.ack()

	row, err := e.app.Store.LatestTelemetry(context.Background(), "GH-01")
	if err != nil || row == nil {
		t.Fatal(row, err)
	}
	if row.TS > time.Now().Add(time.Minute).UnixMilli() {
		t.Fatalf("время из будущего сохранено как есть: %d", row.TS)
	}
	if v := row.Values["rh_in"]; v.Value != nil || v.Quality != protocol.QualitySensorError {
		t.Fatalf("влажность 250 %% должна стать SENSOR_ERROR: %+v", v)
	}
	if v := row.Derived["vpd"]; v.Value != nil || v.Quality != protocol.QualitySensorError {
		t.Fatalf("VPD без достоверной влажности: %+v", v)
	}

	// кадр без известных полей отбрасывается, соединение живёт
	d.send(protocol.TypeTelemetry, 2, map[string]any{"foo": map[string]any{"v": 1, "q": "VALID"}})
	if up := d.ack(); up != 2 {
		t.Fatalf("ack = %d", up)
	}
	if n := e.telemetryCount("GH-01"); n != 1 {
		t.Fatalf("кадров %d", n)
	}
}

func TestGreenhouseExtras(t *testing.T) {
	e := newTestEnv(t)
	tok := e.device("GH-01")

	// защитные заголовки
	code, hdr, _ := e.raw("/api/greenhouses", e.admin)
	if code != 200 || hdr.Get("X-Content-Type-Options") != "nosniff" || hdr.Get("X-Frame-Options") != "DENY" ||
		!strings.Contains(hdr.Get("Content-Security-Policy"), "frame-ancestors 'none'") || hdr.Get("Cache-Control") != "no-store" {
		t.Fatalf("заголовки: %v", hdr)
	}

	type view struct {
		Status        string `json:"status"`
		ChannelsStale bool   `json:"channels_stale"`
		Latest        *struct {
			Derived map[string]struct {
				Value any `json:"value"`
			} `json:"derived"`
		} `json:"latest"`
	}
	var g view
	e.want(200, "GET", "/api/greenhouses/GH-01", e.admin, nil, &g)
	if !g.ChannelsStale {
		t.Fatal("у офлайн-теплицы каналы должны быть помечены устаревшими")
	}

	d := e.dialDevice(tok)
	d.hello("GH-01")
	base := time.Now().UnixMilli() - 120_000
	for i := int64(0); i <= 12; i++ {
		env, _ := protocol.NewEnvelope(protocol.TypeTelemetry, i+1, base+i*10_000, sampleFrame())
		b, _ := json.Marshal(env)
		d.conn.Write(context.Background(), websocket.MessageText, b)
	}
	for d.ack() != 13 {
	}
	e.want(200, "GET", "/api/greenhouses/GH-01", e.admin, nil, &g)
	if g.ChannelsStale || g.Latest == nil || g.Latest.Derived["vpd"].Value == nil {
		t.Fatalf("онлайн-теплица: %+v", g)
	}

	// DLI: 410 мкмоль/(м²·с) в течение 120 с = 0.0492 моль/м², период 120 с покрыт полностью
	var dli struct {
		DLI      float64 `json:"dli_mol_m2"`
		Coverage float64 `json:"coverage"`
		Complete bool    `json:"complete"`
	}
	e.want(200, "GET", "/api/greenhouses/GH-01/dli?from="+itoa(base)+"&to="+itoa(base+120_000), e.admin, nil, &dli)
	if dli.DLI < 0.049 || dli.DLI > 0.0494 || !dli.Complete {
		t.Fatalf("dli = %+v", dli)
	}
	e.want(200, "GET", "/api/greenhouses/GH-01/dli", e.admin, nil, &dli)
	if dli.Complete {
		t.Fatalf("за сутки данных 2 минуты — DLI не может быть полным: %+v", dli)
	}
	e.want(400, "GET", "/api/greenhouses/GH-01/dli?from=-5", e.admin, nil, nil)
}

// Сервер, которому не удалось занять порт, должен вернуть ошибку, а не зависнуть.
func TestRunFailsOnBusyPort(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	cfg := config.Config{
		HTTPAddr: ln.Addr().String(), DBPath: filepath.Join(t.TempDir(), "t.db"),
		JWTSecret: testSecret, AdminLogin: "admin", AdminPassword: testAdminPassword,
	}
	a, err := New(context.Background(), cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- a.Run(context.Background()) }()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("ожидалась ошибка занятого порта")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Run завис на занятом порту")
	}
}
