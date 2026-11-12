// Package simulator — симулятор теплиц. Подключается к центральному серверу по тому же
// протоколу (pkg/protocol), что и будущий backend на Raspberry Pi.
package simulator

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand"
	"net/url"
	"strings"
	"sync"
	"time"

	"central-server/pkg/protocol"
)

// SWVersion — версия симулятора, сообщается в hello.
const SWVersion = "0.1.0"

type Config struct {
	ServerURL string        // SIM_SERVER_URL — http(s)://host:port центрального сервера
	Count     int           // SIM_COUNT — число теплиц
	UIDPrefix string        // SIM_UID_PREFIX — uid = префикс + номер (GH-01 …)
	TimeScale float64       // SIM_TIME_SCALE — ускорение времени (60: 1 реальная минута = 1 час)
	Interval  time.Duration // SIM_INTERVAL — период телеметрии
	FaultRate float64       // SIM_FAULT_RATE — вероятность случайного отказа теплицы за секунду; 0 — выключить
	Seed      int64         // SIM_SEED — зерно генератора; 0 — случайное

	Provision     bool   // -provision / SIM_PROVISION — зарегистрировать теплицы через API
	AdminLogin    string // SIM_ADMIN_LOGIN
	AdminPassword string // SIM_ADMIN_PASSWORD
	DemoUsers     bool   // SIM_DEMO_USERS — создать демо-пользователей teacher и student

	TokensFile  string            // SIM_TOKENS_FILE — JSON {"uid": "token"}
	Tokens      map[string]string // SIM_TOKENS — uid=token,uid=token
	ControlAddr string            // SIM_CONTROL_ADDR — HTTP-управление отказами; "" или "off" — выключить
}

// House — одна симулированная теплица.
type House struct {
	UID   string
	Name  string
	Model *Model
	Link  *Link
}

type Sim struct {
	cfg    Config
	log    *slog.Logger
	Houses []*House
}

func uidFor(prefix string, i int) string { return fmt.Sprintf("%s%02d", prefix, i+1) }

// wsURL превращает адрес сервера в адрес endpoint устройств.
func wsURL(server string) (string, error) {
	u, err := url.Parse(strings.TrimRight(server, "/"))
	if err != nil {
		return "", err
	}
	switch u.Scheme {
	case "http", "ws":
		u.Scheme = "ws"
	case "https", "wss":
		u.Scheme = "wss"
	default:
		return "", fmt.Errorf("адрес сервера %q: нужна схема http или https", server)
	}
	u.Path = strings.TrimRight(u.Path, "/") + "/ws/device"
	return u.String(), nil
}

// New готовит симулятор: получает токены (регистрация или файл/env) и создаёт теплицы.
func New(ctx context.Context, cfg Config, log *slog.Logger) (*Sim, error) {
	if cfg.Count <= 0 {
		return nil, errors.New("SIM_COUNT должен быть больше 0")
	}
	if cfg.Interval <= 0 {
		cfg.Interval = 2 * time.Second
	}
	if cfg.TimeScale <= 0 {
		cfg.TimeScale = 60
	}
	if cfg.Seed == 0 {
		cfg.Seed = time.Now().UnixNano()
	}
	endpoint, err := wsURL(cfg.ServerURL)
	if err != nil {
		return nil, err
	}

	tokens := map[string]string{}
	for k, v := range cfg.Tokens {
		tokens[k] = v
	}
	if cfg.TokensFile != "" {
		if err := loadTokens(cfg.TokensFile, tokens); err != nil && !cfg.Provision {
			return nil, err
		}
	}
	if cfg.Provision {
		if tokens, err = provision(ctx, cfg, log, tokens); err != nil {
			return nil, fmt.Errorf("регистрация теплиц: %w", err)
		}
	}

	s := &Sim{cfg: cfg, log: log}
	for i := 0; i < cfg.Count; i++ {
		uid := uidFor(cfg.UIDPrefix, i)
		token := tokens[uid]
		if token == "" {
			return nil, fmt.Errorf("нет токена для %s: запустите с -provision или задайте SIM_TOKENS_FILE / SIM_TOKENS", uid)
		}
		h := &House{UID: uid, Name: fmt.Sprintf("Теплица %d", i+1)}
		h.Link = NewLink(uid, endpoint, token, log, func(c protocol.CommandPayload) { h.Model.Command(c) })
		h.Model = NewModel(i, cfg.Seed, cfg.TimeScale, cfg.FaultRate, h.Link.Enqueue)
		h.Link.OnConnect = h.Model.EmitState
		s.Houses = append(s.Houses, h)
	}
	return s, nil
}

// House возвращает теплицу по uid.
func (s *Sim) House(uid string) *House {
	for _, h := range s.Houses {
		if h.UID == uid {
			return h
		}
	}
	return nil
}

// Run запускает все теплицы и работает до отмены ctx.
func (s *Sim) Run(ctx context.Context) error {
	var wg sync.WaitGroup
	for i, h := range s.Houses {
		wg.Add(2)
		go func() { defer wg.Done(); h.Link.Run(ctx) }()
		go func() { defer wg.Done(); s.loop(ctx, h, int64(i)) }()
	}
	s.log.Info("симулятор запущен", "greenhouses", len(s.Houses), "server", s.cfg.ServerURL,
		"time_scale", s.cfg.TimeScale, "interval", s.cfg.Interval, "fault_rate", s.cfg.FaultRate)

	var ctlErr error
	if s.cfg.ControlAddr != "" && s.cfg.ControlAddr != "off" {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := s.serveControl(ctx); err != nil {
				ctlErr = err
				s.log.Error("HTTP-управление симулятором", "err", err)
			}
		}()
	}
	wg.Wait()
	return ctlErr
}

// loop — такт одной теплицы: физика, телеметрия, случайные обрывы связи.
func (s *Sim) loop(ctx context.Context, h *House, index int64) {
	rng := rand.New(rand.NewSource(s.cfg.Seed ^ (index+1)*104729))
	tick := min(s.cfg.Interval, time.Second)
	// разводим теплицы по времени, чтобы они не слали кадры одновременно
	sleep(ctx, time.Duration(rng.Int63n(int64(s.cfg.Interval))))
	t := time.NewTicker(tick)
	defer t.Stop()
	last := time.Now()
	lastTelemetry := time.Time{}
	for {
		now := time.Now()
		dt := now.Sub(last).Seconds()
		last = now
		h.Model.Step(dt)
		if now.Sub(lastTelemetry) >= s.cfg.Interval-tick/2 {
			lastTelemetry = now
			h.Link.Enqueue(protocol.TypeTelemetry, h.Model.Telemetry())
		}
		if s.cfg.FaultRate > 0 && rng.Float64() < s.cfg.FaultRate*0.5*dt {
			d := time.Duration(5+rng.Intn(40)) * time.Second
			s.log.Warn("имитация обрыва связи", "uid", h.UID, "for", d)
			h.Link.ForceOffline(d)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}
