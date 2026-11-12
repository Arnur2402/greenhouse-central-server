package simulator

import (
	"fmt"
	"math"
	"math/rand"
	"sync"

	"central-server/pkg/protocol"
)

// Пороги и константы модели. Время модели — «симулированные секунды».
const (
	lowWaterOn     = 15.0    // %, ниже — авария LOW_WATER и запрет насоса
	lowWaterOff    = 20.0    // %, выше — авария снимается
	pumpMaxRuntime = 600.0   // с, максимальное непрерывное время работы насоса
	refillAfter    = 90 * 60 // с низкого уровня до автоматической доливки бака
	soilPumpOn     = 35.0    // %, AUTO: включить полив
	soilPumpOff    = 55.0    // %, AUTO: выключить полив
	rampPerSecond  = 300.0   // ‰ за реальную секунду: плавное изменение света и вентилятора
	maxLightFlux   = 850.0   // мкмоль/(м²·с) при всех каналах на 1000
)

var rampChannels = []string{
	protocol.ChannelLightW, protocol.ChannelLightR, protocol.ChannelLightB,
	protocol.ChannelLightFR, protocol.ChannelFanMain,
}

// поля, у которых симулятор может изобразить отказ датчика
var faultyFields = []string{"temp_in", "rh_in", "co2", "soil_moisture", "ppfd", "soil_ph"}

// Model — упрощённая физика одной теплицы и её локальная автоматика
// (то, что в настоящей системе делают Arduino и backend на Pi).
// Это не модель роста растения: её задача — правдоподобные данные для проверки сервера.
type Model struct {
	mu    sync.Mutex
	rng   *rand.Rand
	scale float64                       // во сколько раз время модели быстрее реального
	emit  func(typ string, payload any) // отправка сообщения серверу

	clock    float64 // симулированные секунды от полуночи
	tempIn   float64
	rhIn     float64
	tempOut  float64
	rhOut    float64
	co2      float64
	soil     float64
	soilTemp float64
	water    float64
	ph       float64
	ec       float64

	mode     string
	prevMode string             // режим до ALARM
	req      map[string]int64   // requested
	conf     map[string]float64 // confirmed (дробное из-за плавного изменения)

	leak      bool
	door      bool
	lowWater  bool
	brownout  bool
	sensorErr string // поле с отказавшим датчиком, "" — все исправны
	fanAuto   bool   // состояние гистерезиса вентилятора в AUTO

	pumpRun     float64 // сколько насос работает непрерывно
	lowWaterFor float64
	leakUntil   float64 // момент clock, когда случайный отказ пройдёт; 0 — нет
	sensorUntil float64
	doorUntil   float64

	faultRate float64 // вероятность случайного отказа за реальную секунду
	lastState string
}

// NewModel создаёт теплицу. index разводит начальные условия разных теплиц.
func NewModel(index int, seed int64, scale, faultRate float64, emit func(string, any)) *Model {
	rng := rand.New(rand.NewSource(seed + int64(index)*7919))
	if scale <= 0 {
		scale = 60
	}
	if emit == nil {
		emit = func(string, any) {}
	}
	m := &Model{
		rng: rng, scale: scale, emit: emit, faultRate: faultRate,
		clock:    8 * 3600,
		tempIn:   23 + rng.Float64()*3,
		rhIn:     55 + rng.Float64()*10,
		co2:      430 + rng.Float64()*60,
		soil:     40 + rng.Float64()*18,
		soilTemp: 21 + rng.Float64()*2,
		water:    60 + rng.Float64()*40,
		ph:       6.0 + rng.Float64()*0.4,
		ec:       1.3 + rng.Float64()*0.3,
		mode:     protocol.ModeAuto,
		prevMode: protocol.ModeAuto,
		req:      map[string]int64{},
		conf:     map[string]float64{},
	}
	for _, c := range protocol.Channels {
		m.req[c.ID] = 0
		m.conf[c.ID] = 0
	}
	m.outside()
	return m
}

// ---- шаг модели ----

// Step продвигает модель на dtReal реальных секунд.
func (m *Model) Step(dtReal float64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	dt := dtReal * m.scale
	m.randomFaults(dtReal)
	m.control(dt)
	m.ramp(dtReal)
	for left := dt; left > 0; left -= 30 {
		m.advance(math.Min(left, 30))
	}
	m.emitStateIfChanged()
}

