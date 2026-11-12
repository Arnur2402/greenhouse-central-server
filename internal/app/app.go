// Package app собирает центральный сервер из частей: хранилище, хабы, сервисы, REST.
// Используется и в cmd/server, и в интеграционных тестах.
package app

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"time"

	"central-server/internal/api"
	"central-server/internal/config"
)

type App struct {
	cfg config.Config
	log *slog.Logger
	api *api.API
}

func New(ctx context.Context, cfg config.Config, log *slog.Logger) (*App, error) {
	a := &App{cfg: cfg, log: log}
	a.api = api.New(api.Deps{Cfg: cfg, Log: log})
	return a, nil
}

func (a *App) Handler() http.Handler { return a.api.Handler() }

// Start запускает фоновые задачи. Они останавливаются при отмене ctx.
func (a *App) Start(ctx context.Context) {}

// Close освобождает ресурсы: соединения и БД.
func (a *App) Close() {}

// Run слушает HTTP до отмены ctx, затем корректно останавливается.
func (a *App) Run(ctx context.Context) error {
	a.Start(ctx)
	srv := &http.Server{
		Addr:              a.cfg.HTTPAddr,
		Handler:           a.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		BaseContext:       func(net.Listener) context.Context { return ctx },
	}
	errCh := make(chan error, 1)
	go func() { errCh <- srv.ListenAndServe() }()
	a.log.Info("сервер запущен", "addr", a.cfg.HTTPAddr, "version", config.Version)

	var err error
	select {
	case err = <-errCh:
	case <-ctx.Done():
		a.log.Info("остановка…")
		shCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if e := srv.Shutdown(shCtx); e != nil {
			a.log.Warn("shutdown", "err", e)
		}
	}
	a.Close()
	if errors.Is(err, http.ErrServerClosed) {
		err = nil
	}
	return err
}
