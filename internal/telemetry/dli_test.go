package telemetry

import (
	"math"
	"testing"
	"time"
)

func TestDLI(t *testing.T) {
	const hour = int64(3600_000)
	// постоянные 500 мкмоль/(м²·с) весь час, кадр каждые 10 с: 500 · 3600 / 1e6 = 1.8 моль/м²
	d := NewDLI(0, hour, DLIMaxGap)
	for ts := int64(0); ts <= hour; ts += 10_000 {
		d.Add(ts, 500, true)
	}
	r := d.Result()
	if math.Abs(r.MolPerM2-1.8) > 1e-9 || !r.Complete || r.Coverage != 1 {
		t.Fatalf("полный час: %+v", r)
	}

	// половина часа без данных: пропуск не заполняется, интеграл неполный
	d = NewDLI(0, hour, DLIMaxGap)
	for ts := int64(0); ts <= hour/2; ts += 10_000 {
		d.Add(ts, 500, true)
	}
	d.Add(hour, 500, true) // кадр после разрыва в 30 минут — не соединяется с предыдущим
	r = d.Result()
	if math.Abs(r.MolPerM2-0.9) > 1e-9 || r.Complete || math.Abs(r.Coverage-0.5) > 1e-9 {
		t.Fatalf("половина часа: %+v", r)
	}

	// невалидный кадр разрывает интегрирование
	d = NewDLI(0, 30_000, time.Minute)
	d.Add(0, 100, true)
	d.Add(10_000, 0, false)
	d.Add(20_000, 100, true)
	d.Add(30_000, 100, true)
	if r := d.Result(); r.CoveredMS != 10_000 || math.Abs(r.MolPerM2-0.001) > 1e-12 {
		t.Fatalf("с ошибкой датчика: %+v", r)
	}
}