func (m *Model) hour() float64 { return math.Mod(m.clock/3600, 24) }

func (m *Model) outside() {
	daily := math.Sin(2 * math.Pi * (m.hour() - 9) / 24) // максимум в 15:00
	m.tempOut = 22 + 4*daily
	m.rhOut = 45 - 12*daily
}

// lightFlux — фотонный поток от светильника по подтверждённым значениям каналов.
func (m *Model) lightFlux() float64 {
	return (0.45*m.conf[protocol.ChannelLightW] + 0.25*m.conf[protocol.ChannelLightR] +
		0.12*m.conf[protocol.ChannelLightB] + 0.03*m.conf[protocol.ChannelLightFR]) * maxLightFlux / 850
}

func (m *Model) pumpOn() bool { return m.conf[protocol.ChannelPumpIrr] >= 0.5 }

// advance — физика за dt симулированных секунд.
func (m *Model) advance(dt float64) {
	m.clock += dt
	m.outside()
	light := m.lightFlux() / maxLightFlux
	fan := m.conf[protocol.ChannelFanMain] / 1000
	exchange := 1 + 4*fan // воздухообмен с улицей
	if m.door {
		exchange += 3
	}
	approach := func(cur, target, tau float64) float64 {
		return cur + (target-cur)*(1-math.Exp(-dt*exchange/tau))
	}
	m.tempIn = approach(m.tempIn, m.tempOut+8*light/exchange, 1800)
	m.rhIn = approach(m.rhIn, math.Min(98, m.rhOut+(15+0.2*m.soil)/exchange), 1200)
	m.co2 = approach(m.co2, 420+(150*(1-light)-80*light)/exchange, 900)
	m.soilTemp += (m.tempIn - 1 - m.soilTemp) * (1 - math.Exp(-dt/5400))

	m.soil -= dt * 0.0010 * (1 + light) // испарение и потребление растением
	if m.pumpOn() {
		m.soil += dt * 0.04
		m.water -= dt * 0.004
		m.pumpRun += dt
	}
	m.soil = clamp(m.soil, 0, 100)
	m.water = clamp(m.water, 0, 100)
	m.ph = clamp(m.ph+m.rng.NormFloat64()*0.0004*math.Sqrt(dt), 5.8, 6.6)
	m.ec = clamp(m.ec+m.rng.NormFloat64()*0.0004*math.Sqrt(dt), 1.1, 1.8)
}

// control — блокировки и локальная автоматика (dt — симулированные секунды).
func (m *Model) control(dt float64) {
	// случайные отказы проходят сами
	if m.leakUntil > 0 && m.clock >= m.leakUntil {
		m.leakUntil = 0
		m.setLeak(false)
	}
	if m.sensorUntil > 0 && m.clock >= m.sensorUntil {
		m.sensorUntil = 0
		m.setSensorError("")
	}
	if m.doorUntil > 0 && m.clock >= m.doorUntil {
		m.doorUntil = 0
		m.setDoor(false)
	}

	// уровень воды
	if !m.lowWater && m.water < lowWaterOn {
		m.lowWater = true
		m.alarm(protocol.AlarmLowWater, protocol.SeverityWarning, true,
			fmt.Sprintf("уровень воды в баке %.0f %%", m.water))
	} else if m.lowWater && m.water > lowWaterOff {
		m.lowWater = false
		m.alarm(protocol.AlarmLowWater, "", false, "")
	}
	if m.lowWater {
		if m.lowWaterFor += dt; m.lowWaterFor > refillAfter {
			m.refill()
		}
	} else {
		m.lowWaterFor = 0
	}

	// блокировки насоса действуют в любом режиме
	if m.pumpOn() {
		switch {
		case m.leak:
			m.setPump(false, "leak")
		case m.lowWater:
			m.setPump(false, "low_water")
		case m.pumpRun > pumpMaxRuntime:
			m.setPump(false, "max_runtime")
		}
	}

	switch m.mode {
	case protocol.ModeAuto, protocol.ModeExperiment:
		m.auto()
	case protocol.ModeIdle:
		for _, ch := range rampChannels {
			m.req[ch] = 0
		}
		m.setPump(false, "idle")
	}
}

