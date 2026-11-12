package simulator

import (
	"io"
	"log/slog"
	"strings"
	"testing"

	"central-server/pkg/protocol"
)

// recorder собирает сообщения, которые модель отправила бы серверу.
type recorder struct {
	types    []string
	payloads []any
}

func (r *recorder) emit(typ string, payload any) {
	r.types = append(r.types, typ)
	r.payloads = append(r.payloads, payload)
}

func (r *recorder) lastResult(t *testing.T) protocol.CommandResultPayload {
	t.Helper()
	for i := len(r.payloads) - 1; i >= 0; i-- {
		if p, ok := r.payloads[i].(protocol.CommandResultPayload); ok {
			return p
		}
	}
	t.Fatal("нет command_result")
	return protocol.CommandResultPayload{}
}

func (r *recorder) hasAlarm(code string, active bool) bool {
	for _, p := range r.payloads {
		if a, ok := p.(protocol.AlarmPayload); ok && a.Code == code && a.Active == active {
			return true
		}
	}
	return false
}

func (r *recorder) hasEvent(kind string) bool {
	for _, p := range r.payloads {
		if e, ok := p.(protocol.EventPayload); ok && e.Kind == kind {
			return true
		}
	}
	return false
}

func newTestModel() (*Model, *recorder) {
	r := &recorder{}
	return NewModel(0, 1, 60, 0, r.emit), r
}

func command(m *Model, r *recorder, t *testing.T, c protocol.CommandPayload) protocol.CommandResultPayload {
	t.Helper()
	c.CommandID = "1"
	m.Command(c)
	return r.lastResult(t)
}

func TestAutoLightRampsToSchedule(t *testing.T) {
	m, _ := newTestModel() // 08:00 — день
	m.Step(1)
	st := m.State()
	if st.Mode != protocol.ModeAuto {
		t.Fatalf("mode = %s", st.Mode)
	}
	w := st.Channels[protocol.ChannelLightW]
	if w.Requested != 700 || w.Confirmed <= 0 || w.Confirmed >= 700 {
		t.Fatalf("через 1 с свет должен разгораться: %+v", w)
	}
	m.Step(3)
	if w := m.State().Channels[protocol.ChannelLightW]; w.Confirmed != 700 {
		t.Fatalf("свет должен выйти на расписание: %+v", w)
	}
	if v := m.Telemetry()["ppfd"]; v.Q != protocol.QualityValid || v.V < 300 {
		t.Fatalf("ppfd = %+v", v)
	}
}

func TestManualCommands(t *testing.T) {
	m, r := newTestModel()
	m.Step(4)

	// в AUTO ручная команда отклоняется
	res := command(m, r, t, protocol.CommandPayload{Channel: protocol.ChannelLightW, Value: 200})
	if res.Status != protocol.ResultRejected || !strings.Contains(res.Reason, "MANUAL") {
		t.Fatalf("res = %+v", res)
	}
	if res := command(m, r, t, protocol.CommandPayload{Mode: protocol.ModeAlarm}); res.Status != protocol.ResultRejected {
		t.Fatalf("ALARM нельзя включить командой: %+v", res)
	}
	if res := command(m, r, t, protocol.CommandPayload{Mode: protocol.ModeManual}); res.Status != protocol.ResultApplied {
		t.Fatalf("res = %+v", res)
	}
	if !r.hasEvent("mode_change") || m.State().Mode != protocol.ModeManual {
		t.Fatal("режим должен смениться на MANUAL")
	}

	res = command(m, r, t, protocol.CommandPayload{Channel: protocol.ChannelLightW, Value: 200})
	if res.Status != protocol.ResultApplied || res.ConfirmedValue == nil || *res.ConfirmedValue != 200 {
		t.Fatalf("res = %+v", res)
	}
	// requested меняется сразу, confirmed — плавно
	if w := m.State().Channels[protocol.ChannelLightW]; w.Requested != 200 || w.Confirmed != 700 {
		t.Fatalf("сразу после команды: %+v", w)
	}
	m.Step(1)
	if w := m.State().Channels[protocol.ChannelLightW]; w.Confirmed != 400 {
		t.Fatalf("через 1 с: %+v", w)
	}
	m.Step(1)
	if w := m.State().Channels[protocol.ChannelLightW]; w.Confirmed != 200 {
		t.Fatalf("через 2 с: %+v", w)
	}

	if res := command(m, r, t, protocol.CommandPayload{Channel: protocol.ChannelLightW, Value: 1001}); res.Status != protocol.ResultRejected {
		t.Fatalf("значение вне диапазона: %+v", res)
	}
	if res := command(m, r, t, protocol.CommandPayload{Channel: "HEATER", Value: 1}); res.Status != protocol.ResultRejected {
		t.Fatalf("неизвестный канал: %+v", res)
	}
}

