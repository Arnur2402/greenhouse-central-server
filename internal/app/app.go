// Package app собирает центральный сервер из частей: хранилище, хабы, сервисы, REST.
// Используется и в cmd/server, и в интеграционных тестах.
package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"sync"
	"time"

	"central-server/internal/alarms"
	"central-server/internal/api"
	"central-server/internal/auth"
	"central-server/internal/commands"
	"central-server/internal/config"
	"central-server/internal/devicehub"
	"central-server/internal/livehub"
	"central-server/internal/storage"
	"central-server/internal/telemetry"
	"central-server/pkg/protocol"
	"central-server/web"
)

type App struct {
	cfg   config.Config
	log   *slog.Logger
	Store *storage.Store
	Auth  *auth.Service
	// Devices — подключения теплиц, Live — подключения браузеров.
	Devices   *devicehub.Hub
	Live      *livehub.Hub
	Telemetry *telemetry.Service
	Alarms    *alarms.Service
	Commands  *commands.Service
	api       *api.API
	bg        sync.WaitGroup
}

func New(ctx context.Context, cfg config.Config, log *slog.Logger) (*App, error) {
	store, err := storage.Open(ctx, cfg.DBPath)
	if err != nil {
		return nil, fmt.Errorf("БД: %w", err)
	}
	a := &App{cfg: cfg, log: log, Store: store}
	if a.Auth, err = auth.New(cfg.JWTSecret, cfg.JWTTTL, store); err != nil {
		store.Close()
		return nil, err
	}
	if cfg.JWTSecret == "" {
		log.Warn("JWT_SECRET не задан: после перезапуска сервера пользователям придётся войти заново")
	}
	if err := a.bootstrapAdmin(ctx); err != nil {
		store.Close()
		return nil, err
	}
	a.Live = livehub.New(a.Auth, store, log, cfg.CORSOrigins)
	// срок хранения, заданный администратором через API, важнее RETENTION_DAYS
	retention := cfg.RetentionDays
	if v, ok, err := store.IntSetting(ctx, storage.SettingRetentionDays); err != nil {
		store.Close()
		return nil, err
	} else if ok {
		retention = int(v)
	}
	a.Telemetry = telemetry.New(store, log, a.Live, retention)
	a.Alarms = alarms.New(store, log, a.Live)
	a.Devices = devicehub.New(store, log, a.Live, cfg.OfflineTimeout, devicehub.Hooks{
		Message: a.handleDeviceMessage,
		Ready:   func(ctx context.Context, uid string) { a.Commands.ExpirePending(ctx, uid) },
		Online:  a.Alarms.DeviceOnline,
		Offline: a.Alarms.DeviceOffline,
	})
	a.Commands = commands.New(store, log, a.Devices, a.Live, cfg.CommandTimeout)
	a.api = api.New(api.Deps{
		Cfg: cfg, Log: log, Store: store, Auth: a.Auth, Devices: a.Devices, Live: a.Live,
		Commands: a.Commands, Alarms: a.Alarms, Telemetry: a.Telemetry,
	})
	a.api.Mux().Handle("GET /ws/device", a.Devices)
	a.api.Mux().Handle("GET /ws/live", a.Live)

	// временная демо-страница
	demo := http.StripPrefix("/demo/", http.FileServerFS(web.Demo()))
	a.api.Mux().HandleFunc("GET /demo/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-cache")
		demo.ServeHTTP(w, r)
	})
	a.api.Mux().HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/demo/", http.StatusFound)
	})
	return a, nil
}

// handleDeviceMessage раздаёт сообщения теплицы по сервисам.
func (a *App) handleDeviceMessage(ctx context.Context, uid string, env protocol.Envelope) error {
	switch env.Type {
	case protocol.TypeTelemetry:
		return a.Telemetry.HandleTelemetry(ctx, uid, env)
	case protocol.TypeState:
		return a.Telemetry.HandleState(ctx, uid, env)
	case protocol.TypeEvent:
		return a.Telemetry.HandleEvent(ctx, uid, env)
	case protocol.TypeAlarm:
		return a.Alarms.HandleDevice(ctx, uid, env)
	case protocol.TypeCommandResult:
		return a.Commands.HandleResult(ctx, uid, env)
	}
	return fmt.Errorf("%w: тип %q не обрабатывается", protocol.ErrInvalid, env.Type)
}

