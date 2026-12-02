package app

import (
	"context"
	"encoding/json"
	"testing"

	"central-server/pkg/protocol"
)

// Спецификация, разделы 1, 17, 21, 27: преподаватель задаёт пределы команд студента, изменения — в аудите.
func TestStudentLimits(t *testing.T) {
	e := newTestEnv(t)
	e.device("GH-01")
	studentID, student := e.user("student", "STUDENT")
	_, teacher := e.user("teacher", "TEACHER")
	assign(e, "GH-01", studentID)
	path := "/api/greenhouses/GH-01/limits"

	type lim struct {
		Min    int64 `json:"min"`
		Max    int64 `json:"max"`
		Custom bool  `json:"custom"`
	}
	var got map[string]lim
	e.want(200, "GET", path, student, nil, &got)
	if len(got) != 6 || got["LIGHT_W"] != (lim{0, 1000, false}) {
		t.Fatalf("пределы по умолчанию: %+v", got)
	}

	e.want(403, "PUT", path, student, map[string]any{"LIGHT_W": map[string]int{"min": 0, "max": 1000}}, nil)
	e.want(400, "PUT", path, teacher, map[string]any{"LIGHT_W": map[string]int{"min": 0, "max": 1001}}, nil)
	e.want(400, "PUT", path, teacher, map[string]any{"LIGHT_W": map[string]int{"min": 500, "max": 100}}, nil)
	e.want(400, "PUT", path, teacher, map[string]any{"HEATER": map[string]int{"min": 0, "max": 1}}, nil)
	e.want(400, "PUT", path, teacher, map[string]any{}, nil)
	e.want(200, "PUT", path, teacher, map[string]any{
		"LIGHT_W": map[string]int{"min": 0, "max": 600}, "PUMP_IRR": map[string]int{"min": 0, "max": 0},
	}, &got)
	if got["LIGHT_W"] != (lim{0, 600, true}) || got["PUMP_IRR"] != (lim{0, 0, true}) || got["FAN_MAIN"].Custom {
		t.Fatalf("после установки: %+v", got)
	}

	cmds := "/api/greenhouses/GH-01/commands"
	var errResp struct {
		Error string `json:"error"`
	}
	if code := e.call("POST", cmds, student, map[string]any{"channel": "LIGHT_W", "value": 700}, &errResp); code != 403 || errResp.Error == "" {
		t.Fatalf("студент вне предела: %d %+v", code, errResp)
	}
	e.want(403, "POST", cmds, student, map[string]any{"channel": "PUMP_IRR", "value": 1}, nil)
	e.want(202, "POST", cmds, student, map[string]any{"channel": "LIGHT_W", "value": 600}, nil)
	// пределы ограничивают только студентов
	e.want(202, "POST", cmds, teacher, map[string]any{"channel": "LIGHT_W", "value": 1000}, nil)

	// null снимает предел
	e.want(200, "PUT", path, teacher, map[string]any{"PUMP_IRR": nil}, &got)
	if got["PUMP_IRR"].Custom || got["LIGHT_W"].Max != 600 {
		t.Fatalf("после снятия: %+v", got)
	}

	// аудит со старым и новым значением
	var audit []struct {
		Action  string          `json:"action"`
		Details json.RawMessage `json:"details"`
	}
	e.want(200, "GET", "/api/audit", e.admin, nil, &audit)
	found := false
	for _, a := range audit {
		if a.Action == "limits.set" && jsonHasPath(a.Details, "channels", "LIGHT_W", "old", "max") == 1000.0 {
			found = true
		}
	}
	if !found {
		t.Fatalf("в аудите нет limits.set со старым значением: %+v", audit)
	}
}

func jsonHasPath(raw json.RawMessage, path ...string) any {
	var v any
	if json.Unmarshal(raw, &v) != nil {
		return nil
	}
	for _, p := range path {
		m, ok := v.(map[string]any)
		if !ok {
			return nil
		}
		v = m[p]
	}
	return v
}

// Спецификация, раздел 18: срок хранения меняет администратор.
func TestSettings(t *testing.T) {
	e := newTestEnv(t)
	_, teacher := e.user("teacher", "TEACHER")
	var s struct {
		RetentionDays int `json:"retention_days"`
	}
	e.want(403, "GET", "/api/settings", teacher, nil, nil)
	e.want(200, "GET", "/api/settings", e.admin, nil, &s)
	if s.RetentionDays != 365 {
		t.Fatalf("по умолчанию: %+v", s)
	}
	e.want(400, "PATCH", "/api/settings", e.admin, map[string]any{"retention_days": -1}, nil)
	e.want(400, "PATCH", "/api/settings", e.admin, map[string]any{}, nil)
	e.want(200, "PATCH", "/api/settings", e.admin, map[string]any{"retention_days": 30}, &s)
	if s.RetentionDays != 30 || e.app.Telemetry.RetentionDays() != 30 {
		t.Fatalf("после изменения: %+v", s)
	}
	if v, ok, _ := e.app.Store.IntSetting(context.Background(), "retention_days"); !ok || v != 30 {
		t.Fatal("настройка должна сохраняться в БД (переживает перезапуск)")
	}
}

// Спецификация, разделы 15, 16, 18, 20: heartbeat сервера, журнал, устаревшие значения офлайн-теплицы.
func TestJournalHeartbeatAndStale(t *testing.T) {
	e := newTestEnv(t)
	tok := e.device("GH-01")
	d := e.dialDevice(tok)
	d.hello("GH-01")

	// сервер сам шлёт ping (таймаут теста 700 мс → ping каждые ~233 мс)
	d.read(protocol.TypePing)

	d.send(protocol.TypeState, 1, protocol.StatePayload{Mode: protocol.ModeManual})
	d.send(protocol.TypeEvent, 2, protocol.EventPayload{Kind: "door_open"})
	d.send(protocol.TypeAlarm, 3, protocol.AlarmPayload{Code: "LEAK", Severity: "CRITICAL", Active: true, Message: "протечка"})
	d.send(protocol.TypeAlarm, 4, protocol.AlarmPayload{Code: "LEAK", Active: false})
	for d.ack() != 4 {
	}
	e.want(202, "POST", "/api/greenhouses/GH-01/commands", e.admin, map[string]any{"channel": "LIGHT_W", "value": 300}, nil)

	var journal []struct {
		TS   int64  `json:"ts"`
		Type string `json:"type"`
	}
	e.want(200, "GET", "/api/greenhouses/GH-01/journal", e.admin, nil, &journal)
	types := map[string]bool{}
	for i, j := range journal {
		types[j.Type] = true
		if i > 0 && j.TS > journal[i-1].TS {
			t.Fatal("журнал должен идти от новых к старым")
		}
	}
	for _, want := range []string{"event", "command", "alarm_opened", "alarm_cleared"} {
		if !types[want] {
			t.Errorf("в журнале нет %s: %+v", want, journal)
		}
	}
	if types["alarm_closed"] {
		t.Error("протечка не должна закрываться без подтверждения")
	}

	type view struct {
		LatestStale   bool `json:"latest_stale"`
		ChannelsStale bool `json:"channels_stale"`
	}
	var g view
	e.want(200, "GET", "/api/greenhouses/GH-01", e.admin, nil, &g)
	if g.LatestStale || g.ChannelsStale {
		t.Fatalf("онлайн-теплица: %+v", g)
	}
	d.close()
	eventually(t, "устаревшие значения у офлайн-теплицы", func() bool {
		e.want(200, "GET", "/api/greenhouses/GH-01", e.admin, nil, &g)
		return g.LatestStale && g.ChannelsStale
	})
}
