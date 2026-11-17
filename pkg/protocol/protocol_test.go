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

	// испорченные измерения не ломают кадр: каждое становится SENSOR_ERROR, остальные поля живы
	bad := `{"temp_in":{"q":"VALID"},"rh_in":{"v":"abc","q":"VALID"},"co2":{"v":1e300,"q":"VALID"},` +
		`"o2":7,"ppfd":{"v":-5,"q":"VALID"},"rh_out":{"v":15000,"q":"VALID"},"leak":{"v":2,"q":"VALID"},` +
		`"water_level":{"v":5000,"q":"VALID"}}`
	p = nil
	if err := json.Unmarshal([]byte(bad), &p); err != nil {
		t.Fatalf("кадр с битыми полями должен разбираться: %v", err)
	}
	phys = p.Physical()
	for _, name := range []string{"temp_in", "rh_in", "co2", "o2", "ppfd", "rh_out", "leak"} {
		if v := phys[name]; v.Value != nil || v.Quality != QualitySensorError {
			t.Errorf("%s = %+v, ожидался SENSOR_ERROR без значения", name, v)
		}
	}
	if v := phys["water_level"]; v.Value != 50.0 || v.Quality != QualityValid {
		t.Errorf("water_level = %+v", v)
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

func TestVPD(t *testing.T) {
	// 25 °C, 60 %: давление насыщения ≈ 3.168 кПа, VPD ≈ 1.267 кПа
	if v := VPD(25, 60); math.Abs(v-1.267) > 0.005 {
		t.Errorf("VPD(25, 60) = %.4f", v)
	}
	if v := VPD(20, 100); v != 0 {
		t.Errorf("VPD при 100 %% = %v", v)
	}
	d := Derive(map[string]PhysicalValue{
		"temp_in": {Value: 25.0, Quality: QualityValid},
		"rh_in":   {Value: 60.0, Quality: QualityValid},
	})
	if v := d["vpd"]; v.Quality != QualityValid || math.Abs(v.Value.(float64)-1.267) > 0.005 {
		t.Errorf("vpd = %+v", v)
	}
	d = Derive(map[string]PhysicalValue{
		"temp_in": {Value: 25.0, Quality: QualityValid},
		"rh_in":   {Quality: QualityStale},
	})
	if v := d["vpd"]; v.Value != nil || v.Quality != QualityStale {
		t.Errorf("vpd без влажности = %+v", v)
	}
	if Derive(map[string]PhysicalValue{"ppfd": {Value: 1.0, Quality: QualityValid}}) != nil {
		t.Error("без температуры и влажности VPD не вычисляется")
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
