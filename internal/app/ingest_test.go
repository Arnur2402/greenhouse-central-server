package app

import (
	"context"
	"testing"

	"central-server/internal/storage"
	"central-server/pkg/protocol"
)

func sampleFrame() protocol.TelemetryPayload {
	return protocol.TelemetryPayload{
		"temp_in":       protocol.Num("temp_in", 23.45, protocol.QualityValid),
		"rh_in":         protocol.Num("rh_in", 61.2, protocol.QualityValid),
		"soil_moisture": protocol.Num("soil_moisture", 44, protocol.QualityValid),
		"water_level":   protocol.Num("water_level", 80, protocol.QualityValid),
		"ppfd":          protocol.Num("ppfd", 410, protocol.QualityValid),
		"co2":           {V: 0, Q: protocol.QualitySensorError},
		"leak":          protocol.Flag(false, protocol.QualityValid),
	}
}

func (e *testEnv) telemetryCount(uid string) int64 {
	n, err := e.app.Store.CountTelemetry(context.Background(), uid, 0, 1<<62)
	if err != nil {
		e.t.Fatal(err)
	}
	return n
}

func TestIngestIdempotentBySeq(t *testing.T) {
	e := newTestEnv(t)
	token := e.device("GH-01")
	ctx := context.Background()

	d := e.dialDevice(token)
	d.hello("GH-01")

	d.send(protocol.TypeTelemetry, 1, sampleFrame())
	if up := d.ack(); up != 1 {
		t.Fatalf("ack = %d", up)
	}
	// повтор того же seq: подтверждается, но дубликата нет
	d.send(protocol.TypeTelemetry, 1, sampleFrame())
	if up := d.ack(); up != 1 {
		t.Fatalf("ack повтора = %d", up)
	}
	d.send(protocol.TypeTelemetry, 2, sampleFrame())
	if up := d.ack(); up != 2 {
		t.Fatalf("ack = %d", up)
	}
	if n := e.telemetryCount("GH-01"); n != 2 {
		t.Fatalf("кадров в БД %d, ожидалось 2", n)
	}

	row, err := e.app.Store.LatestTelemetry(ctx, "GH-01")
	if err != nil || row == nil {
		t.Fatal(row, err)
	}
	if v := row.Values["temp_in"]; v.Value != 23.45 {
		t.Errorf("temp_in = %+v (ожидалось физическое значение 23.45)", v)
	}
	if v := row.Values["co2"]; v.Value != nil || v.Quality != protocol.QualitySensorError {
		t.Errorf("co2 = %+v", v)
	}

	// обрыв и досылка: устройство после переподключения шлёт seq 2 (уже сохранён) и 3 (новый)
	d.close()
	d2 := e.dialDevice(token)
	if up := d2.hello("GH-01"); up != 2 {
		t.Fatalf("после переподключения сервер должен сообщить up_to_seq=2, а не %d", up)
	}
	d2.send(protocol.TypeTelemetry, 2, sampleFrame())
	d2.ack()
	d2.send(protocol.TypeTelemetry, 3, sampleFrame())
	if up := d2.ack(); up != 3 {
		t.Fatalf("ack = %d", up)
	}
	if n := e.telemetryCount("GH-01"); n != 3 {
		t.Fatalf("кадров в БД %d, ожидалось 3 (без дубликатов)", n)
	}
	dev, _ := e.app.Store.GetDevice(ctx, "GH-01")
	if dev.LastSeq != 3 {
		t.Fatalf("last_seq = %d", dev.LastSeq)
	}
}

