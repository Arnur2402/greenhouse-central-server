package protocol

import (
	"encoding/json"
	"errors"
	"math"
	"testing"
)

func TestScaleConversion(t *testing.T) {
	cases := []struct {
		field string
		raw   int64
		want  float64
	}{
		{"temp_in", 2345, 23.45},
		{"temp_out", -512, -5.12},
		{"rh_in", 6550, 65.5},
		{"co2", 812, 812},
		{"o2", 2090, 20.9},
		{"ppfd", 430, 430},
		{"r_fr", 1250, 1.25},
		{"soil_moisture", 4275, 42.75},
		{"soil_ph", 6230, 6.23},
		{"soil_ec", 1480, 1.48},
		{"water_level", 10000, 100},
		{"v_main", 12050, 12.05},
	}
	for _, c := range cases {
		got, err := ToPhysical(c.field, c.raw)
		if err != nil {
			t.Fatalf("%s: %v", c.field, err)
		}
		if math.Abs(got-c.want) > 1e-9 {
			t.Errorf("ToPhysical(%s, %d) = %v, want %v", c.field, c.raw, got, c.want)
		}
		back, err := FromPhysical(c.field, c.want)
		if err != nil {
			t.Fatal(err)
		}
		if back != c.raw {
			t.Errorf("FromPhysical(%s, %v) = %d, want %d", c.field, c.want, back, c.raw)
		}
	}
	if _, err := ToPhysical("nope", 1); err == nil {
		t.Error("ожидалась ошибка для неизвестного поля")
	}
}

func TestFieldsTable(t *testing.T) {
	if len(Fields) != 17 {
		t.Fatalf("полей %d, в ТЗ 17", len(Fields))
	}
	seen := map[string]bool{}
	for _, f := range Fields {
		if seen[f.Name] {
			t.Errorf("поле %s повторяется", f.Name)
		}
		seen[f.Name] = true
		if f.Scale <= 0 {
			t.Errorf("поле %s: масштаб %v", f.Name, f.Scale)
		}
	}
}

func TestReadingJSON(t *testing.T) {
	in := `{"temp_in":{"v":2345,"q":"VALID"},"leak":{"v":true,"q":"VALID"},"door_open":{"v":0,"q":"VALID"},` +
		`"co2":{"v":0,"q":"SENSOR_ERROR"},"ppfd":{"q":"STALE"},"rh_in":{"v":6550,"q":"WEIRD"},"unknown":{"v":1,"q":"VALID"}}`
	var p TelemetryPayload
	if err := json.Unmarshal([]byte(in), &p); err != nil {
		t.Fatal(err)
	}
	phys := p.Physical()
	if v := phys["temp_in"]; v.Value != 23.45 || v.Quality != QualityValid {
		t.Errorf("temp_in = %+v", v)
	}
	if v := phys["leak"]; v.Value != true {
		t.Errorf("leak = %+v", v)
	}
	if v := phys["door_open"]; v.Value != false {
		t.Errorf("door_open = %+v", v)
	}
	if v := phys["co2"]; v.Value != nil || v.Quality != QualitySensorError {
		t.Errorf("co2 с плохим quality должен быть без значения: %+v", v)
	}
	if v := phys["ppfd"]; v.Value != nil || v.Quality != QualityStale {
		t.Errorf("ppfd = %+v", v)
	}
	if v := phys["rh_in"]; v.Value != nil || v.Quality != QualitySensorError {
		t.Errorf("неизвестный quality должен стать SENSOR_ERROR: %+v", v)
	}
	if _, ok := phys["unknown"]; ok {
		t.Error("неизвестное поле должно пропускаться")
	}

	// VALID без значения — ошибка
	if err := json.Unmarshal([]byte(`{"temp_in":{"q":"VALID"}}`), &p); err == nil {
		t.Error("ожидалась ошибка: VALID без значения")
	}

	// сериализация: bool → true/false, число → целое
	out, err := json.Marshal(TelemetryPayload{
		"leak":    Flag(true, QualityValid),
		"temp_in": Num("temp_in", 23.456, QualityValid),
	})
	if err != nil {
		t.Fatal(err)
	}
	if string(out) != `{"leak":{"v":true,"q":"VALID"},"temp_in":{"v":2346,"q":"VALID"}}` {
		t.Errorf("marshal = %s", out)
	}
}

func TestEnvelope(t *testing.T) {
	e, err := NewEnvelope(TypeAck, 0, 1731400000000, AckPayload{UpToSeq: 1234})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(e)
	if string(b) != `{"type":"ack","ts":1731400000000,"payload":{"up_to_seq":1234}}` {
		t.Errorf("envelope = %s", b)
	}
	var back Envelope
	if err := json.Unmarshal(b, &back); err != nil {
		t.Fatal(err)
	}
	var ack AckPayload
	if err := back.Decode(&ack); err != nil || ack.UpToSeq != 1234 {
		t.Errorf("ack = %+v, err = %v", ack, err)
	}
	if err := (Envelope{Type: TypeState}).Decode(&ack); !errors.Is(err, ErrInvalid) {
		t.Errorf("пустой payload: err = %v", err)
	}
	if !Durable(TypeTelemetry) || Durable(TypeHello) || Durable(TypePing) {
		t.Error("Durable")
	}
}

func TestValidation(t *testing.T) {
	ok := []struct {
		ch string
		v  int64
	}{{ChannelLightW, 0}, {ChannelLightFR, 1000}, {ChannelFanMain, 500}, {ChannelPumpIrr, 1}}
	for _, c := range ok {
		if err := ValidateChannelValue(c.ch, c.v); err != nil {
			t.Errorf("%s=%d: %v", c.ch, c.v, err)
		}
	}
	bad := []struct {
		ch string
		v  int64
	}{{ChannelLightW, 1001}, {ChannelLightW, -1}, {ChannelPumpIrr, 2}, {"HEATER", 1}}
	for _, c := range bad {
		if err := ValidateChannelValue(c.ch, c.v); err == nil {
			t.Errorf("%s=%d: ожидалась ошибка", c.ch, c.v)
		}
	}
	if !ValidMode(ModeAuto) || ValidMode("TURBO") {
		t.Error("ValidMode")
	}
	if !ValidAlarmCode(AlarmLeak) || ValidAlarmCode("FIRE") {
		t.Error("ValidAlarmCode")
	}
	if !ValidSeverity(SeverityCritical) || ValidSeverity("INFO") {
		t.Error("ValidSeverity")
	}
}