// auto — расписание света, вентиляция и полив с гистерезисом.
func (m *Model) auto() {
	if h := m.hour(); h >= 6 && h < 22 {
		m.req[protocol.ChannelLightW], m.req[protocol.ChannelLightR] = 700, 600
		m.req[protocol.ChannelLightB], m.req[protocol.ChannelLightFR] = 400, 150
	} else {
		for _, ch := range rampChannels[:4] {
			m.req[ch] = 0
		}
	}

	if m.sensorErr == "temp_in" || m.sensorErr == "rh_in" {
		m.req[protocol.ChannelFanMain] = 400 // деградированный режим без климатических датчиков
	} else {
		if m.tempIn > 27 || m.rhIn > 75 {
			m.fanAuto = true
		} else if m.tempIn < 25 && m.rhIn < 65 {
			m.fanAuto = false
		}
		m.req[protocol.ChannelFanMain] = 0
		if m.fanAuto {
			m.req[protocol.ChannelFanMain] = 700
		}
	}

	switch {
	case m.pumpOn() && m.soil >= soilPumpOff:
		m.setPump(false, "auto")
	case !m.pumpOn() && m.soil < soilPumpOn && !m.leak && !m.lowWater && m.sensorErr != "soil_moisture":
		m.setPump(true, "auto")
	}
}

// ramp плавно подводит confirmed к requested.
func (m *Model) ramp(dtReal float64) {
	step := rampPerSecond * dtReal
	for _, ch := range rampChannels {
		target := float64(m.req[ch])
		if m.brownout && ch != protocol.ChannelFanMain {
			target = 0 // при просадке питания мощный свет отключается, запрос остаётся
		}
		cur := m.conf[ch]
		switch {
		case math.Abs(target-cur) <= step:
			cur = target
		case target > cur:
			cur += step
		default:
			cur -= step
		}
		m.conf[ch] = cur
	}
}

func (m *Model) randomFaults(dtReal float64) {
	if m.faultRate <= 0 {
		return
	}
	if m.rng.Float64() < m.faultRate*dtReal {
		if m.rng.Float64() < 0.4 {
			if !m.leak {
				m.setLeak(true)
				m.leakUntil = m.clock + (30+m.rng.Float64()*30)*m.scale
			}
		} else if m.sensorErr == "" {
			m.setSensorError(faultyFields[m.rng.Intn(len(faultyFields))])
			m.sensorUntil = m.clock + (40+m.rng.Float64()*50)*m.scale
		}
	}
	if !m.door && m.rng.Float64() < m.faultRate*dtReal {
		m.setDoor(true)
		m.doorUntil = m.clock + (15+m.rng.Float64()*25)*m.scale
	}
}

// ---- изменения состояния (вызываются под m.mu) ----

func (m *Model) alarm(code, severity string, active bool, message string) {
	m.emit(protocol.TypeAlarm, protocol.AlarmPayload{Code: code, Severity: severity, Active: active, Message: message})
}

func (m *Model) event(kind string, data map[string]any) {
	p := protocol.EventPayload{Kind: kind}
	if data != nil {
		b, _ := jsonMarshal(data)
		p.Data = b
	}
	m.emit(protocol.TypeEvent, p)
}

func (m *Model) setPump(on bool, reason string) {
	if on == m.pumpOn() {
		if !on {
			m.req[protocol.ChannelPumpIrr] = 0
		}
		return
	}
	kind := "pump_stop"
	m.req[protocol.ChannelPumpIrr], m.conf[protocol.ChannelPumpIrr] = 0, 0
	if on {
		kind = "pump_start"
		m.req[protocol.ChannelPumpIrr], m.conf[protocol.ChannelPumpIrr] = 1, 1
	}
	m.pumpRun = 0
	m.event(kind, map[string]any{"reason": reason})
}

func (m *Model) setMode(mode string) {
	if mode == m.mode {
		return
	}
	if mode == protocol.ModeAlarm {
		m.prevMode = m.mode
	}
	m.event("mode_change", map[string]any{"from": m.mode, "to": mode})
	m.mode = mode
}

