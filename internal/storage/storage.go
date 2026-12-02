// Package storage — SQLite-хранилище центрального сервера: миграции и репозитории.
package storage

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	_ "modernc.org/sqlite"

	"central-server/pkg/protocol"
)

//go:embed migrations/*.sql
var migrationsFS embed.FS

var (
	ErrNotFound = errors.New("не найдено")
	ErrConflict = errors.New("уже существует")
)

type Store struct {
	db *sql.DB

	// подготовленные запросы горячего пути: на каждый кадр телеметрии от каждой теплицы
	insertTelemetry *sql.Stmt
	markSeen        *sql.Stmt
}

// NowMS — текущее время, Unix мс, UTC.
func NowMS() int64 { return time.Now().UnixMilli() }

// Open открывает (или создаёт) БД в режиме WAL и применяет миграции.
func Open(ctx context.Context, path string) (*Store, error) {
	if dir := filepath.Dir(path); dir != "." && dir != "" {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, fmt.Errorf("каталог БД: %w", err)
		}
	}
	dsn := path + "?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)" +
		"&_pragma=foreign_keys(1)&_pragma=synchronous(NORMAL)&_txlock=immediate"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(4)
	s := &Store{db: db}
	if err := s.migrate(ctx); err != nil {
		db.Close()
		return nil, fmt.Errorf("миграции: %w", err)
	}
	if err := s.prepare(ctx); err != nil {
		db.Close()
		return nil, fmt.Errorf("подготовка запросов: %w", err)
	}
	return s, nil
}

func (s *Store) prepare(ctx context.Context) error {
	var err error
	if s.insertTelemetry, err = s.db.PrepareContext(ctx,
		`INSERT OR IGNORE INTO telemetry (device_uid, ts, seq, `+telemetryFieldCols+`, quality_json)
		 VALUES (`+placeholders(len(protocol.Fields)+4)+`)`); err != nil {
		return err
	}
	s.markSeen, err = s.db.PrepareContext(ctx, `UPDATE devices SET last_seq = ?, last_seen_ms = ? WHERE uid = ?`)
	return err
}

// Close закрывает БД. Перед закрытием SQLite обновляет статистику для планировщика запросов.
func (s *Store) Close() error {
	_, _ = s.db.Exec(`PRAGMA optimize`)
	for _, st := range []*sql.Stmt{s.insertTelemetry, s.markSeen} {
		if st != nil {
			st.Close()
		}
	}
	return s.db.Close()
}

// RawDB даёт прямой доступ к БД для тестов и разовых проверок.
func (s *Store) RawDB() *sql.DB { return s.db }

func (s *Store) migrate(ctx context.Context) error {
	if _, err := s.db.ExecContext(ctx,
		`CREATE TABLE IF NOT EXISTS schema_migrations (version TEXT PRIMARY KEY, applied_at INTEGER NOT NULL)`); err != nil {
		return err
	}
	entries, err := migrationsFS.ReadDir("migrations")
	if err != nil {
		return err
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	sort.Strings(names)
	for _, name := range names {
		var n int
		if err := s.db.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM schema_migrations WHERE version = ?`, name).Scan(&n); err != nil {
			return err
		}
		if n > 0 {
			continue
		}
		body, err := migrationsFS.ReadFile("migrations/" + name)
		if err != nil {
			return err
		}
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, string(body)); err != nil {
			tx.Rollback()
			return fmt.Errorf("%s: %w", name, err)
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO schema_migrations (version, applied_at) VALUES (?, ?)`, name, NowMS()); err != nil {
			tx.Rollback()
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}
	return nil
}

func isConstraint(err error) bool {
	return err != nil && strings.Contains(err.Error(), "constraint failed")
}

// affected возвращает ErrNotFound, если запрос не затронул ни одной строки.
func affected(res sql.Result, err error) error {
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

func notFound(err error) error {
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	return err
}

type scanner interface {
	Scan(dest ...any) error
}

// collect читает все строки запроса через scan.
func collect[T any](rows *sql.Rows, err error, scan func(scanner) (T, error)) ([]T, error) {
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []T{}
	for rows.Next() {
		v, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

func placeholders(n int) string {
	if n <= 0 {
		return ""
	}
	return strings.Repeat("?,", n-1) + "?"
}
