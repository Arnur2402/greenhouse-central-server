package telemetry

import "time"

// DLIMaxGap — наибольший промежуток между соседними кадрами, который ещё считается
// непрерывным измерением. Более длинный промежуток — пропуск данных: он не заполняется.
const DLIMaxGap = 60 * time.Second

// DLIResult — результат интегрирования PPFD.
type DLIResult struct {
	MolPerM2  float64 // интеграл по покрытой части периода, моль/м²
	CoveredMS int64   // сколько миллисекунд периода покрыто валидными измерениями
	Coverage  float64 // доля периода, 0…1
	Complete  bool    // покрыто не меньше 95 % периода
}

// DLI интегрирует PPFD (мкмоль/(м²·с)) методом трапеций по соседним валидным кадрам.
// Кадры подаются по возрастанию времени.
type DLI struct {
	from, to int64
	maxGapMS int64

	umol    float64 // мкмоль/м²
	covered int64
	prevTS  int64
	prevV   float64
	hasPrev bool
}

func NewDLI(from, to int64, maxGap time.Duration) *DLI {
	return &DLI{from: from, to: to, maxGapMS: maxGap.Milliseconds()}
}

// Add добавляет кадр. Невалидный кадр разрывает интегрирование: участок вокруг него — пропуск.
func (d *DLI) Add(ts int64, ppfd float64, valid bool) {
	if !valid {
		d.hasPrev = false
		return
	}
	if d.hasPrev {
		dt := ts - d.prevTS
		if dt > 0 && dt <= d.maxGapMS {
			d.umol += (d.prevV + ppfd) / 2 * float64(dt) / 1000
			d.covered += dt
		}
	}
	d.prevTS, d.prevV, d.hasPrev = ts, ppfd, true
}

func (d *DLI) Result() DLIResult {
	r := DLIResult{MolPerM2: d.umol / 1e6, CoveredMS: d.covered}
	if span := d.to - d.from; span > 0 {
		r.Coverage = min(1, float64(d.covered)/float64(span))
	}
	r.Complete = r.Coverage >= 0.95
	return r
}
