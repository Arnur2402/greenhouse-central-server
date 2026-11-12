package protocol

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
)

// Quality — достоверность измерения.
type Quality string

const (
	QualityValid       Quality = "VALID"
	QualityStale       Quality = "STALE"
	QualitySensorError Quality = "SENSOR_ERROR"
)

// Normalize приводит неизвестное значение quality к SENSOR_ERROR:
// непонятные данные нельзя показывать как настоящие.
func (q Quality) Normalize() Quality {
	switch q {
	case QualityValid, QualityStale, QualitySensorError:
		return q
	}
	return QualitySensorError
}

// FieldKind — вид поля телеметрии.
type FieldKind int

const (
	KindNumber FieldKind = iota
	KindBool
)

// FieldMeta — метаданные поля телеметрии.
type FieldMeta struct {
	Name  string    `json:"name"`
	Title string    `json:"title"`
	Unit  string    `json:"unit"`
	Scale float64   `json:"-"` // во сколько раз целое значение в протоколе больше физического
	Kind  FieldKind `json:"-"`
}

// Fields — все поля телеметрии в фиксированном порядке (так же идут колонки в БД и CSV).
var Fields = []FieldMeta{
	{Name: "temp_in", Title: "Температура внутри", Unit: "°C", Scale: 100},
	{Name: "rh_in", Title: "Влажность внутри", Unit: "%", Scale: 100},
	{Name: "temp_out", Title: "Температура снаружи", Unit: "°C", Scale: 100},
	{Name: "rh_out", Title: "Влажность снаружи", Unit: "%", Scale: 100},
	{Name: "co2", Title: "CO₂", Unit: "ppm", Scale: 1},
	{Name: "o2", Title: "O₂", Unit: "%", Scale: 100},
	{Name: "air_quality", Title: "Индекс качества воздуха", Unit: "", Scale: 1},
	{Name: "ppfd", Title: "Свет на уровне растения", Unit: "мкмоль/(м²·с)", Scale: 1},
	{Name: "r_fr", Title: "Отношение красный / дальний красный", Unit: "", Scale: 1000},
	{Name: "soil_moisture", Title: "Влажность субстрата", Unit: "%", Scale: 100},
	{Name: "soil_temp", Title: "Температура субстрата", Unit: "°C", Scale: 100},
	{Name: "soil_ph", Title: "pH субстрата", Unit: "pH", Scale: 1000},
	{Name: "soil_ec", Title: "EC субстрата", Unit: "мСм/см", Scale: 1000},
	{Name: "water_level", Title: "Уровень воды в баке", Unit: "%", Scale: 100},
	{Name: "leak", Title: "Протечка", Unit: "", Scale: 1, Kind: KindBool},
	{Name: "door_open", Title: "Фронтальная дверь открыта", Unit: "", Scale: 1, Kind: KindBool},
	{Name: "v_main", Title: "Напряжение шины 12 В", Unit: "В", Scale: 1000},
}

var fieldIndex = func() map[string]FieldMeta {
	m := make(map[string]FieldMeta, len(Fields))
	for _, f := range Fields {
		m[f.Name] = f
	}
	return m
}()

// Field возвращает метаданные поля по имени.
func Field(name string) (FieldMeta, bool) {
	f, ok := fieldIndex[name]
	return f, ok
}

// ToPhysical переводит целое значение протокола в физическую величину.
func (f FieldMeta) ToPhysical(raw int64) float64 { return float64(raw) / f.Scale }

// FromPhysical переводит физическую величину в целое значение протокола (с округлением).
func (f FieldMeta) FromPhysical(v float64) int64 { return int64(math.Round(v * f.Scale)) }

// ToPhysical — то же по имени поля.
func ToPhysical(name string, raw int64) (float64, error) {
	f, ok := Field(name)
	if !ok {
		return 0, fmt.Errorf("неизвестное поле телеметрии %q", name)
	}
	return f.ToPhysical(raw), nil
}

// FromPhysical — то же по имени поля.
func FromPhysical(name string, v float64) (int64, error) {
	f, ok := Field(name)
	if !ok {
		return 0, fmt.Errorf("неизвестное поле телеметрии %q", name)
	}
	return f.FromPhysical(v), nil
}

// Reading — одно измерение в протоколе: {"v": 2345, "q": "VALID"}.
// Для bool-полей v передаётся как true/false (при разборе принимается и 0/1).
type Reading struct {
	V    int64
	Q    Quality
	Bool bool // true → при сериализации v записывается как true/false
}

// Num создаёт числовое измерение из физической величины.
func Num(name string, physical float64, q Quality) Reading {
	f, _ := Field(name)
	if f.Scale == 0 {
		f.Scale = 1
	}
	return Reading{V: f.FromPhysical(physical), Q: q}
}

// Flag создаёт bool-измерение.
func Flag(v bool, q Quality) Reading {
	r := Reading{Q: q, Bool: true}
	if v {
		r.V = 1
	}
	return r
}

func (r Reading) MarshalJSON() ([]byte, error) {
	if r.Bool {
		return json.Marshal(struct {
			V bool    `json:"v"`
			Q Quality `json:"q"`
		}{r.V != 0, r.Q})
	}
	return json.Marshal(struct {
		V int64   `json:"v"`
		Q Quality `json:"q"`
	}{r.V, r.Q})
}

func (r *Reading) UnmarshalJSON(data []byte) error {
	var raw struct {
		V json.RawMessage `json:"v"`
		Q Quality         `json:"q"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	r.Q = raw.Q
	r.V, r.Bool = 0, false
	v := bytes.TrimSpace(raw.V)
	switch {
	case len(v) == 0 || bytes.Equal(v, []byte("null")):
		// значение отсутствует — допустимо только при плохом quality
		if r.Q == QualityValid {
			return fmt.Errorf("измерение с quality VALID без значения")
		}
	case bytes.Equal(v, []byte("true")):
		r.V, r.Bool = 1, true
	case bytes.Equal(v, []byte("false")):
		r.Bool = true
	default:
		var f float64
		if err := json.Unmarshal(v, &f); err != nil {
			return fmt.Errorf("значение измерения: %w", err)
		}
		r.V = int64(math.Round(f))
	}
	return nil
}

// TelemetryPayload — кадр телеметрии: имя поля → измерение.
type TelemetryPayload map[string]Reading

// PhysicalValue — измерение в физических единицах для БД, REST и live.
// Value: float64 для чисел, bool для флагов, nil — если quality не VALID.
type PhysicalValue struct {
	Value   any     `json:"value"`
	Quality Quality `json:"quality"`
}

// Physical переводит кадр в физические величины. Неизвестные поля пропускаются.
// Значение с quality ≠ VALID заменяется на nil: его нельзя показывать как настоящее.
func (p TelemetryPayload) Physical() map[string]PhysicalValue {
	out := make(map[string]PhysicalValue, len(p))
	for name, r := range p {
		f, ok := Field(name)
		if !ok {
			continue
		}
		pv := PhysicalValue{Quality: r.Q.Normalize()}
		if pv.Quality == QualityValid {
			if f.Kind == KindBool {
				pv.Value = r.V != 0
			} else {
				pv.Value = f.ToPhysical(r.V)
			}
		}
		out[name] = pv
	}
	return out
}
