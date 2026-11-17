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

const secret = "test-secret-test-secret-test-secret"

func TestJWT(t *testing.T) {
	users := fakeUsers{7: {ID: 7, Login: "t", Role: RoleTeacher}}
	if _, err := New("short", time.Hour, users); err == nil {
		t.Fatal("короткий JWT_SECRET должен отклоняться")
	}
	svc, err := New(secret, time.Hour, users)
	if err != nil {
		t.Fatal(err)
	}
	tok, exp, err := svc.IssueToken(users[7])
	if err != nil || exp <= time.Now().UnixMilli() {
		t.Fatal(err, exp)
	}
	if s, err := svc.ParseToken(tok); err != nil || s.UserID != 7 || s.ExpiresAt.UnixMilli()/1000 != exp/1000 {
		t.Fatalf("session=%+v err=%v", s, err)
	}

	// запрос с заголовком
	r := httptest.NewRequest("GET", "/api/auth/me", nil)
	r.Header.Set("Authorization", "Bearer "+tok)
	if u, _, err := svc.Authenticate(r, false); err != nil || u.ID != 7 {
		t.Fatalf("u=%+v err=%v", u, err)
	}
	// токен в query разрешён только явно
	q := httptest.NewRequest("GET", "/ws/live?token="+tok, nil)
	if _, _, err := svc.Authenticate(q, false); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("err=%v", err)
	}
	if u, _, err := svc.Authenticate(q, true); err != nil || u.ID != 7 {
		t.Fatalf("u=%+v err=%v", u, err)
	}

	// чужой секрет
	other, _ := New(secret+"-other", time.Hour, users)
	if _, err := other.ParseToken(tok); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("err=%v", err)
	}
	// просроченный токен
	expired, _ := New(secret, time.Nanosecond, users)
	old, _, _ := expired.IssueToken(users[7])
	time.Sleep(5 * time.Millisecond)
	if _, err := svc.ParseToken(old); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("просроченный токен: err=%v", err)
	}
	// смена пароля или роли (версия токенов выросла) отзывает старый токен
	users[7].TokenVersion++
	if _, _, err := svc.Authenticate(r, false); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("отозванный токен: err=%v", err)
	}
	fresh, _, _ := svc.IssueToken(users[7])
	r.Header.Set("Authorization", "Bearer "+fresh)
	if _, _, err := svc.Authenticate(r, false); err != nil {
		t.Fatalf("новый токен: err=%v", err)
	}
	// удалённый пользователь
	delete(users, 7)
	if _, _, err := svc.Authenticate(r, false); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("удалённый пользователь: err=%v", err)
	}
}

func TestLimiter(t *testing.T) {
	now := time.Unix(1000, 0)
	l := NewLimiter(1, 3) // 3 жетона, +1 в секунду
	l.now = func() time.Time { return now }
	for i := 0; i < 3; i++ {
		if ok, _ := l.TakeIfAllowed("a"); !ok {
			t.Fatalf("запрос %d должен пройти", i+1)
		}
	}
	ok, retry := l.TakeIfAllowed("a")
	if ok || retry <= 0 || retry > time.Second {
		t.Fatalf("4-й запрос: ok=%v retry=%v", ok, retry)
	}
	if ok, _ := l.Allow("b"); !ok {
		t.Fatal("другой ключ не ограничен")
	}
	now = now.Add(1500 * time.Millisecond)
	if ok, _ := l.Allow("a"); !ok {
		t.Fatal("за 1.5 с жетон должен восстановиться")
	}
	l.Take("a")
	if ok, _ := l.Allow("a"); ok {
		t.Fatal("Take должен расходовать жетон")
	}
	now = now.Add(time.Hour)
	l.Allow("c")
	if _, kept := l.buckets["a"]; kept {
		t.Fatal("полное ведро должно удаляться")
	}
}
