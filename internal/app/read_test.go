package app

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/coder/websocket"

	"central-server/pkg/protocol"
)

type liveMsg struct {
	Type      string          `json:"type"`
	DeviceUID string          `json:"device_uid"`
	Data      json.RawMessage `json:"data"`
}

type liveConn struct {
	t    *testing.T
	conn *websocket.Conn
}

func (e *testEnv) dialLive(token string) *liveConn {
	e.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, e.wsURL("/ws/live?token="+token), nil)
	if err != nil {
		e.t.Fatalf("live: %v", err)
	}
	e.t.Cleanup(func() { conn.CloseNow() })
	l := &liveConn{t: e.t, conn: conn}
	if m, ok := l.next(time.Second); !ok || m.Type != "hello" {
		e.t.Fatalf("первым должно прийти hello: %+v", m)
	}
	return l
}

// mustNext возвращает следующее сообщение по порядку.
func (l *liveConn) mustNext() liveMsg {
	l.t.Helper()
	m, ok := l.next(5 * time.Second)
	if !ok {
		l.t.Fatal("live: сообщение не пришло")
	}
	return m
}

// next ждёт следующее сообщение; ok == false — за timeout ничего не пришло
// (после этого соединение закрыто: так устроена библиотека).
func (l *liveConn) next(timeout time.Duration) (liveMsg, bool) {
	l.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	_, data, err := l.conn.Read(ctx)
	if err != nil {
		return liveMsg{}, false
	}
	var m liveMsg
	if err := json.Unmarshal(data, &m); err != nil {
		l.t.Fatal(err)
	}
	return m, true
}

// wait ждёт сообщение указанного типа по теплице.
func (l *liveConn) wait(typ, uid string) liveMsg {
	l.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if m, ok := l.next(time.Until(deadline)); ok && m.Type == typ && m.DeviceUID == uid {
			return m
		}
	}
	l.t.Fatalf("live: не дождались %s по %s", typ, uid)
	return liveMsg{}
}

func assign(e *testEnv, uid string, userID any) {
	e.t.Helper()
	e.want(200, "PUT", "/api/greenhouses/"+uid+"/assignment", e.admin, map[string]any{"user_id": userID}, nil)
}

