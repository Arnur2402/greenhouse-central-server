package auth

import (
	"math"
	"sync"
	"time"
)

// Limiter — ограничение частоты по ключу (алгоритм «ведро с жетонами»).
// Ведро вмещает burst жетонов и пополняется со скоростью rate жетонов в секунду.
type Limiter struct {
	rate  float64
	burst float64
	now   func() time.Time

	mu      sync.Mutex
	buckets map[string]*bucket
	lastGC  time.Time
}

type bucket struct {
	tokens float64
	at     time.Time
}

func NewLimiter(rate float64, burst int) *Limiter {
	return &Limiter{rate: rate, burst: float64(burst), now: time.Now, buckets: map[string]*bucket{}}
}

// refill возвращает ведро ключа с учётом пополнения (вызывается под mu).
func (l *Limiter) refill(key string, now time.Time) *bucket {
	if now.Sub(l.lastGC) > time.Minute {
		l.gc(now)
	}
	b := l.buckets[key]
	if b == nil {
		b = &bucket{tokens: l.burst, at: now}
		l.buckets[key] = b
		return b
	}
	b.tokens = math.Min(l.burst, b.tokens+now.Sub(b.at).Seconds()*l.rate)
	b.at = now
	return b
}

// gc удаляет полные вёдра — они ничем не отличаются от отсутствующих.
func (l *Limiter) gc(now time.Time) {
	l.lastGC = now
	for k, b := range l.buckets {
		if b.tokens+now.Sub(b.at).Seconds()*l.rate >= l.burst {
			delete(l.buckets, k)
		}
	}
}

// Allow сообщает, есть ли у ключа хотя бы один жетон, не расходуя его.
// retryAfter — через сколько жетон появится, если сейчас его нет.
func (l *Limiter) Allow(key string) (ok bool, retryAfter time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	b := l.refill(key, l.now())
	if b.tokens >= 1 {
		return true, 0
	}
	return false, time.Duration((1 - b.tokens) / l.rate * float64(time.Second))
}

// Take расходует жетон ключа (может уйти в долг до нуля).
func (l *Limiter) Take(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	b := l.refill(key, l.now())
	b.tokens = math.Max(0, b.tokens-1)
}

// TakeIfAllowed атомарно проверяет и расходует жетон.
func (l *Limiter) TakeIfAllowed(key string) (ok bool, retryAfter time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	b := l.refill(key, l.now())
	if b.tokens >= 1 {
		b.tokens--
		return true, 0
	}
	return false, time.Duration((1 - b.tokens) / l.rate * float64(time.Second))
}
