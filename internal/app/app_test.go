package app

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"central-server/internal/config"
)

const (
	testAdminPassword = "admin12345"
	testSecret        = "test-secret-test-secret-test-secret"
)

// testEnv — сервер на временной БД с короткими таймаутами.
type testEnv struct {
	t     *testing.T
	app   *App
	srv   *httptest.Server
	admin string // токен ENGINEER
}

func newTestEnv(t *testing.T) *testEnv {
	t.Helper()
	cfg := config.Config{
		DBPath:         filepath.Join(t.TempDir(), "test.db"),
		JWTSecret:      testSecret,
		JWTTTL:         time.Hour,
		AdminLogin:     "admin",
		AdminPassword:  testAdminPassword,
		OfflineTimeout: 700 * time.Millisecond,
		CommandTimeout: 700 * time.Millisecond,
		RetentionDays:  365,
	}
	ctx, cancel := context.WithCancel(context.Background())
	a, err := New(ctx, cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	a.Start(ctx)
	e := &testEnv{t: t, app: a, srv: httptest.NewServer(a.Handler())}
	t.Cleanup(func() {
		cancel()
		e.srv.CloseClientConnections()
		e.srv.Close()
		a.Close()
	})
	e.admin = e.login("admin", testAdminPassword)
	return e
}

// call выполняет запрос и возвращает код ответа; тело разбирается в out (если не nil).
func (e *testEnv) call(method, path, token string, body, out any) int {
	e.t.Helper()
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			e.t.Fatal(err)
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, e.srv.URL+path, rd)
	if err != nil {
		e.t.Fatal(err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	if out != nil && len(data) > 0 {
		if err := json.Unmarshal(data, out); err != nil {
			e.t.Fatalf("%s %s: ответ %d %q: %v", method, path, resp.StatusCode, data, err)
		}
	}
	return resp.StatusCode
}

// want выполняет запрос и проверяет код ответа.
func (e *testEnv) want(code int, method, path, token string, body, out any) {
	e.t.Helper()
	if got := e.call(method, path, token, body, out); got != code {
		e.t.Fatalf("%s %s: код %d, ожидался %d", method, path, got, code)
	}
}

func (e *testEnv) login(login, password string) string {
	e.t.Helper()
	var resp struct {
		Token string `json:"token"`
	}
	e.want(200, "POST", "/api/auth/login", "", map[string]string{"login": login, "password": password}, &resp)
	if resp.Token == "" {
		e.t.Fatal("пустой токен")
	}
	return resp.Token
}

// user создаёт пользователя и возвращает его id и токен.
func (e *testEnv) user(login, role string) (int64, string) {
	e.t.Helper()
	var u struct {
		ID int64 `json:"id"`
	}
	e.want(201, "POST", "/api/users", e.admin,
		map[string]string{"login": login, "password": "password1", "role": role}, &u)
	return u.ID, e.login(login, "password1")
}

func TestAuthAndUsers(t *testing.T) {
	e := newTestEnv(t)

	// первый ENGINEER создан из ADMIN_LOGIN / ADMIN_PASSWORD
	var me struct {
		User struct {
			Login string `json:"login"`
			Role  string `json:"role"`
		} `json:"user"`
	}
	e.want(200, "GET", "/api/auth/me", e.admin, nil, &me)
	if me.User.Login != "admin" || me.User.Role != "ENGINEER" {
		t.Fatalf("me = %+v", me)
	}

	e.want(401, "POST", "/api/auth/login", "", map[string]string{"login": "admin", "password": "wrong"}, nil)
	e.want(401, "POST", "/api/auth/login", "", map[string]string{"login": "ghost", "password": "wrong"}, nil)
	e.want(401, "GET", "/api/auth/me", "", nil, nil)
	e.want(401, "GET", "/api/auth/me", "garbage", nil, nil)

	studentID, student := e.user("student", "STUDENT")
	_, teacher := e.user("teacher", "TEACHER")

	// пользователями управляет только ENGINEER
	e.want(403, "GET", "/api/users", student, nil, nil)
	e.want(403, "GET", "/api/users", teacher, nil, nil)
	e.want(403, "POST", "/api/users", teacher, map[string]string{"login": "x", "password": "password1", "role": "STUDENT"}, nil)

	var users []map[string]any
	e.want(200, "GET", "/api/users", e.admin, nil, &users)
	if len(users) != 3 {
		t.Fatalf("users = %d", len(users))
	}
	if _, leaked := users[0]["password_hash"]; leaked {
		t.Fatal("хэш пароля не должен попадать в ответ")
	}

	e.want(409, "POST", "/api/users", e.admin, map[string]string{"login": "student", "password": "password1", "role": "STUDENT"}, nil)
	e.want(400, "POST", "/api/users", e.admin, map[string]string{"login": "bad", "password": "password1", "role": "KING"}, nil)
	e.want(400, "POST", "/api/users", e.admin, map[string]string{"login": "bad", "password": "1", "role": "STUDENT"}, nil)

	// смена пароля
	path := "/api/users/" + itoa(studentID)
	e.want(200, "PATCH", path, e.admin, map[string]string{"password": "newpassword"}, nil)
	e.want(401, "POST", "/api/auth/login", "", map[string]string{"login": "student", "password": "password1"}, nil)
	e.login("student", "newpassword")

	// нельзя удалить себя и оставить систему без ENGINEER
	var admin struct {
		User struct {
			ID int64 `json:"id"`
		} `json:"user"`
	}
	e.want(200, "GET", "/api/auth/me", e.admin, nil, &admin)
	adminPath := "/api/users/" + itoa(admin.User.ID)
	e.want(409, "DELETE", adminPath, e.admin, nil, nil)
	e.want(409, "PATCH", adminPath, e.admin, map[string]string{"role": "TEACHER"}, nil)

	// удалённый пользователь теряет доступ сразу
	e.want(204, "DELETE", path, e.admin, nil, nil)
	e.want(401, "GET", "/api/auth/me", student, nil, nil)
	e.want(404, "DELETE", path, e.admin, nil, nil)
}

func itoa(n int64) string {
	b, _ := json.Marshal(n)
	return string(b)
}
