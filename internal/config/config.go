// Package config читает конфигурацию центрального сервера из переменных окружения.
package config

import (
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"time"
)

// Version задаётся при сборке: -ldflags "-X central-server/internal/config.Version=1.2.3".
var Version = "dev"

type Config struct {
	HTTPAddr       string        // HTTP_ADDR
	DBPath         string        // DB_PATH
	JWTSecret      string        // JWT_SECRET (пусто → случайный на время работы процесса)
	JWTTTL         time.Duration // JWT_TTL
	AdminLogin     string        // ADMIN_LOGIN
	AdminPassword  string        // ADMIN_PASSWORD (пусто → случайный, печатается в лог один раз)
	CORSOrigins    []string      // CORS_ORIGINS, через запятую; "*" — любой origin
	OfflineTimeout time.Duration // DEVICE_OFFLINE_TIMEOUT
	CommandTimeout time.Duration // COMMAND_TIMEOUT
	RetentionDays  int           // RETENTION_DAYS
	LogLevel       slog.Level    // LOG_LEVEL: debug|info|warn|error
	TLSCertFile    string        // TLS_CERT_FILE — включает HTTPS вместе с TLS_KEY_FILE
	TLSKeyFile     string        // TLS_KEY_FILE
}

// TLSEnabled — сервер работает по HTTPS.
func (c Config) TLSEnabled() bool { return c.TLSCertFile != "" && c.TLSKeyFile != "" }

func Load() (Config, error) {
	c := Config{
		HTTPAddr:      Str("HTTP_ADDR", ":8080"),
		DBPath:        Str("DB_PATH", "data/central.db"),
		JWTSecret:     Str("JWT_SECRET", ""),
		AdminLogin:    Str("ADMIN_LOGIN", "admin"),
		AdminPassword: Str("ADMIN_PASSWORD", ""),
		CORSOrigins:   List("CORS_ORIGINS"),
		TLSCertFile:   Str("TLS_CERT_FILE", ""),
		TLSKeyFile:    Str("TLS_KEY_FILE", ""),
	}
	if (c.TLSCertFile == "") != (c.TLSKeyFile == "") {
		return c, fmt.Errorf("TLS_CERT_FILE и TLS_KEY_FILE задаются вместе")
	}
	var err error
	if c.JWTTTL, err = Duration("JWT_TTL", 24*time.Hour); err != nil {
		return c, err
	}
	if c.OfflineTimeout, err = Duration("DEVICE_OFFLINE_TIMEOUT", 30*time.Second); err != nil {
		return c, err
	}
	if c.CommandTimeout, err = Duration("COMMAND_TIMEOUT", 10*time.Second); err != nil {
		return c, err
	}
	if c.RetentionDays, err = Int("RETENTION_DAYS", 365); err != nil {
		return c, err
	}
	if err := c.LogLevel.UnmarshalText([]byte(Str("LOG_LEVEL", "info"))); err != nil {
		return c, fmt.Errorf("LOG_LEVEL: %w", err)
	}
	return c, nil
}

// Str возвращает значение переменной окружения или значение по умолчанию.
func Str(key, def string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return def
}

func Int(key string, def int) (int, error) {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return def, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return 0, fmt.Errorf("%s: %w", key, err)
	}
	return n, nil
}

func Float(key string, def float64) (float64, error) {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return def, nil
	}
	f, err := strconv.ParseFloat(v, 64)
	if err != nil {
		return 0, fmt.Errorf("%s: %w", key, err)
	}
	return f, nil
}

// Duration принимает "30s", "5m" или просто число секунд.
func Duration(key string, def time.Duration) (time.Duration, error) {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return def, nil
	}
	if n, err := strconv.ParseFloat(v, 64); err == nil {
		return time.Duration(n * float64(time.Second)), nil
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		return 0, fmt.Errorf("%s: %w", key, err)
	}
	return d, nil
}

func List(key string) []string {
	var out []string
	for _, p := range strings.Split(os.Getenv(key), ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}