func (m *Model) setLeak(on bool) {
	if on == m.leak {
		return
	}
	m.leak = on
	if on {
		m.alarm(protocol.AlarmLeak, protocol.SeverityCritical, true, "сработал датчик протечки, полив заблокирован")
		m.setPump(false, "leak")
		m.setMode(protocol.ModeAlarm)
	} else {
		m.alarm(protocol.AlarmLeak, "", false, "")
		m.setMode(m.prevMode)
	}
}

func (m *Model) setSensorError(field string) {
	if field == m.sensorErr {
		return
	}
	m.sensorErr = field
	if field != "" {
		m.alarm(protocol.AlarmSensorError, protocol.SeverityWarning, true, "нет данных от датчика "+field)
	} else {
		m.alarm(protocol.AlarmSensorError, "", false, "")
	}
}

func (m *Model) setDoor(open bool) {
	if open == m.door {
		return
	}
	m.door = open
	if open {
		m.event("door_open", nil)
	} else {
		m.event("door_close", nil)
	}
}

func (m *Model) setBrownout(on bool) {
	if on == m.brownout {
		return
	}
	m.brownout = on
	if on {
		m.alarm(protocol.AlarmBrownout, protocol.SeverityWarning, true, "просадка напряжения шины 12 В")
		m.setPump(false, "brownout")
	} else {
		m.alarm(protocol.AlarmBrownout, "", false, "")
	}
}

func (m *Model) refill() {
	m.water = 100
	m.lowWaterFor = 0
	m.event("tank_refill", nil)
}

// ---- управление отказами снаружи (флаги и HTTP симулятора) ----

func (m *Model) locked(fn func()) {
	m.mu.Lock()
	defer m.mu.Unlock()
	fn()
	m.emitStateIfChanged()
}

func (m *Model) SetLeak(on bool)        { m.locked(func() { m.leakUntil = 0; m.setLeak(on) }) }
func (m *Model) SetDoor(open bool)      { m.locked(func() { m.doorUntil = 0; m.setDoor(open) }) }
func (m *Model) SetBrownout(on bool)    { m.locked(func() { m.setBrownout(on) }) }
func (m *Model) Refill()                { m.locked(m.refill) }
func (m *Model) SetWater(level float64) { m.locked(func() { m.water = clamp(level, 0, 100) }) }

// SetSensorError изображает отказ датчика поля field; "" — датчики исправны.
func (m *Model) SetSensorError(field string) error {
	if field != "" {
		if f, ok := protocol.Field(field); !ok || f.Kind == protocol.KindBool {
			return fmt.Errorf("нет числового поля %q", field)
		}
	}
	m.locked(func() { m.sensorUntil = 0; m.setSensorError(field) })
	return nil
}

// ---- сообщения ----

// state собирает текущее состояние (под m.mu).
func (m *Model) state() protocol.StatePayload {
	p := protocol.StatePayload{Mode: m.mode, Channels: map[string]protocol.ChannelState{}}
	for _, c := range protocol.Channels {
		p.Channels[c.ID] = protocol.ChannelState{Requested: m.req[c.ID], Confirmed: int64(math.Round(m.conf[c.ID]))}
	}
	return p
}

func (m *Model) emitStateIfChanged() {
	st := m.state()
	key := fmt.Sprint(st)
	if key == m.lastState {
		return
	}
	m.lastState = key
	m.emit(protocol.TypeState, st)
}

// EmitState отправляет текущее состояние, даже если оно не менялось.
func (m *Model) EmitState() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.lastState = ""
	m.emitStateIfChanged()
}

// State возвращает текущее состояние.
func (m *Model) State() protocol.StatePayload {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.state()
}

