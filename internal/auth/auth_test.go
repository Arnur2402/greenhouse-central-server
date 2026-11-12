package auth

import (
	"context"
	"errors"
	"net/http/httptest"
	"testing"
	"time"

	"central-server/internal/storage"
)

type fakeUsers map[int64]*storage.User

func (f fakeUsers) GetUser(_ context.Context, id int64) (*storage.User, error) {
	if u, ok := f[id]; ok {
		return u, nil
	}
	return nil, storage.ErrNotFound
}

func TestPasswords(t *testing.T) {
	hash, err := HashPassword("secret123")
	if err != nil {
		t.Fatal(err)
	}
	if hash == "secret123" || !CheckPassword(hash, "secret123") || CheckPassword(hash, "secret124") {
		t.Fatal("проверка пароля")
	}
	if _, err := HashPassword("123"); err == nil {
		t.Fatal("короткий пароль должен отклоняться")
	}
}

func TestDeviceToken(t *testing.T) {
	tok, hash, err := NewDeviceToken()
	if err != nil {
		t.Fatal(err)
	}
	if len(tok) != 64 || hash == tok || HashDeviceToken(tok) != hash {
		t.Fatalf("token=%q hash=%q", tok, hash)
	}
	tok2, _, _ := NewDeviceToken()
	if tok2 == tok {
		t.Fatal("токены должны быть разными")
	}
}

func TestJWT(t *testing.T) {
	users := fakeUsers{7: {ID: 7, Login: "t", Role: RoleTeacher}}
	svc, err := New("test-secret", time.Hour, users)
	if err != nil {
		t.Fatal(err)
	}
	tok, exp, err := svc.IssueToken(users[7])
	if err != nil || exp <= time.Now().UnixMilli() {
		t.Fatal(err, exp)
	}
	if id, err := svc.ParseToken(tok); err != nil || id != 7 {
		t.Fatalf("id=%d err=%v", id, err)
	}

	// запрос с заголовком
	r := httptest.NewRequest("GET", "/api/auth/me", nil)
	r.Header.Set("Authorization", "Bearer "+tok)
	if u, err := svc.Authenticate(r, false); err != nil || u.ID != 7 {
		t.Fatalf("u=%+v err=%v", u, err)
	}
	// токен в query разрешён только явно
	r = httptest.NewRequest("GET", "/ws/live?token="+tok, nil)
	if _, err := svc.Authenticate(r, false); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("err=%v", err)
	}
	if u, err := svc.Authenticate(r, true); err != nil || u.ID != 7 {
		t.Fatalf("u=%+v err=%v", u, err)
	}

	// чужой секрет
	other, _ := New("other-secret", time.Hour, users)
	if _, err := other.ParseToken(tok); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("err=%v", err)
	}
	// просроченный токен
	expired, _ := New("test-secret", time.Nanosecond, users)
	old, _, _ := expired.IssueToken(users[7])
	time.Sleep(5 * time.Millisecond)
	if _, err := svc.ParseToken(old); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("просроченный токен: err=%v", err)
	}
	// удалённый пользователь
	delete(users, 7)
	r = httptest.NewRequest("GET", "/api/auth/me", nil)
	r.Header.Set("Authorization", "Bearer "+tok)
	if _, err := svc.Authenticate(r, false); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("удалённый пользователь: err=%v", err)
	}
}
