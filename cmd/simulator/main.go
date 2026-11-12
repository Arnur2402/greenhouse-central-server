// Симулятор теплиц: N теплиц подключаются к центральному серверу по протоколу устройства.
package main

import (
	"context"
	"flag"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"central-server/internal/config"
	"central-server/internal/simulator"
)

func main() {
	provision := flag.Bool("provision", false,
		"войти как ENGINEER (SIM_ADMIN_LOGIN / SIM_ADMIN_PASSWORD) и зарегистрировать теплицы")
	flag.Parse()

	var level slog.Level
	if err := level.UnmarshalText([]byte(config.Str("LOG_LEVEL", "info"))); err != nil {
		level = slog.LevelInfo
	}
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level}))

	cfg, err := load(*provision)
	if err != nil {
		logger.Error("конфигурация", "err", err)
		os.Exit(2)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	sim, err := simulator.New(ctx, cfg, logger)
	if err != nil {
		logger.Error("запуск симулятора", "err", err)
		os.Exit(1)
	}
	if err := sim.Run(ctx); err != nil {
		os.Exit(1)
	}
	logger.Info("симулятор остановлен")
}

func load(provisionFlag bool) (simulator.Config, error) {
	c := simulator.Config{
		ServerURL:     config.Str("SIM_SERVER_URL", "http://localhost:8080"),
		UIDPrefix:     config.Str("SIM_UID_PREFIX", "GH-"),
		AdminLogin:    config.Str("SIM_ADMIN_LOGIN", "admin"),
		AdminPassword: config.Str("SIM_ADMIN_PASSWORD", ""),
		TokensFile:    config.Str("SIM_TOKENS_FILE", ""),
		ControlAddr:   config.Str("SIM_CONTROL_ADDR", "127.0.0.1:8090"),
		Tokens:        map[string]string{},
	}
	c.Provision = provisionFlag || isTrue(config.Str("SIM_PROVISION", ""))
	c.DemoUsers = isTrue(config.Str("SIM_DEMO_USERS", "1"))
	for _, pair := range config.List("SIM_TOKENS") {
		if uid, token, ok := strings.Cut(pair, "="); ok {
			c.Tokens[strings.TrimSpace(uid)] = strings.TrimSpace(token)
		}
	}
	var err error
	if c.Count, err = config.Int("SIM_COUNT", 8); err != nil {
		return c, err
	}
	if c.TimeScale, err = config.Float("SIM_TIME_SCALE", 60); err != nil {
		return c, err
	}
	if c.FaultRate, err = config.Float("SIM_FAULT_RATE", 0.001); err != nil {
		return c, err
	}
	if c.Interval, err = config.Duration("SIM_INTERVAL", 2*time.Second); err != nil {
		return c, err
	}
	seed, err := config.Int("SIM_SEED", 0)
	c.Seed = int64(seed)
	return c, err
}

func isTrue(v string) bool {
	switch strings.ToLower(v) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}