func TestGreenhouseAccessAndReads(t *testing.T) {
	e := newTestEnv(t)
	tok1, tok2 := e.device("GH-01"), e.device("GH-02")
	studentID, student := e.user("student", "STUDENT")
	teacherID, teacher := e.user("teacher", "TEACHER")

	// назначать может TEACHER/ENGINEER и только студента
	e.want(403, "PUT", "/api/greenhouses/GH-01/assignment", student, map[string]any{"user_id": studentID}, nil)
	e.want(400, "PUT", "/api/greenhouses/GH-01/assignment", e.admin, map[string]any{"user_id": teacherID}, nil)
	e.want(404, "PUT", "/api/greenhouses/GH-99/assignment", e.admin, map[string]any{"user_id": studentID}, nil)
	e.want(200, "PUT", "/api/greenhouses/GH-01/assignment", teacher, map[string]any{"user_id": studentID}, nil)

	d1, d2 := e.dialDevice(tok1), e.dialDevice(tok2)
	d1.hello("GH-01")
	d2.hello("GH-02")
	base := time.Now().UnixMilli() - 60_000
	for i := int64(1); i <= 20; i++ {
		env, _ := protocol.NewEnvelope(protocol.TypeTelemetry, i, base+i*1000, sampleFrame())
		b, _ := json.Marshal(env)
		if err := d1.conn.Write(context.Background(), websocket.MessageText, b); err != nil {
			t.Fatal(err)
		}
	}
	for d1.ack() != 20 {
	}
	d1.send(protocol.TypeState, 21, protocol.StatePayload{Mode: protocol.ModeManual,
		Channels: map[string]protocol.ChannelState{"LIGHT_W": {Requested: 500, Confirmed: 300}}})
	d1.send(protocol.TypeEvent, 22, protocol.EventPayload{Kind: "door_open"})
	d1.send(protocol.TypeAlarm, 23, protocol.AlarmPayload{Code: "LEAK", Severity: "CRITICAL", Active: true, Message: "протечка"})
	for d1.ack() != 23 {
	}
	d2.send(protocol.TypeAlarm, 1, protocol.AlarmPayload{Code: "LOW_WATER", Severity: "WARNING", Active: true})
	d2.ack()

	type view struct {
		UID          string `json:"uid"`
		Name         string `json:"name"`
		Status       string `json:"status"`
		Mode         string `json:"mode"`
		LastSeen     int64  `json:"last_seen"`
		ActiveAlarms []struct {
			Code string `json:"code"`
		} `json:"active_alarms"`
		Latest *struct {
			Values map[string]struct {
				Value   any    `json:"value"`
				Quality string `json:"quality"`
			} `json:"values"`
		} `json:"latest"`
		Student *struct {
			Login string `json:"login"`
		} `json:"student"`
		Channels map[string]struct {
			Requested int64 `json:"requested"`
			Confirmed int64 `json:"confirmed"`
		} `json:"channels"`
	}

	// студент видит только свою теплицу
	var list []view
	e.want(200, "GET", "/api/greenhouses", student, nil, &list)
	if len(list) != 1 || list[0].UID != "GH-01" {
		t.Fatalf("студент видит: %+v", list)
	}
	g := list[0]
	if g.Status != "ONLINE" || g.Mode != "MANUAL" || g.LastSeen == 0 || g.Student == nil || g.Student.Login != "student" {
		t.Fatalf("карточка: %+v", g)
	}
	if len(g.ActiveAlarms) != 1 || g.ActiveAlarms[0].Code != "LEAK" {
		t.Fatalf("аварии: %+v", g.ActiveAlarms)
	}
	if g.Latest == nil || g.Latest.Values["temp_in"].Value != 23.45 {
		t.Fatalf("последние значения: %+v", g.Latest)
	}
	if co2 := g.Latest.Values["co2"]; co2.Value != nil || co2.Quality != "SENSOR_ERROR" {
		t.Fatalf("значение с плохим quality не должно отдаваться как число: %+v", co2)
	}

	// чужая теплица → 403 на всех маршрутах
	for _, path := range []string{"", "/telemetry", "/events"} {
		e.want(403, "GET", "/api/greenhouses/GH-02"+path, student, nil, nil)
	}
	e.want(401, "GET", "/api/greenhouses", "", nil, nil)

	// преподаватель видит всё
	e.want(200, "GET", "/api/greenhouses", teacher, nil, &list)
	if len(list) != 2 {
		t.Fatalf("преподаватель видит %d теплиц", len(list))
	}
	e.want(404, "GET", "/api/greenhouses/GH-99", teacher, nil, nil)

	var detail view
	e.want(200, "GET", "/api/greenhouses/GH-01", student, nil, &detail)
	if ch := detail.Channels["LIGHT_W"]; ch.Requested != 500 || ch.Confirmed != 300 {
		t.Fatalf("каналы: %+v", detail.Channels)
	}

	// история: все кадры, фильтр полей, прореживание
	var hist struct {
		Step   int64 `json:"step"`
		Count  int   `json:"count"`
		Points []struct {
			TS     int64          `json:"ts"`
			Values map[string]any `json:"values"`
		} `json:"points"`
	}
	q := fmt.Sprintf("/api/greenhouses/GH-01/telemetry?from=%d&to=%d", base, base+60_000)
	e.want(200, "GET", q, student, nil, &hist)
	if hist.Count != 20 || len(hist.Points) != 20 || hist.Points[0].TS > hist.Points[19].TS {
		t.Fatalf("история: count=%d", hist.Count)
	}
	var thin struct {
		Step   int64 `json:"step"`
		Count  int   `json:"count"`
		Points []struct {
			Values map[string]any `json:"values"`
		} `json:"points"`
	}
	e.want(200, "GET", q+"&fields=temp_in,ppfd&step=5000", student, nil, &thin)
	if thin.Step != 5000 || thin.Count < 4 || thin.Count > 5 || len(thin.Points[0].Values) != 2 {
		t.Fatalf("прореженная история: step=%d count=%d values=%v", thin.Step, thin.Count, thin.Points[0].Values)
	}
	e.want(400, "GET", q+"&fields=nope", student, nil, nil)
	e.want(400, "GET", "/api/greenhouses/GH-01/telemetry?from=abc", student, nil, nil)
	e.want(400, "GET", "/api/greenhouses/GH-01/telemetry?from=10&to=5", student, nil, nil)

	var events []struct {
		Kind string `json:"kind"`
	}
	e.want(200, "GET", "/api/greenhouses/GH-01/events", student, nil, &events)
	if len(events) != 1 || events[0].Kind != "door_open" {
		t.Fatalf("события: %+v", events)
	}

	// аварии: студент — только свои
	var alarms []struct {
		DeviceUID string `json:"device_uid"`
		Code      string `json:"code"`
	}
	e.want(200, "GET", "/api/alarms?active=true", student, nil, &alarms)
	if len(alarms) != 1 || alarms[0].DeviceUID != "GH-01" {
		t.Fatalf("аварии студента: %+v", alarms)
	}
	e.want(200, "GET", "/api/alarms?active=true", teacher, nil, &alarms)
	if len(alarms) != 2 {
		t.Fatalf("аварии преподавателя: %+v", alarms)
	}

	var meta struct {
		Fields   []map[string]any `json:"fields"`
		Channels []map[string]any `json:"channels"`
	}
	e.want(200, "GET", "/api/meta", student, nil, &meta)
	if len(meta.Fields) != 17 || len(meta.Channels) != 6 || meta.Fields[0]["unit"] != "°C" {
		t.Fatalf("meta: %+v", meta)
	}
}