// bootstrapAdmin создаёт первого ENGINEER, если пользователей ещё нет.
func (a *App) bootstrapAdmin(ctx context.Context) error {
	n, err := a.Store.CountUsers(ctx)
	if err != nil || n > 0 {
		return err
	}
	password := a.cfg.AdminPassword
	generated := password == ""
	if generated {
		if password, err = auth.RandomSecret(9); err != nil {
			return err
		}
	}
	hash, err := auth.HashPassword(password)
	if err != nil {
		return fmt.Errorf("ADMIN_PASSWORD: %w", err)
	}
	if _, err := a.Store.CreateUser(ctx, a.cfg.AdminLogin, hash, auth.RoleEngineer, "Администратор"); err != nil {
		return err
	}
	if generated {
		a.log.Warn("создан первый ENGINEER со случайным паролем — сохраните его, он больше не будет показан",
			"login", a.cfg.AdminLogin, "password", password)
	} else {
		a.log.Info("создан первый ENGINEER", "login", a.cfg.AdminLogin)
	}
	return nil
}

func (a *App) Handler() http.Handler { return a.api.Handler() }

// Start запускает фоновые задачи. Они останавливаются при отмене ctx.
func (a *App) Start(ctx context.Context) {
	a.goBG(func() { a.Devices.Run(ctx) })
	a.goBG(func() { a.Commands.Run(ctx) })
	a.goBG(func() { a.Telemetry.RunRetention(ctx) })
}

func (a *App) goBG(fn func()) {
	a.bg.Add(1)
	go func() {
		defer a.bg.Done()
		fn()
	}()
}

// Close освобождает ресурсы: соединения и БД. Вызывается после отмены ctx, переданного в Start.
func (a *App) Close() {
	a.Devices.Close()
	a.Live.Close()
	a.bg.Wait()
	if err := a.Store.Close(); err != nil {
		a.log.Warn("закрытие БД", "err", err)
	}
}

// Run слушает HTTP(S) до отмены ctx, затем корректно останавливается.
func (a *App) Run(ctx context.Context) error {
	// собственный контекст: фоновые задачи должны остановиться и тогда, когда сервер
	// не смог запуститься (например, порт занят) — иначе Close ждал бы их вечно
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	ln, err := net.Listen("tcp", a.cfg.HTTPAddr)
	if err != nil {
		a.Close()
		return fmt.Errorf("адрес %s: %w", a.cfg.HTTPAddr, err)
	}
	a.Start(ctx)
	srv := &http.Server{
		Handler:           a.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second, // тела запросов маленькие; WebSocket после upgrade не затрагивается
		IdleTimeout:       2 * time.Minute,
		MaxHeaderBytes:    64 << 10,
		BaseContext:       func(net.Listener) context.Context { return ctx },
	}
	errCh := make(chan error, 1)
	go func() {
		if a.cfg.TLSEnabled() {
			errCh <- srv.ServeTLS(ln, a.cfg.TLSCertFile, a.cfg.TLSKeyFile)
		} else {
			errCh <- srv.Serve(ln)
		}
	}()
	a.log.Info("сервер запущен", "addr", ln.Addr().String(), "tls", a.cfg.TLSEnabled(), "version", config.Version)

	select {
	case err = <-errCh:
	case <-ctx.Done():
		a.log.Info("остановка…")
	}
	cancel()
	shCtx, shCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer shCancel()
	if e := srv.Shutdown(shCtx); e != nil {
		a.log.Warn("shutdown", "err", e)
	}
	a.Close()
	if errors.Is(err, http.ErrServerClosed) {
		err = nil
	}
	return err
}