// Telemetry возвращает кадр телеметрии с небольшим шумом у всех значений.
func (m *Model) Telemetry() protocol.TelemetryPayload {
	m.mu.Lock()
	defer m.mu.Unlock()
	p := protocol.TelemetryPayload{}
	num := func(name string, v, sigma, lo, hi float64) {
		if m.sensorErr == name {
			p[name] = protocol.Reading{Q: protocol.QualitySensorError}
			return
		}
		p[name] = protocol.Num(name, clamp(v+m.rng.NormFloat64()*sigma, lo, hi), protocol.QualityValid)
	}
	flux := m.lightFlux()
	num("temp_in", m.tempIn, 0.05, -40, 80)
	num("rh_in", m.rhIn, 0.3, 0, 100)
	num("temp_out", m.tempOut, 0.05, -40, 80)
	num("rh_out", m.rhOut, 0.3, 0, 100)
	num("co2", m.co2, 4, 0, 10000)
	num("o2", 20.9-(m.co2-420)/10000, 0.01, 0, 100)
	num("air_quality", 40+0.05*(m.co2-420), 1, 0, 500)
	num("ppfd", flux, flux*0.01, 0, 3000)
	num("soil_moisture", m.soil, 0.15, 0, 100)
	num("soil_temp", m.soilTemp, 0.03, -40, 80)
	num("soil_ph", m.ph, 0.005, 0, 14)
	num("soil_ec", m.ec, 0.005, 0, 20)
	num("water_level", m.water, 0.1, 0, 100)

	// R/FR: в темноте отношение не определено — датчик не обновляет значение
	red := 0.25*m.conf[protocol.ChannelLightR] + 0.12*m.conf[protocol.ChannelLightW]
	far := 0.20*m.conf[protocol.ChannelLightFR] + 0.015*m.conf[protocol.ChannelLightW]
	if flux < 5 || far < 1 {
		p["r_fr"] = protocol.Reading{Q: protocol.QualityStale}
	} else {
		num("r_fr", red/far, 0.02, 0, 60)
	}

	vMain := 12.05 - 0.1*flux/maxLightFlux
	if m.pumpOn() {
		vMain -= 0.15
	}
	if m.brownout {
		vMain = 10.4
	}
	num("v_main", vMain, 0.01, 0, 30)
	p["leak"] = protocol.Flag(m.leak, protocol.QualityValid)
	p["door_open"] = protocol.Flag(m.door, protocol.QualityValid)
	return p
}

// Command выполняет команду сервера: отвечает command_result и при изменении отправляет state.
// Окончательная проверка команды — здесь, как в настоящей теплице.
func (m *Model) Command(c protocol.CommandPayload) {
	m.mu.Lock()
	defer m.mu.Unlock()
	// после любой команды — даже отклонённой — теплица сообщает своё состояние:
	// так сервер узнаёт настоящие requested/confirmed
	defer func() {
		m.lastState = ""
		m.emitStateIfChanged()
	}()
	reject := func(reason string) {
		m.emit(protocol.TypeCommandResult, protocol.CommandResultPayload{
			CommandID: c.CommandID, Status: protocol.ResultRejected, Reason: reason,
		})
	}
	applied := func(value int64) {
		m.emit(protocol.TypeCommandResult, protocol.CommandResultPayload{
			CommandID: c.CommandID, Status: protocol.ResultApplied, ConfirmedValue: &value,
		})
	}

	if c.Channel == "" { // смена режима
		switch {
		case !protocol.ValidMode(c.Mode):
			reject("неизвестный режим " + c.Mode)
		case c.Mode == protocol.ModeAlarm:
			reject("режим ALARM включает только сама теплица")
		case m.mode == protocol.ModeAlarm:
			reject("активна авария: смена режима запрещена")
		default:
			applied(0)
			m.setMode(c.Mode)
		}
		return
	}

	if err := protocol.ValidateChannelValue(c.Channel, c.Value); err != nil {
		reject(err.Error())
		return
	}
	switch m.mode {
	case protocol.ModeManual, protocol.ModeService:
	case protocol.ModeAlarm:
		reject("активна авария: ручное управление запрещено")
		return
	default:
		reject("режим " + m.mode + ": ручные команды отклоняются, переключите теплицу в MANUAL")
		return
	}
	if c.Channel == protocol.ChannelPumpIrr {
		if c.Value == 1 && m.leak {
			reject("протечка: насос заблокирован")
			return
		}
		if c.Value == 1 && m.lowWater {
			reject("низкий уровень воды: насос заблокирован")
			return
		}
		applied(c.Value)
		m.setPump(c.Value == 1, "manual")
	} else {
		applied(c.Value)
		m.req[c.Channel] = c.Value
	}
}

func clamp(v, lo, hi float64) float64 { return math.Max(lo, math.Min(hi, v)) }
