// Package auth — пароли, JWT пользователей, роли, токены устройств и HTTP-middleware.
package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"golang.org/x/crypto/bcrypt"

	"central-server/internal/storage"
)

// Роли пользователей.
const (
	RoleStudent  = "STUDENT"
	RoleTeacher  = "TEACHER"
	RoleEngineer = "ENGINEER"
)

func ValidRole(r string) bool {
	return r == RoleStudent || r == RoleTeacher || r == RoleEngineer
}

// SeesAll — пользователь видит все теплицы (не только назначенные).
func SeesAll(u *storage.User) bool {
	return u.Role == RoleTeacher || u.Role == RoleEngineer
}

var ErrUnauthorized = errors.New("требуется авторизация")

// ---- пароли ----

const (
	MinPasswordLen = 6
	maxPasswordLen = 72 // ограничение bcrypt
)

func ValidatePassword(pw string) error {
	if len(pw) < MinPasswordLen {
		return fmt.Errorf("пароль короче %d символов", MinPasswordLen)
	}
	if len(pw) > maxPasswordLen {
		return fmt.Errorf("пароль длиннее %d байт", maxPasswordLen)
	}
	return nil
}

func HashPassword(pw string) (string, error) {
	if err := ValidatePassword(pw); err != nil {
		return "", err
	}
	b, err := bcrypt.GenerateFromPassword([]byte(pw), bcrypt.DefaultCost)
	return string(b), err
}

func CheckPassword(hash, pw string) bool {
	return bcrypt.CompareHashAndPassword([]byte(hash), []byte(pw)) == nil
}

// RandomSecret возвращает n случайных байт в hex.
func RandomSecret(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// ---- токены устройств ----

// NewDeviceToken создаёт токен устройства. В БД хранится только hash.
func NewDeviceToken() (token, hash string, err error) {
	token, err = RandomSecret(32)
	if err != nil {
		return "", "", err
	}
	return token, HashDeviceToken(token), nil
}

func HashDeviceToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// BearerToken достаёт токен из заголовка Authorization.
func BearerToken(r *http.Request) string {
	h := r.Header.Get("Authorization")
	if len(h) > 7 && strings.EqualFold(h[:7], "Bearer ") {
		return strings.TrimSpace(h[7:])
	}
	return ""
}

// ---- JWT пользователей ----

// UserLookup — доступ к пользователям (реализует storage.Store).
type UserLookup interface {
	GetUser(ctx context.Context, id int64) (*storage.User, error)
}

type Service struct {
	secret []byte
	ttl    time.Duration
	users  UserLookup
}

// MinSecretLen — минимальная длина JWT_SECRET: HS256 с коротким ключом подбирается перебором.
const MinSecretLen = 32

// New создаёт сервис. Пустой secret заменяется случайным (токены живут до перезапуска).
func New(secret string, ttl time.Duration, users UserLookup) (*Service, error) {
	if secret == "" {
		var err error
		if secret, err = RandomSecret(32); err != nil {
			return nil, err
		}
	} else if len(secret) < MinSecretLen {
		return nil, fmt.Errorf("JWT_SECRET короче %d символов: задайте длинный случайный секрет "+
			"(например, openssl rand -hex 32) или не задавайте его вовсе", MinSecretLen)
	}
	if ttl <= 0 {
		ttl = 24 * time.Hour
	}
	return &Service{secret: []byte(secret), ttl: ttl, users: users}, nil
}

type claims struct {
	Role string `json:"role"`
	// TV — версия токенов пользователя на момент выдачи (см. storage.User.TokenVersion).
	TV int64 `json:"tv"`
	jwt.RegisteredClaims
}

// IssueToken выдаёт JWT пользователю и возвращает время истечения (Unix мс).
func (s *Service) IssueToken(u *storage.User) (token string, expiresAtMS int64, err error) {
	now := time.Now()
	exp := now.Add(s.ttl)
	token, err = jwt.NewWithClaims(jwt.SigningMethodHS256, claims{
		Role: u.Role,
		TV:   u.TokenVersion,
		RegisteredClaims: jwt.RegisteredClaims{
			Subject:   strconv.FormatInt(u.ID, 10),
			IssuedAt:  jwt.NewNumericDate(now),
			ExpiresAt: jwt.NewNumericDate(exp),
		},
	}).SignedString(s.secret)
	return token, exp.UnixMilli(), err
}

// Session — проверенный токен.
type Session struct {
	UserID       int64
	TokenVersion int64
	ExpiresAt    time.Time
}

// ParseToken проверяет подпись и срок действия токена.
func (s *Service) ParseToken(token string) (Session, error) {
	var c claims
	_, err := jwt.ParseWithClaims(token, &c, func(*jwt.Token) (any, error) { return s.secret, nil },
		jwt.WithValidMethods([]string{"HS256"}), jwt.WithExpirationRequired())
	if err != nil {
		return Session{}, ErrUnauthorized
	}
	id, err := strconv.ParseInt(c.Subject, 10, 64)
	if err != nil {
		return Session{}, ErrUnauthorized
	}
	return Session{UserID: id, TokenVersion: c.TV, ExpiresAt: c.ExpiresAt.Time}, nil
}

// Authenticate определяет пользователя запроса. Пользователь каждый раз читается из БД:
// удаление, смена роли и смена пароля (отзыв токенов) действуют сразу.
// allowQuery разрешает токен в параметре ?token= (нужно для WebSocket из браузера).
func (s *Service) Authenticate(r *http.Request, allowQuery bool) (*storage.User, Session, error) {
	token := BearerToken(r)
	if token == "" && allowQuery {
		token = r.URL.Query().Get("token")
	}
	if token == "" {
		return nil, Session{}, ErrUnauthorized
	}
	sess, err := s.ParseToken(token)
	if err != nil {
		return nil, Session{}, err
	}
	u, err := s.users.GetUser(r.Context(), sess.UserID)
	if errors.Is(err, storage.ErrNotFound) {
		return nil, Session{}, ErrUnauthorized
	}
	if err != nil {
		return nil, Session{}, err
	}
	if u.TokenVersion != sess.TokenVersion {
		return nil, Session{}, ErrUnauthorized // токен отозван сменой пароля или роли
	}
	return u, sess, nil
}
