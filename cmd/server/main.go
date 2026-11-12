// Центральный сервер «Умные мини-теплицы».
package main

import (
	"context"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"central-server/internal/app"
	"central-server/internal/config"
)

func main() {
	cfg, err := config.Load()
	if err != nil {
		slog.Error("конфигурация", "err", err)
		os.Exit(2)
	}
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: cfg.LogLevel}))
	slog.SetDefault(logger)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	application, err := app.New(ctx, cfg, logger)
	if err != nil {
		logger.Error("запуск", "err", err)
		os.Exit(1)
	}
	if err := application.Run(ctx); err != nil {
		logger.Error("сервер остановлен с ошибкой", "err", err)
		os.Exit(1)
	}
	logger.Info("сервер остановлен")
}