func TestLiveStream(t *testing.T) {
	e := newTestEnv(t)
	tok1, tok2 := e.device("GH-01"), e.device("GH-02")
	studentID, student := e.user("student", "STUDENT")
	_, teacher := e.user("teacher", "TEACHER")
	assign(e, "GH-01", studentID)

	if _, resp, err := websocket.Dial(context.Background(), e.wsURL("/ws/live"), nil); err == nil || resp == nil || resp.StatusCode != 401 {
		t.Fatalf("live без токена: resp=%v err=%v", resp, err)
	}

	ls, lt := e.dialLive(student), e.dialLive(teacher)
	d1, d2 := e.dialDevice(tok1), e.dialDevice(tok2)
	d1.hello("GH-01")
	d2.hello("GH-02")

	// статус ONLINE приходит обоим по GH-01, по GH-02 — только преподавателю
	ls.wait("device_status", "GH-01")
	lt.wait("device_status", "GH-01")
	lt.wait("device_status", "GH-02")

	d2.send(protocol.TypeTelemetry, 1, sampleFrame())
	d1.send(protocol.TypeTelemetry, 1, sampleFrame())
	m := ls.wait("telemetry", "GH-01")
	var frame struct {
		Values map[string]struct {
			Value   any    `json:"value"`
			Quality string `json:"quality"`
		} `json:"values"`
	}
	if err := json.Unmarshal(m.Data, &frame); err != nil {
		t.Fatal(err)
	}
	if frame.Values["temp_in"].Value != 23.45 || frame.Values["co2"].Quality != "SENSOR_ERROR" || frame.Values["co2"].Value != nil {
		t.Fatalf("live-телеметрия должна быть в физических величинах: %+v", frame.Values)
	}
	lt.wait("telemetry", "GH-02")

	d1.send(protocol.TypeState, 2, protocol.StatePayload{Mode: protocol.ModeAuto})
	ls.wait("state", "GH-01")
	d1.send(protocol.TypeAlarm, 3, protocol.AlarmPayload{Code: "LEAK", Severity: "CRITICAL", Active: true})
	ls.wait("alarm", "GH-01")
	d1.send(protocol.TypeEvent, 4, protocol.EventPayload{Kind: "pump_stop"})
	ls.wait("event", "GH-01")

	// студент не получает ничего по чужой теплице: после сообщения GH-02 (преподаватель его
	// уже получил) следующим у студента должно быть сообщение его теплицы
	d2.send(protocol.TypeTelemetry, 2, sampleFrame())
	lt.wait("telemetry", "GH-02")
	d1.send(protocol.TypeEvent, 5, protocol.EventPayload{Kind: "marker"})
	if m := ls.mustNext(); m.DeviceUID != "GH-01" || m.Type != "event" {
		t.Fatalf("студент получил чужое сообщение: %+v", m)
	}

	// после переназначения доступ меняется без переподключения
	assign(e, "GH-02", studentID)
	assign(e, "GH-01", nil)
	d1.send(protocol.TypeTelemetry, 6, sampleFrame())
	lt.wait("telemetry", "GH-01")
	d2.send(protocol.TypeTelemetry, 3, sampleFrame())
	if m := ls.mustNext(); m.DeviceUID != "GH-02" || m.Type != "telemetry" {
		t.Fatalf("после переназначения студент должен видеть только GH-02: %+v", m)
	}
}
