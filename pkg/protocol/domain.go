package protocol

import "fmt"

// Исполнительные каналы.
const (
	ChannelLightW  = "LIGHT_W"
	ChannelLightR  = "LIGHT_R"
	ChannelLightB  = "LIGHT_B"
	ChannelLightFR = "LIGHT_FR"
	ChannelFanMain = "FAN_MAIN"
	ChannelPumpIrr = "PUMP_IRR"
)

// ChannelMeta — допустимый диапазон команды канала.
type ChannelMeta struct {
	ID    string `json:"id"`
	Title string `json:"title"`
	Min   int64  `json:"min"`
	Max   int64  `json:"max"`
}

// Channels — все каналы базовой комплектации.
var Channels = []ChannelMeta{
	{ID: ChannelLightW, Title: "Белый свет 5000 K", Min: 0, Max: 1000},
	{ID: ChannelLightR, Title: "Красный свет 660 нм", Min: 0, Max: 1000},
	{ID: ChannelLightB, Title: "Синий свет 450 нм", Min: 0, Max: 1000},
	{ID: ChannelLightFR, Title: "Дальний красный 730 нм", Min: 0, Max: 1000},
	{ID: ChannelFanMain, Title: "Вентилятор", Min: 0, Max: 1000},
	{ID: ChannelPumpIrr, Title: "Насос полива", Min: 0, Max: 1},
}

// Channel возвращает метаданные канала по ID.
func Channel(id string) (ChannelMeta, bool) {
	for _, c := range Channels {
		if c.ID == id {
			return c, true
		}
	}
	return ChannelMeta{}, false
}

// ValidateChannelValue проверяет, что канал существует и значение в его диапазоне.
func ValidateChannelValue(id string, value int64) error {
	c, ok := Channel(id)
	if !ok {
		return fmt.Errorf("неизвестный канал %q", id)
	}
	if value < c.Min || value > c.Max {
		return fmt.Errorf("значение %d вне диапазона %d…%d канала %s", value, c.Min, c.Max, id)
	}
	return nil
}

// Режимы теплицы.
const (
	ModeIdle       = "IDLE"
	ModeManual     = "MANUAL"
	ModeAuto       = "AUTO"
	ModeExperiment = "EXPERIMENT"
	ModeService    = "SERVICE"
	ModeAlarm      = "ALARM"
)

var Modes = []string{ModeIdle, ModeManual, ModeAuto, ModeExperiment, ModeService, ModeAlarm}

func ValidMode(m string) bool { return contains(Modes, m) }

// Коды аварий.
const (
	AlarmLeak          = "LEAK"
	AlarmLowWater      = "LOW_WATER"
	AlarmBrownout      = "BROWNOUT"
	AlarmSensorError   = "SENSOR_ERROR"
	AlarmConfigError   = "CONFIG_ERROR"
	AlarmWatchdogReset = "WATCHDOG_RESET"
	AlarmDeviceOffline = "DEVICE_OFFLINE" // создаёт только сервер
)

var AlarmCodes = []string{
	AlarmLeak, AlarmLowWater, AlarmBrownout, AlarmSensorError,
	AlarmConfigError, AlarmWatchdogReset, AlarmDeviceOffline,
}

func ValidAlarmCode(c string) bool { return contains(AlarmCodes, c) }

// Severity аварии.
const (
	SeverityWarning  = "WARNING"
	SeverityCritical = "CRITICAL"
)

func ValidSeverity(s string) bool { return s == SeverityWarning || s == SeverityCritical }

func contains(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}