func TestIngestStateEventAlarm(t *testing.T) {
	e := newTestEnv(t)
	token := e.device("GH-01")
	ctx := context.Background()
	d := e.dialDevice(token)
	d.hello("GH-01")

	d.send(protocol.TypeState, 1, protocol.StatePayload{
		Mode: protocol.ModeAuto,
		Channels: map[string]protocol.ChannelState{
			"LIGHT_W":  {Requested: 700, Confirmed: 650},
			"PUMP_IRR": {Requested: 1, Confirmed: 0},
			"UNKNOWN":  {Requested: 1, Confirmed: 1},
		},
	})
	d.ack()
	dev, _ := e.app.Store.GetDevice(ctx, "GH-01")
	if dev.Mode != protocol.ModeAuto {
		t.Fatalf("mode = %q", dev.Mode)
	}
	ch, _ := e.app.Store.ChannelStates(ctx, "GH-01")
	if len(ch) != 2 || ch["LIGHT_W"].Requested != 700 || ch["LIGHT_W"].Confirmed != 650 || ch["PUMP_IRR"].Confirmed != 0 {
		t.Fatalf("каналы = %+v", ch)
	}

	d.send(protocol.TypeEvent, 2, protocol.EventPayload{Kind: "pump_start", Data: []byte(`{"source":"auto"}`)})
	d.ack()
	events, _ := e.app.Store.ListEvents(ctx, "GH-01", 0, 1<<62, 10)
	if len(events) != 1 || events[0].Kind != "pump_start" {
		t.Fatalf("события = %+v", events)
	}

	d.send(protocol.TypeAlarm, 3, protocol.AlarmPayload{Code: protocol.AlarmLeak, Severity: protocol.SeverityCritical, Active: true, Message: "протечка"})
	d.ack()
	active, _ := e.app.Store.ListAlarms(ctx, storage.AlarmFilter{ActiveOnly: true})
	if len(active) != 1 || active[0].Code != protocol.AlarmLeak || active[0].Severity != protocol.SeverityCritical {
		t.Fatalf("аварии = %+v", active)
	}
	d.send(protocol.TypeAlarm, 4, protocol.AlarmPayload{Code: protocol.AlarmLeak, Active: false})
	d.ack()
	// критическая авария после устранения причины ждёт подтверждения (спецификация, раздел 20)
	active, _ = e.app.Store.ListAlarms(ctx, storage.AlarmFilter{ActiveOnly: true})
	if len(active) != 1 || active[0].ClearedAt == nil {
		t.Fatalf("протечка должна ждать подтверждения: %+v", active)
	}
	if _, _, err := e.app.Alarms.Ack(ctx, active[0].ID, 1); err != nil {
		t.Fatal(err)
	}
	active, _ = e.app.Store.ListAlarms(ctx, storage.AlarmFilter{ActiveOnly: true})
	if len(active) != 0 {
		t.Fatalf("после подтверждения авария должна закрыться: %+v", active)
	}

	// некорректные сообщения подтверждаются и отбрасываются, соединение живёт
	d.send(protocol.TypeState, 5, protocol.StatePayload{Mode: "TURBO"})
	d.send(protocol.TypeAlarm, 6, protocol.AlarmPayload{Code: protocol.AlarmDeviceOffline, Severity: protocol.SeverityWarning, Active: true})
	d.send(protocol.TypeTelemetry, 7, sampleFrame())
	for d.ack() != 7 {
	}
	if n := e.telemetryCount("GH-01"); n != 1 {
		t.Fatalf("кадров %d", n)
	}
	active, _ = e.app.Store.ListAlarms(ctx, storage.AlarmFilter{ActiveOnly: true})
	if len(active) != 0 {
		t.Fatal("теплица не может сама открыть DEVICE_OFFLINE")
	}
}

func TestDeviceOfflineAlarm(t *testing.T) {
	e := newTestEnv(t)
	token := e.device("GH-01")
	ctx := context.Background()

	d := e.dialDevice(token)
	d.hello("GH-01")
	d.close()

	offline := func() []storage.Alarm {
		list, err := e.app.Store.ListAlarms(ctx, storage.AlarmFilter{ActiveOnly: true, UIDs: []string{"GH-01"}})
		if err != nil {
			t.Fatal(err)
		}
		return list
	}
	eventually(t, "авария DEVICE_OFFLINE", func() bool {
		list := offline()
		return len(list) == 1 && list[0].Code == protocol.AlarmDeviceOffline
	})
	if e.deviceStatus("GH-01") != storage.StatusOffline {
		t.Fatal("статус должен быть OFFLINE")
	}

	d2 := e.dialDevice(token)
	d2.hello("GH-01")
	if len(offline()) != 0 {
		t.Fatal("после переподключения авария DEVICE_OFFLINE должна закрыться")
	}
	all, _ := e.app.Store.ListAlarms(ctx, storage.AlarmFilter{})
	if len(all) != 1 || all[0].ClosedAt == nil {
		t.Fatalf("история аварий = %+v", all)
	}
}