func TestPumpAndInterlocks(t *testing.T) {
	m, r := newTestModel()
	command(m, r, t, protocol.CommandPayload{Mode: protocol.ModeManual})
	m.soil, m.water = 30, 80

	if res := command(m, r, t, protocol.CommandPayload{Channel: protocol.ChannelPumpIrr, Value: 1}); res.Status != protocol.ResultApplied {
		t.Fatalf("res = %+v", res)
	}
	if !r.hasEvent("pump_start") {
		t.Fatal("нет события pump_start")
	}
	m.Step(3)
	if m.soil <= 30 || m.water >= 80 {
		t.Fatalf("насос должен поднимать влажность и тратить воду: soil=%.2f water=%.2f", m.soil, m.water)
	}

	// протечка: насос выключается, режим ALARM, команда насосу отклоняется
	m.SetLeak(true)
	st := m.State()
	if st.Mode != protocol.ModeAlarm || st.Channels[protocol.ChannelPumpIrr].Confirmed != 0 {
		t.Fatalf("после протечки: %+v", st)
	}
	if !r.hasAlarm(protocol.AlarmLeak, true) || !r.hasEvent("pump_stop") {
		t.Fatal("нет аварии LEAK или события pump_stop")
	}
	if v := m.Telemetry()["leak"]; v.V != 1 || !v.Bool {
		t.Fatalf("leak = %+v", v)
	}
	if res := command(m, r, t, protocol.CommandPayload{Channel: protocol.ChannelPumpIrr, Value: 1}); res.Status != protocol.ResultRejected {
		t.Fatalf("насос при протечке: %+v", res)
	}
	m.SetLeak(false)
	if !r.hasAlarm(protocol.AlarmLeak, false) || m.State().Mode != protocol.ModeManual {
		t.Fatal("после устранения протечки режим должен вернуться")
	}

	// низкий уровень воды
	m.SetWater(5)
	m.Step(1)
	if !r.hasAlarm(protocol.AlarmLowWater, true) {
		t.Fatal("нет аварии LOW_WATER")
	}
	res := command(m, r, t, protocol.CommandPayload{Channel: protocol.ChannelPumpIrr, Value: 1})
	if res.Status != protocol.ResultRejected || !strings.Contains(res.Reason, "уровень воды") {
		t.Fatalf("насос при низком уровне: %+v", res)
	}
	m.Refill()
	m.Step(1)
	if !r.hasAlarm(protocol.AlarmLowWater, false) || !r.hasEvent("tank_refill") {
		t.Fatal("после доливки авария должна сняться")
	}

	// максимальное время работы насоса
	command(m, r, t, protocol.CommandPayload{Channel: protocol.ChannelPumpIrr, Value: 1})
	m.soil = 0
	m.Step(11)
	m.Step(1)
	if m.State().Channels[protocol.ChannelPumpIrr].Confirmed != 0 {
		t.Fatal("насос должен выключиться по максимальному времени работы")
	}
}

func TestAutoIrrigation(t *testing.T) {
	m, r := newTestModel()
	m.soil, m.water = 30, 90
	m.Step(1)
	if m.State().Channels[protocol.ChannelPumpIrr].Confirmed != 1 || !r.hasEvent("pump_start") {
		t.Fatal("AUTO должен включить полив при сухом субстрате")
	}
	for i := 0; i < 30 && m.State().Channels[protocol.ChannelPumpIrr].Confirmed == 1; i++ {
		m.Step(1)
	}
	if m.State().Channels[protocol.ChannelPumpIrr].Confirmed != 0 || m.soil < soilPumpOff {
		t.Fatalf("полив должен остановиться после увлажнения: soil=%.1f", m.soil)
	}
	if m.water >= 90 {
		t.Fatal("полив должен тратить воду из бака")
	}
}

