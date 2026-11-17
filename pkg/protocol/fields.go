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

// worse возвращает менее достоверное из двух значений quality.
func worse(a, b Quality) Quality {
	rank := func(q Quality) int {
		switch q {
		case QualityValid:
			return 0
		case QualityStale:
			return 1
		}
		return 2
	}
	if rank(b) > rank(a) {
		return b
	}
	return a
}

// FieldKind — вид поля телеметрии.
type FieldKind int

const (
	KindNumber FieldKind = iota
	KindBool
)

// FieldMeta — метаданные поля телеметрии.
// Min/Max — физически правдоподобный диапазон: значение вне его сервер считает ошибкой датчика.
type FieldMeta struct {
	Name  string    `json:"name"`
	Title string    `json:"title"`
	Unit  string    `json:"unit"`
	Min   float64   `json:"min"`
	Max   float64   `json:"max"`
	Scale float64   `json:"-"` // во сколько раз целое значение в протоколе больше физического
	Kind  FieldKind `json:"-"`
}

// Fields — все поля телеметрии в фиксированном порядке (так же идут колонки в БД и CSV).
var Fields = []FieldMeta{
	{Name: "temp_in", Title: "Температура внутри", Unit: "°C", Scale: 100, Min: -40, Max: 85},
	{Name: "rh_in", Title: "Влажность внутри", Unit: "%", Scale: 100, Min: 0, Max: 100},
	{Name: "temp_out", Title: "Температура снаружи", Unit: "°C", Scale: 100, Min: -40, Max: 85},
	{Name: "rh_out", Title: "Влажность снаружи", Unit: "%", Scale: 100, Min: 0, Max: 100},
	{Name: "co2", Title: "CO₂", Unit: "ppm", Scale: 1, Min: 0, Max: 50000},
	{Name: "o2", Title: "O₂", Unit: "%", Scale: 100, Min: 0, Max: 100},
	{Name: "air_quality", Title: "Индекс качества воздуха", Unit: "", Scale: 1, Min: 0, Max: 65535},
	{Name: "ppfd", Title: "Свет на уровне растения", Unit: "мкмоль/(м²·с)", Scale: 1, Min: 0, Max: 3000},
	{Name: "r_fr", Title: "Отношение красный / дальний красный", Unit: "", Scale: 1000, Min: 0, Max: 65.535},
	{Name: "soil_moisture", Title: "Влажность субстрата", Unit: "%", Scale: 100, Min: 0, Max: 100},
	{Name: "soil_temp", Title: "Температура субстрата", Unit: "°C", Scale: 100, Min: -40, Max: 85},
	{Name: "soil_ph", Title: "pH субстрата", Unit: "pH", Scale: 1000, Min: 0, Max: 14},
	{Name: "soil_ec", Title: "EC субстрата", Unit: "мСм/см", Scale: 1000, Min: 0, Max: 50},
	{Name: "water_level", Title: "Уровень воды в баке", Unit: "%", Scale: 100, Min: 0, Max: 100},
	{Name: "leak", Title: "Протечка", Unit: "", Scale: 1, Min: 0, Max: 1, Kind: KindBool},
	{Name: "door_open", Title: "Фронтальная дверь открыта", Unit: "", Scale: 1, Min: 0, Max: 1, Kind: KindBool},
	{Name: "v_main", Title: "Напряжение шины 12 В", Unit: "В", Scale: 1000, Min: 0, Max: 30},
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

// InRange сообщает, правдоподобна ли физическая величина для этого поля.
func (f FieldMeta) InRange(v float64) bool { return v >= f.Min && v <= f.Max }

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

// maxRaw — предел целого значения в протоколе: больше не бывает ни у одного поля,
// а float64 ещё точно представляет такие целые.
const maxRaw = 1 << 40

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

// UnmarshalJSON никогда не возвращает ошибку: испорченное измерение становится SENSOR_ERROR.
// Так одно битое поле не выбрасывает весь кадр телеметрии.
func (r *Reading) UnmarshalJSON(data []byte) error {
	*r = Reading{Q: QualitySensorError}
	var raw struct {
		V json.RawMessage `json:"v"`
		Q Quality         `json:"q"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil
	}
	q := raw.Q.Normalize()
	v := bytes.TrimSpace(raw.V)
	switch {
	case len(v) == 0 || bytes.Equal(v, []byte("null")):
		// значения нет — допустимо только при плохом quality
		if q != QualityValid {
			r.Q = q
		}
	case bytes.Equal(v, []byte("true")):
		r.V, r.Bool, r.Q = 1, true, q
	case bytes.Equal(v, []byte("false")):
		r.Bool, r.Q = true, q
	default:
		var f float64
		if err := json.Unmarshal(v, &f); err != nil || math.IsNaN(f) || math.Abs(f) > maxRaw {
			return nil
		}
		r.V, r.Q = int64(math.Round(f)), q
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
// Значение вне правдоподобного диапазона поля помечается SENSOR_ERROR.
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
				if r.V == 0 || r.V == 1 {
					pv.Value = r.V == 1
				} else {
					pv.Quality = QualitySensorError
				}
			} else if v := f.ToPhysical(r.V); f.InRange(v) {
				pv.Value = v
			} else {
				pv.Quality = QualitySensorError
			}
		}
		out[name] = pv
	}
	return out
}

// ---- производные величины ----

// DerivedFields — величины, которые сервер вычисляет из измерений (в БД не хранятся).
var DerivedFields = []FieldMeta{
	{Name: "vpd", Title: "Дефицит давления пара (VPD)", Unit: "кПа", Min: 0, Max: 10},
}

// VPD — дефицит давления водяного пара, кПа, по температуре (°C) и относительной влажности (%).
// Давление насыщения — по формуле Тетенса.
func VPD(tempC, rhPct float64) float64 {
	es := 0.6108 * math.Exp(17.27*tempC/(tempC+237.3))
	return math.Max(0, es*(1-rhPct/100))
}

// Derive вычисляет производные величины кадра. VPD достоверен, только если достоверны
// и температура, и влажность внутри; иначе берётся худшее из двух значений quality.
func Derive(values map[string]PhysicalValue) map[string]PhysicalValue {
	t, okT := values["temp_in"]
	rh, okRH := values["rh_in"]
	if !okT || !okRH {
		return nil
	}
	q := worse(t.Quality, rh.Quality)
	tv, okTV := t.Value.(float64)
	rv, okRV := rh.Value.(float64)
	if q != QualityValid || !okTV || !okRV {
		if q == QualityValid {
			q = QualitySensorError
		}
		return map[string]PhysicalValue{"vpd": {Quality: q}}
	}
	return map[string]PhysicalValue{"vpd": {Value: math.Round(VPD(tv, rv)*1000) / 1000, Quality: QualityValid}}
}
