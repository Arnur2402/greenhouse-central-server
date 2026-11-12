package storage

import (
	"context"
	"database/sql"
)

type User struct {
	ID           int64  `json:"id"`
	Login        string `json:"login"`
	PasswordHash string `json:"-"`
	Role         string `json:"role"`
	FullName     string `json:"full_name"`
	CreatedAt    int64  `json:"created_at"`
}

const userCols = `id, login, password_hash, role, full_name, created_at`

func scanUser(sc scanner) (User, error) {
	var u User
	err := sc.Scan(&u.ID, &u.Login, &u.PasswordHash, &u.Role, &u.FullName, &u.CreatedAt)
	return u, err
}

func (s *Store) CreateUser(ctx context.Context, login, passwordHash, role, fullName string) (*User, error) {
	res, err := s.db.ExecContext(ctx,
		`INSERT INTO users (login, password_hash, role, full_name, created_at) VALUES (?, ?, ?, ?, ?)`,
		login, passwordHash, role, fullName, NowMS())
	if isConstraint(err) {
		return nil, ErrConflict
	}
	if err != nil {
		return nil, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return nil, err
	}
	return s.GetUser(ctx, id)
}

func (s *Store) GetUser(ctx context.Context, id int64) (*User, error) {
	u, err := scanUser(s.db.QueryRowContext(ctx, `SELECT `+userCols+` FROM users WHERE id = ?`, id))
	if err != nil {
		return nil, notFound(err)
	}
	return &u, nil
}

func (s *Store) GetUserByLogin(ctx context.Context, login string) (*User, error) {
	u, err := scanUser(s.db.QueryRowContext(ctx, `SELECT `+userCols+` FROM users WHERE login = ?`, login))
	if err != nil {
		return nil, notFound(err)
	}
	return &u, nil
}

func (s *Store) ListUsers(ctx context.Context) ([]User, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+userCols+` FROM users ORDER BY id`)
	return collect(rows, err, scanUser)
}

func (s *Store) CountUsers(ctx context.Context) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM users`).Scan(&n)
	return n, err
}

func (s *Store) CountUsersByRole(ctx context.Context, role string) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM users WHERE role = ?`, role).Scan(&n)
	return n, err
}

// UserPatch — изменяемые поля пользователя; nil — не менять.
type UserPatch struct {
	PasswordHash *string
	Role         *string
	FullName     *string
}

func (s *Store) UpdateUser(ctx context.Context, id int64, p UserPatch) (*User, error) {
	err := affected(s.db.ExecContext(ctx,
		`UPDATE users SET
		   password_hash = COALESCE(?, password_hash),
		   role          = COALESCE(?, role),
		   full_name     = COALESCE(?, full_name)
		 WHERE id = ?`,
		p.PasswordHash, p.Role, p.FullName, id))
	if err != nil {
		return nil, err
	}
	return s.GetUser(ctx, id)
}

func (s *Store) DeleteUser(ctx context.Context, id int64) error {
	return affected(s.db.ExecContext(ctx, `DELETE FROM users WHERE id = ?`, id))
}

// ---- назначения студент ↔ теплица ----

// SetAssignment назначает теплицу студенту; userID == nil снимает назначение.
func (s *Store) SetAssignment(ctx context.Context, uid string, userID *int64) error {
	if userID == nil {
		_, err := s.db.ExecContext(ctx, `DELETE FROM assignments WHERE device_uid = ?`, uid)
		return err
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO assignments (device_uid, user_id) VALUES (?, ?)
		 ON CONFLICT (device_uid) DO UPDATE SET user_id = excluded.user_id`, uid, *userID)
	if isConstraint(err) {
		return ErrNotFound // нет такой теплицы или пользователя
	}
	return err
}

// AssignedUser возвращает студента теплицы или nil.
func (s *Store) AssignedUser(ctx context.Context, uid string) (*User, error) {
	u, err := scanUser(s.db.QueryRowContext(ctx,
		`SELECT u.id, u.login, u.password_hash, u.role, u.full_name, u.created_at
		 FROM assignments a JOIN users u ON u.id = a.user_id WHERE a.device_uid = ?`, uid))
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &u, nil
}

// DevicesForUser — UID теплиц, назначенных пользователю.
func (s *Store) DevicesForUser(ctx context.Context, userID int64) ([]string, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT device_uid FROM assignments WHERE user_id = ? ORDER BY device_uid`, userID)
	return collect(rows, err, func(sc scanner) (string, error) {
		var uid string
		return uid, sc.Scan(&uid)
	})
}

func (s *Store) IsAssigned(ctx context.Context, uid string, userID int64) (bool, error) {
	var n int
	err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM assignments WHERE device_uid = ? AND user_id = ?`, uid, userID).Scan(&n)
	return n > 0, err
}