func TestSensorErrorQuality(t *testing.T) {
	m, r := newTestModel()
	if err := m.SetSensorError("leak"); err == nil {
		t.Fatal("bool-поле не может быть отказавшим датчиком")
	}
	if err := m.SetSensorError("co2"); err != nil {
		t.Fatal(err)
	}
	frame := m.Telemetry()
	if v := frame["co2"]; v.Q != protocol.QualitySensorError {
		t.Fatalf("co2 = %+v", v)
	}
	if v := frame["temp_in"]; v.Q != protocol.QualityValid {
		t.Fatalf("temp_in = %+v", v)
	}
	if len(frame) != len(protocol.Fields) {
		t.Fatalf("в кадре %d полей, ожидалось %d", len(frame), len(protocol.Fields))
	}
	if !r.hasAlarm(protocol.AlarmSensorError, true) {
		t.Fatal("нет аварии SENSOR_ERROR")
	}
	m.SetSensorError("")
	if !r.hasAlarm(protocol.AlarmSensorError, false) {
		t.Fatal("авария SENSOR_ERROR должна сняться")
	}
}

func TestLinkStoreAndForward(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	l := NewLink("GH-01", "ws://x", "t", log, nil)
	for i := 0; i < 3; i++ {
		l.Enqueue(protocol.TypeEvent, protocol.EventPayload{Kind: "k"})
	}
	if p := l.pending(0); len(p) != 3 || p[0].Seq != 1 || p[2].Seq != 3 {
		t.Fatalf("pending = %+v", p)
	}
	l.handleAck(2, false)
	if p := l.pending(0); len(p) != 1 || p[0].Seq != 3 {
		t.Fatalf("после ack(2): %+v", p)
	}
	// переподключение: сервер уже сохранил всё до 3 — досылать нечего
	l.handleAck(3, true)
	if p := l.pending(0); len(p) != 0 {
		t.Fatalf("после ack(3): %+v", p)
	}
	l.Enqueue(protocol.TypeEvent, protocol.EventPayload{Kind: "k"})
	if p := l.pending(0); p[0].Seq != 4 {
		t.Fatalf("seq не должен сбрасываться: %+v", p)
	}

	// симулятор перезапущен (счётчик с 1), а сервер помнит seq 100
	l2 := NewLink("GH-01", "ws://x", "t", log, nil)
	l2.Enqueue(protocol.TypeEvent, protocol.EventPayload{Kind: "a"})
	l2.Enqueue(protocol.TypeEvent, protocol.EventPayload{Kind: "b"})
	l2.handleAck(100, true)
	p := l2.pending(0)
	if len(p) != 2 || p[0].Seq != 101 || p[1].Seq != 102 {
		t.Fatalf("очередь должна быть перенумерована: %+v", p)
	}
	l2.Enqueue(protocol.TypeEvent, protocol.EventPayload{Kind: "c"})
	if p := l2.pending(102); len(p) != 1 || p[0].Seq != 103 {
		t.Fatalf("pending = %+v", p)
	}

	// буфер ограничен
	l3 := NewLink("GH-01", "ws://x", "t", log, nil)
	l3.maxBuffer = 5
	for i := 0; i < 8; i++ {
		l3.Enqueue(protocol.TypeEvent, protocol.EventPayload{Kind: "k"})
	}
	if p := l3.pending(0); len(p) != 5 || p[0].Seq != 4 {
		t.Fatalf("буфер: %+v", p)
	}
}

func TestWSURL(t *testing.T) {
	cases := map[string]string{
		"http://localhost:8080":   "ws://localhost:8080/ws/device",
		"https://lab.example/gh/": "wss://lab.example/gh/ws/device",
	}
	for in, want := range cases {
		if got, err := wsURL(in); err != nil || got != want {
			t.Errorf("wsURL(%q) = %q, %v", in, got, err)
		}
	}
	if _, err := wsURL("ftp://x"); err == nil {
		t.Error("ожидалась ошибка схемы")
	}
}
