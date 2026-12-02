// Package api — REST-обработчики центрального сервера.
package api

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"runtime/debug"
	"strconv"
	"strings"
	"time"

	"central-server/internal/alarms"
	"central-server/internal/auth"
	"central-server/internal/commands"
	"central-server/internal/config"
	"central-server/internal/storage"
	"central-server/internal/telemetry"
)

// Deps — зависимости API. Заполняются в internal/app.
type Deps struct {
	Cfg   config.Config
	Log   *slog.Logger
	Store *storage.Store
	Auth  *auth.Service
	Live  LiveHub
	// Devices — хаб подключений теплиц.
	Devices   DeviceHub
	Commands  *commands.Service
	Alarms    *alarms.Service
	Telemetry *telemetry.Service
}

// DeviceHub — то, что REST нужно от хаба теплиц.
type DeviceHub interface {
	Disconnect(uid string)
}

// LiveHub — то, что REST нужно от хаба браузерных соединений.
type LiveHub interface {
	// RefreshAccess пересчитывает, какие теплицы видит каждое открытое соединение.
	RefreshAccess()
}

type API struct {
	Deps
	mux     *http.ServeMux
	started time.Time

	loginPerAccount *auth.Limiter // неудачные входы: адрес + логин
	loginPerIP      *auth.Limiter // неудачные входы: адрес
	commandsPerUser *auth.Limiter // команды теплицам
}

func New(d Deps) *API {
	a := &API{
		Deps: d, mux: http.NewServeMux(), started: time.Now(),
		loginPerAccount: auth.NewLimiter(1.0/60, 5), // 5 попыток, затем 1 в минуту
		loginPerIP:      auth.NewLimiter(1.0/6, 30), // 30 попыток, затем 10 в минуту
		commandsPerUser: auth.NewLimiter(5, 20),     // 5 команд в секунду, всплеск до 20
	}
	a.mux.HandleFunc("GET /api/health", a.health)
	a.registerAuthRoutes()
	a.registerDeviceRoutes()
	a.registerGreenhouseRoutes()
	a.registerCommandRoutes()
	a.registerAdminRoutes()
	a.registerComplianceRoutes()
	return a
}

// Mux позволяет подключить дополнительные обработчики (WebSocket, демо-страница).
func (a *API) Mux() *http.ServeMux { return a.mux }

func (a *API) Handler() http.Handler {
	return a.recoverer(a.logging(a.securityHeaders(a.cors(a.mux))))
}

// clientIP — адрес клиента. Заголовкам X-Forwarded-For не доверяем: их может подделать кто угодно.
func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

func tooMany(w http.ResponseWriter, retry time.Duration, msg string) {
	w.Header().Set("Retry-After", strconv.Itoa(int(retry.Seconds())+1))
	writeError(w, http.StatusTooManyRequests, msg)
}

// securityHeaders добавляет защитные заголовки ко всем ответам.
func (a *API) securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Content-Security-Policy", "default-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; "+
			"connect-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'")
		if a.Cfg.TLSEnabled() {
			h.Set("Strict-Transport-Security", "max-age=31536000")
		}
		if strings.HasPrefix(r.URL.Path, "/api/") {
			h.Set("Cache-Control", "no-store") // ответы API содержат данные пользователя
		}
		next.ServeHTTP(w, r)
	})
}

func (a *API) health(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"status":   "ok",
		"version":  config.Version,
		"time":     time.Now().UnixMilli(),
		"uptime_s": int64(time.Since(a.started).Seconds()),
	})
}

// ---- вспомогательные функции ----

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

func (a *API) serverError(w http.ResponseWriter, r *http.Request, err error) {
	a.Log.Error("request failed", "method", r.Method, "path", r.URL.Path, "err", err)
	writeError(w, http.StatusInternalServerError, "внутренняя ошибка сервера")
}

func decodeJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
	if err != nil {
		writeError(w, http.StatusBadRequest, "не удалось прочитать тело запроса")
		return false
	}
	if err := json.Unmarshal(body, v); err != nil {
		writeError(w, http.StatusBadRequest, "некорректный JSON: "+err.Error())
		return false
	}
	return true
}

// queryInt64 читает целочисленный параметр запроса; пустой → def.
func queryInt64(r *http.Request, key string, def int64) (int64, error) {
	v := r.URL.Query().Get(key)
	if v == "" {
		return def, nil
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("параметр %s должен быть целым числом", key)
	}
	return n, nil
}

// ---- middleware ----

type statusWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusWriter) WriteHeader(code int) {
	w.status = code
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *statusWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (w *statusWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	h, ok := w.ResponseWriter.(http.Hijacker)
	if !ok {
		return nil, nil, errors.New("hijack не поддерживается")
	}
	return h.Hijack()
}

func (a *API) logging(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sw := &statusWriter{ResponseWriter: w, status: http.StatusOK}
		start := time.Now()
		next.ServeHTTP(sw, r)
		a.Log.Debug("http", "method", r.Method, "path", r.URL.Path, "status", sw.status, "dur", time.Since(start))
	})
}

func (a *API) recoverer(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if rec := recover(); rec != nil {
				if rec == http.ErrAbortHandler {
					panic(rec) // штатный способ прервать ответ — отдаём серверу
				}
				a.Log.Error("panic", "path", r.URL.Path, "panic", rec, "stack", string(debug.Stack()))
				writeError(w, http.StatusInternalServerError, "внутренняя ошибка сервера")
			}
		}()
		next.ServeHTTP(w, r)
	})
}

func (a *API) originAllowed(origin string) bool {
	for _, o := range a.Cfg.CORSOrigins {
		if o == "*" || o == origin {
			return true
		}
	}
	return false
}

func (a *API) cors(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin := r.Header.Get("Origin")
		if origin != "" && a.originAllowed(origin) {
			h := w.Header()
			h.Set("Access-Control-Allow-Origin", origin)
			h.Add("Vary", "Origin")
			h.Set("Access-Control-Allow-Headers", "Authorization, Content-Type")
			h.Set("Access-Control-Allow-Methods", "GET, POST, PUT, PATCH, DELETE, OPTIONS")
			h.Set("Access-Control-Max-Age", "600")
			if r.Method == http.MethodOptions && r.Header.Get("Access-Control-Request-Method") != "" {
				w.WriteHeader(http.StatusNoContent)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}
